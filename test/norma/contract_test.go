package norma

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"artex-mcp/internal/broker"
	"artex-mcp/test/fakeupstream"
)

// N1: text-only reply, streaming → one text block, stop end_turn.
func TestN1_TextOnlyStreaming(t *testing.T) {
	h := newHarness(t, "fail")
	h.attach()
	ctx := context.Background()
	done := h.startAgent(ctx, []broker.Reply{{Text: "hello world"}}, 0)

	prov := h.provider(t, workerSess, agentModel)
	msg, stop, _, err := drain(ctx, prov, llm.CompletionRequest{
		System: []string{"you are a worker"}, Messages: []llm.Message{llm.UserText("enumerate")}, MaxTokens: 100,
	})
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if msg.Text() != "hello world" {
		t.Errorf("text = %q", msg.Text())
	}
	if stop != "end_turn" {
		t.Errorf("stop = %q, want end_turn", stop)
	}
	if sv := <-done; sv.err != nil {
		t.Fatalf("agent: %v", sv.err)
	}
}

// N2: two tool calls in one reply → two tool_use blocks, our ids/names, intact args.
func TestN2_TwoToolCalls(t *testing.T) {
	h := newHarness(t, "fail")
	h.attach()
	ctx := context.Background()
	done := h.startAgent(ctx, []broker.Reply{{ToolCalls: []broker.ToolCall{
		{Name: "Bash", Arguments: `{"cmd":"id"}`},
		{Name: "Read", Arguments: `{"path":"/etc/passwd"}`},
	}}}, 0)

	prov := h.provider(t, workerSess, agentModel)
	msg, stop, _, err := drain(ctx, prov, llm.CompletionRequest{
		System: []string{"s"}, Messages: []llm.Message{llm.UserText("go")}, Tools: twoTools(), MaxTokens: 100,
	})
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	tu := msg.ToolUses()
	if len(tu) != 2 {
		t.Fatalf("want 2 tool_use blocks, got %d", len(tu))
	}
	if tu[0].Name != "Bash" || tu[1].Name != "Read" {
		t.Errorf("names = %q, %q", tu[0].Name, tu[1].Name)
	}
	if string(tu[0].Input) != `{"cmd":"id"}` || string(tu[1].Input) != `{"path":"/etc/passwd"}` {
		t.Errorf("arguments corrupted: %q / %q", tu[0].Input, tu[1].Input)
	}
	if tu[0].ID == tu[1].ID || !strings.HasPrefix(tu[0].ID, "call_") {
		t.Errorf("ids should be distinct call_* values: %q, %q", tu[0].ID, tu[1].ID)
	}
	if stop != "tool_use" {
		t.Errorf("stop = %q, want tool_use", stop)
	}
	<-done
}

// N3: usage chunk → Usage populated.
func TestN3_Usage(t *testing.T) {
	h := newHarness(t, "fail")
	h.attach()
	ctx := context.Background()
	done := h.startAgent(ctx, []broker.Reply{{Text: "a reply with some length"}}, 0)
	prov := h.provider(t, workerSess, agentModel)
	_, _, usage, err := drain(ctx, prov, llm.CompletionRequest{
		System: []string{"system prompt text"}, Messages: []llm.Message{llm.UserText("question")}, MaxTokens: 100,
	})
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if usage.InputTokens <= 0 || usage.OutputTokens <= 0 {
		t.Errorf("usage not populated: %+v", usage)
	}
	<-done
}

// N4: reply after 3× the idle timeout, with ARTEX's reset-on-read transport →
// keep-alives carry it, no timeout.
func TestN4_KeepAliveAcrossIdle(t *testing.T) {
	h := newHarness(t, "fail")
	h.attach()
	ctx := context.Background()
	const idle = 100 * time.Millisecond
	done := h.startAgent(ctx, []broker.Reply{{Text: "late answer"}}, 350*time.Millisecond) // > 3× idle

	prov := h.providerIdle(t, workerSess, agentModel, idle)
	msg, _, _, err := drain(ctx, prov, llm.CompletionRequest{
		System: []string{"s"}, Messages: []llm.Message{llm.UserText("q")}, MaxTokens: 100,
	})
	if err != nil {
		t.Fatalf("keep-alives should prevent the idle timeout, got: %v", err)
	}
	if msg.Text() != "late answer" {
		t.Errorf("text = %q", msg.Text())
	}
	<-done
}

// N5: non-streaming Complete with whitespace keep-alives → parsed correctly.
func TestN5_NonStreaming(t *testing.T) {
	h := newHarness(t, "fail")
	h.attach()
	ctx := context.Background()
	done := h.startAgent(ctx, []broker.Reply{{Text: "non-stream answer"}}, 50*time.Millisecond)

	prov := h.provider(t, workerSess, agentModel)
	msg, stop, _, err := prov.Complete(ctx, llm.CompletionRequest{
		System: []string{"s"}, Messages: []llm.Message{llm.UserText("q")}, MaxTokens: 100,
	})
	if err != nil {
		t.Fatalf("complete error: %v", err)
	}
	if msg.Text() != "non-stream answer" {
		t.Errorf("text = %q", msg.Text())
	}
	if stop != "end_turn" {
		t.Errorf("stop = %q", stop)
	}
	<-done
}

// N6: caller cancels mid-wait → the turn goes ORPHANED then CANCELLED and the
// agent's wait reports cancelled.
func TestN6_CancelMidWait(t *testing.T) {
	h := newHarness(t, "fail")
	h.attach()
	streamCtx, cancel := context.WithCancel(context.Background())

	claimed := make(chan struct{})
	result := make(chan string, 1)
	go func() {
		agentCtx := context.Background()
		sess, err := h.waitClaimable(agentCtx)
		if err != nil {
			result <- "no-session"
			return
		}
		lease, _, _, err := h.b.Claim(agentCtx, h.p, sess)
		if err != nil {
			result <- "claim-err"
			return
		}
		close(claimed)
		wr, err := h.b.Wait(agentCtx, h.p, sess, lease, 3*time.Second)
		for err == nil && wr.Repeat { // ARTEX still waits for this agent's reply
			time.Sleep(5 * time.Millisecond)
			wr, err = h.b.Wait(agentCtx, h.p, sess, lease, 3*time.Second)
		}
		if err != nil {
			result <- "wait-err:" + err.Error()
			return
		}
		result <- wr.Kind
	}()

	streamDone := make(chan struct{})
	go func() {
		_, _, _, _ = drain(streamCtx, h.provider(t, workerSess, agentModel),
			llm.CompletionRequest{System: []string{"s"}, Messages: []llm.Message{llm.UserText("q")}, MaxTokens: 100})
		close(streamDone)
	}()

	<-claimed
	time.Sleep(60 * time.Millisecond) // let headers commit
	cancel()

	if kind := <-result; kind != "cancelled" {
		t.Fatalf("agent wait should report cancelled, got %q", kind)
	}
	<-streamDone
}

// N7: abort after commit → Norma surfaces an error, not a silent empty completion.
func TestN7_AbortAfterCommit(t *testing.T) {
	h := newHarness(t, "fail")
	h.attach()
	h.fu.SetDefault(fakeupstream.Script{Status: 500}) // the handoff upstream fails
	ctx := context.Background()

	go func() {
		sess, err := h.waitClaimable(ctx)
		if err != nil {
			return
		}
		lease, _, _, err := h.b.Claim(ctx, h.p, sess)
		if err != nil {
			return
		}
		// Hand the committed turn to upstream; upstream 500 → abort.
		_ = h.b.Release(ctx, h.p, sess, lease, "upstream")
	}()

	msg, stop, _, err := drain(ctx, h.provider(t, workerSess, agentModel),
		llm.CompletionRequest{System: []string{"s"}, Messages: []llm.Message{llm.UserText("q")}, MaxTokens: 100})
	if err == nil {
		t.Fatalf("expected a stream error after a post-commit abort; got none (msg=%q stop=%q)", msg.Text(), stop)
	}
	if msg.Text() != "" {
		t.Errorf("no content should have been delivered, got %q", msg.Text())
	}
}

// N8: agent route with no agent and on_absent=upstream; upstream 429 → Norma
// sees the same 429 status error as calling upstream directly.
func TestN8_OnAbsentUpstream429(t *testing.T) {
	h := newHarness(t, "upstream")
	h.fu.SetDefault(fakeupstream.Script{Status: 429})
	ctx := context.Background()
	// No attach, no agent: on_absent=upstream applies immediately.
	_, _, _, err := drain(ctx, h.provider(t, workerSess, "agent"),
		llm.CompletionRequest{System: []string{"s"}, Messages: []llm.Message{llm.UserText("q")}, MaxTokens: 100})
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("want a 429 status error from Norma, got: %v", err)
	}
}

// N9: empty agent reply is refused by brain_reply; nothing is sent to Norma.
func TestN9_EmptyReplyRefused(t *testing.T) {
	h := newHarness(t, "fail")
	h.attach()
	ctx := context.Background()
	refused := make(chan error, 1)
	go func() {
		sess, err := h.waitClaimable(ctx)
		if err != nil {
			refused <- err
			return
		}
		lease, _, _, err := h.b.Claim(ctx, h.p, sess)
		if err != nil {
			refused <- err
			return
		}
		_, e := h.b.Reply(ctx, h.p, sess, lease, broker.Reply{}, 50*time.Millisecond)
		refused <- e
		// A valid reply then lets Norma complete.
		_, _ = h.b.Reply(ctx, h.p, sess, lease, broker.Reply{Text: "real answer"}, 500*time.Millisecond)
	}()

	msg, _, _, err := drain(ctx, h.provider(t, workerSess, agentModel),
		llm.CompletionRequest{System: []string{"s"}, Messages: []llm.Message{llm.UserText("q")}, MaxTokens: 100})
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if e := <-refused; e == nil || !strings.Contains(e.Error(), "empty reply") {
		t.Fatalf("empty reply should be refused, got: %v", e)
	}
	if msg.Text() != "real answer" {
		t.Errorf("Norma should receive the valid reply, got %q", msg.Text())
	}
}

// N10: next request built from N2's accumulated message plus tool results →
// echo recognised, delta = exactly the two tool results (+ the new user text).
func TestN10_EchoRecognised(t *testing.T) {
	h := newHarness(t, "fail")
	h.attach()
	ctx := context.Background()
	done := h.startAgent(ctx, []broker.Reply{
		{ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: `{"cmd":"id"}`}, {Name: "Read", Arguments: `{"path":"/x"}`}}},
		{Text: "done"},
	}, 0)

	prov := h.provider(t, workerSess, agentModel)
	sys := []string{"S"}
	msg1, _, _, err := drain(ctx, prov, llm.CompletionRequest{
		System: sys, Messages: []llm.Message{llm.UserText("enumerate")}, Tools: twoTools(), MaxTokens: 100,
	})
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	tu := msg1.ToolUses()
	if len(tu) != 2 {
		t.Fatalf("turn1 tool uses = %d", len(tu))
	}

	turn2 := []llm.Message{
		llm.UserText("enumerate"),
		msg1, // the agent's own reply, echoed back
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultText(tu[0].ID, "uid=0(root)", false),
			llm.ToolResultText(tu[1].ID, "file contents", false),
			llm.TextBlock("continue"),
		}},
	}
	msg2, _, _, err := drain(ctx, prov, llm.CompletionRequest{System: sys, Messages: turn2, Tools: twoTools(), MaxTokens: 100})
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if msg2.Text() != "done" {
		t.Errorf("turn2 reply = %q", msg2.Text())
	}
	sv := <-done
	if sv.err != nil {
		t.Fatalf("agent: %v", sv.err)
	}
	if len(sv.views) < 2 {
		t.Fatalf("agent saw %d views, want >=2", len(sv.views))
	}
	d2 := sv.views[1]
	if strings.Contains(d2, "[REWRITTEN]") {
		t.Error("prefix matched; turn2 should not be rewritten")
	}
	if strings.Contains(d2, "── assistant:") {
		t.Error("the agent's own reply should be dropped from the delta")
	}
	if !strings.Contains(d2, "uid=0(root)") || !strings.Contains(d2, "file contents") {
		t.Errorf("delta should contain both tool results verbatim:\n%s", d2)
	}
}

// N11: rewritten history → rewritten:true, full view.
func TestN11_RewrittenHistory(t *testing.T) {
	h := newHarness(t, "fail")
	h.attach()
	ctx := context.Background()
	done := h.startAgent(ctx, []broker.Reply{
		{ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: `{}`}}},
		{Text: "done"},
	}, 0)

	prov := h.provider(t, workerSess, agentModel)
	sys := []string{"S"}
	msg1, _, _, err := drain(ctx, prov, llm.CompletionRequest{
		System: sys, Messages: []llm.Message{llm.UserText("the original long question")}, Tools: twoTools(), MaxTokens: 100,
	})
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	id := msg1.ToolUses()[0].ID
	// Compaction rewrote the leading history: the first user message changed.
	turn2 := []llm.Message{
		llm.UserText("COMPACTED summary of the original"),
		msg1,
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText(id, "result", false), llm.TextBlock("next")}},
	}
	if _, _, _, err := drain(ctx, prov, llm.CompletionRequest{System: sys, Messages: turn2, Tools: twoTools(), MaxTokens: 100}); err != nil {
		t.Fatalf("turn2: %v", err)
	}
	sv := <-done
	if sv.err != nil {
		t.Fatalf("agent: %v", sv.err)
	}
	if len(sv.views) < 2 || !strings.Contains(sv.views[1], "[REWRITTEN]") {
		t.Fatalf("compacted history should be flagged [REWRITTEN]; view:\n%s", lastView(sv.views))
	}
}

// N12: rationale → reasoning_content becomes a thinking block, and an echoed
// reasoning_content (changed by compaction) does not break the chain.
func TestN12_RationaleThinking(t *testing.T) {
	h := newHarness(t, "fail")
	h.attach()
	ctx := context.Background()
	done := h.startAgent(ctx, []broker.Reply{
		{Rationale: "thinking hard about this", ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: `{}`}}},
		{ToolCalls: []broker.ToolCall{{Name: "Read", Arguments: `{}`}}},
		{Text: "done"},
	}, 0)

	prov := h.provider(t, workerSess, agentModel)
	sys := []string{"S"}
	msg1, _, _, err := drain(ctx, prov, llm.CompletionRequest{
		System: sys, Messages: []llm.Message{llm.UserText("q")}, Tools: twoTools(), MaxTokens: 100,
	})
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	if !hasThinking(msg1, "thinking hard about this") {
		t.Fatalf("rationale should become a thinking block; got %+v", msg1.Content)
	}
	id1 := msg1.ToolUses()[0].ID

	turn2 := []llm.Message{
		llm.UserText("q"), msg1,
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText(id1, "r1", false), llm.TextBlock("next")}},
	}
	msg2, _, _, err := drain(ctx, prov, llm.CompletionRequest{System: sys, Messages: turn2, Tools: twoTools(), MaxTokens: 100})
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	id2 := msg2.ToolUses()[0].ID

	// Turn 3: the echoed msg1 now carries the compaction placeholder instead of
	// its original reasoning. The chain must still match (reasoning excluded).
	msg1Compacted := withThinking(msg1, "(reasoning elided by context compaction)")
	turn3 := []llm.Message{
		llm.UserText("q"), msg1Compacted,
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText(id1, "r1", false), llm.TextBlock("next")}},
		msg2,
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText(id2, "r2", false), llm.TextBlock("next2")}},
	}
	if _, _, _, err := drain(ctx, prov, llm.CompletionRequest{System: sys, Messages: turn3, Tools: twoTools(), MaxTokens: 100}); err != nil {
		t.Fatalf("turn3: %v", err)
	}
	sv := <-done
	if sv.err != nil {
		t.Fatalf("agent: %v", sv.err)
	}
	if len(sv.views) < 3 {
		t.Fatalf("agent saw %d views, want 3", len(sv.views))
	}
	if strings.Contains(sv.views[2], "[REWRITTEN]") {
		t.Errorf("an echoed/compacted reasoning_content must not break the chain; turn3 view:\n%s", sv.views[2])
	}
}

func hasThinking(m llm.Message, want string) bool {
	for _, b := range m.Content {
		if b.Type == llm.BlockThinking && strings.Contains(b.Thinking, want) {
			return true
		}
	}
	return false
}

func withThinking(m llm.Message, thinking string) llm.Message {
	out := llm.Message{Role: m.Role}
	for _, b := range m.Content {
		if b.Type == llm.BlockThinking {
			b.Thinking = thinking
		}
		out.Content = append(out.Content, b)
	}
	return out
}

func lastView(vs []string) string {
	if len(vs) == 0 {
		return "(none)"
	}
	return vs[len(vs)-1]
}
