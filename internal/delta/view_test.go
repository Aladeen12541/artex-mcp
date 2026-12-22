package delta

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"artex-mcp/internal/core"
	"artex-mcp/internal/oai"
)

// bigConversation builds a long session: a large system prompt, many tools,
// rounds of tool calls with sizeable results, and a pending turn of the given
// tool results.
func bigConversation(t *testing.T, rounds, histResult int, pending []string) *oai.Request {
	t.Helper()
	return conversation(t, 600, rounds, histResult, pending)
}

func conversation(t *testing.T, sysLines, rounds, histResult int, pending []string) *oai.Request {
	t.Helper()
	msgs := []oai.Message{sys(strings.Repeat("You are the worker. Follow the doctrine.\n", sysLines)), user("enumerate the target")}
	for i := 0; i < rounds; i++ {
		id := fmt.Sprintf("call_h%03d", i)
		msgs = append(msgs, asst("", call(id, "Bash", `{"cmd":"step `+strconv.Itoa(i)+`"}`)),
			toolMsg(id, fmt.Sprintf("round %d output\n", i)+strings.Repeat("h", histResult)))
	}
	calls := make([]oai.ToolCall, len(pending))
	for i := range pending {
		calls[i] = call(fmt.Sprintf("call_p%03d", i), "Bash", `{}`)
	}
	msgs = append(msgs, asst("", calls...))
	for i, out := range pending {
		msgs = append(msgs, toolMsg(fmt.Sprintf("call_p%03d", i), out))
	}
	tools := make([]oai.Tool, 60)
	for i := range tools {
		tools[i] = oai.Tool{Type: "function", Function: oai.ToolFunc{
			Name: fmt.Sprintf("tool_%02d", i), Description: strings.Repeat("does a thing. ", 12),
			Parameters: map[string]any{"type": "object"},
		}}
	}
	return mkReq(t, msgs, tools)
}

var (
	messagePtrRE = regexp.MustCompile(`brain_read part=message index=(\d+) offset=(\d+)\]`)
	historyPtrRE = regexp.MustCompile(`brain_read part=history offset=(\d+)`)
)

func claimInfo() SessionInfo {
	return SessionInfo{Session: "exp12-worker-i41", Role: core.RoleWorker, TaskID: 12, IntentID: 41, Turn: 9, Lease: "L1"}
}

// A claim view over a huge history and a huge pending result stays within the
// budget, keeps the rules, the pending result's head and every pointer, and
// drops the oldest history first.
func TestClaimViewFitsBudget(t *testing.T) {
	const total = 19744
	pending := "pending first line\n" + strings.Repeat("p", 120000)
	req := bigConversation(t, 80, 3000, []string{pending})
	v := ClaimView("", claimInfo(), req, Budget{PerMessage: total, History: total, Total: total})
	if len(v) > total {
		t.Fatalf("claim view is %d bytes, budget %d", len(v), total)
	}
	for _, want := range []string{
		"SERVING RULES", "SESSION exp12-worker-i41", "TOOLS (60)", "PENDING (1 message(s) to answer)",
		"── tool result for call_p000 (Bash)", "pending first line", "NEXT: brain_reply",
		"brain_read part=system offset=", "earlier message(s) not shown — brain_read part=history offset=0",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("claim view lacks %q", want)
		}
	}
	if strings.Contains(v, "round 0 output") {
		t.Error("the oldest history should be dropped first")
	}
	// The pending result is paged: its pointer resumes exactly where the view
	// stopped.
	m := messagePtrRE.FindAllStringSubmatch(v, -1)
	if len(m) == 0 {
		t.Fatal("the truncated pending result has no brain_read pointer")
	}
	last := m[len(m)-1]
	idx, _ := strconv.Atoi(last[1])
	off, _ := strconv.Atoi(last[2])
	if idx != len(req.Messages)-1 {
		t.Fatalf("pointer names message %d, want the pending result %d", idx, len(req.Messages)-1)
	}
	shownHead := pending[:off]
	if !strings.Contains(v, shownHead[len(shownHead)-50:]) {
		t.Error("the view should show the pending result up to the pointer's offset")
	}
	page, err := ReadPage(req, "message", idx, off, 100, Budget{})
	if err != nil || !strings.HasPrefix(pending[off:], strings.SplitN(page, "\n…", 2)[0]) {
		t.Errorf("the pointer does not resume the pending result: %q, %v", page[:min(len(page), 80)], err)
	}
}

// With room to spare after the pending turn, a claim view keeps the newest
// history and drops the oldest.
func TestClaimViewDropsOldestHistory(t *testing.T) {
	const total = 19744
	req := conversation(t, 40, 80, 3000, []string{"small pending"})
	v := ClaimView("", claimInfo(), req, Budget{Total: total})
	if len(v) > total {
		t.Fatalf("claim view is %d bytes, budget %d", len(v), total)
	}
	if !strings.Contains(v, "round 79 output") || !strings.Contains(v, "round 78 output") || strings.Contains(v, "round 0 output") {
		t.Error("history should keep the newest rounds and drop the oldest")
	}
	if !strings.Contains(v, "You are the worker.") || !strings.Contains(v, "- tool_59:") || !strings.Contains(v, "small pending") {
		t.Error("the system prompt, the whole tool index and the pending result should all fit")
	}
	m := regexp.MustCompile(`… (\d+) earlier message\(s\) not shown — brain_read part=history offset=0`).FindStringSubmatch(v)
	if m == nil {
		t.Fatal("no pointer to the dropped history")
	}
}

// Many pending results share the budget: each keeps a head and a pointer.
func TestClaimViewSharesPendingBudget(t *testing.T) {
	const total = 19744
	var pending []string
	for i := 0; i < 12; i++ {
		pending = append(pending, fmt.Sprintf("result %d\n", i)+strings.Repeat("r", 9000))
	}
	req := bigConversation(t, 3, 100, pending)
	v := ClaimView("", claimInfo(), req, Budget{Total: total})
	if len(v) > total {
		t.Fatalf("claim view is %d bytes, budget %d", len(v), total)
	}
	for i := range pending {
		if !strings.Contains(v, fmt.Sprintf("result %d\n", i)) {
			t.Errorf("pending result %d lost its head", i)
		}
	}
	if n := len(messagePtrRE.FindAllString(v, -1)); n < len(pending) {
		t.Errorf("want a brain_read pointer per truncated result, got %d", n)
	}
}

// Too many pending messages for a head each: the first ones are shown and a
// history pointer names exactly where the rest start.
func TestClaimViewPendingOverflowPointer(t *testing.T) {
	const total = 6000
	var pending []string
	for i := 0; i < 80; i++ {
		pending = append(pending, fmt.Sprintf("out %02d ", i)+strings.Repeat("o", 400))
	}
	req := bigConversation(t, 2, 50, pending)
	v := ClaimView("", claimInfo(), req, Budget{Total: total})
	if len(v) > total {
		t.Fatalf("claim view is %d bytes, budget %d", len(v), total)
	}
	if !strings.Contains(v, "out 00 ") {
		t.Error("the first pending message should be shown")
	}
	m := regexp.MustCompile(`… (\d+) more message\(s\) not shown — brain_read part=history offset=(\d+)`).FindStringSubmatch(v)
	if m == nil {
		t.Fatalf("no pointer to the rest of the pending messages:\n%s", v[max(0, len(v)-600):])
	}
	rest, _ := strconv.Atoi(m[1])
	off, _ := strconv.Atoi(m[2])
	first := len(pending) - rest
	if strings.Contains(v, fmt.Sprintf("out %02d ", first)) {
		t.Errorf("message %d is both shown and pointed at", first)
	}
	page, err := ReadPage(req, "history", 0, off, 200, Budget{})
	if err != nil || !strings.HasPrefix(page, fmt.Sprintf("── tool result for call_p%03d (Bash)", first)) {
		t.Errorf("history offset %d should start at pending message %d, got %q (%v)", off, first, page[:min(80, len(page))], err)
	}
}

// A rewritten delta over a long history fits, drops the oldest messages first
// and keeps the pending ones.
func TestDeltaViewFitsBudget(t *testing.T) {
	const total = 19744
	var c Chain
	c.Next(mkReq(t, []oai.Message{sys("S"), user("old")}, nil), nil)
	req := bigConversation(t, 60, 2500, []string{"fresh result\n" + strings.Repeat("f", 3000)})
	d := c.Next(req, &Answer{TextOnly: true})
	if !d.Rewritten {
		t.Fatal("precondition: the second request rewrites the history")
	}
	v := DeltaView(SessionInfo{Session: "s", Turn: 2, Lease: "L1"}, req, d, Budget{Total: total})
	if len(v) > total {
		t.Fatalf("delta view is %d bytes, budget %d", len(v), total)
	}
	for _, want := range []string{"[REWRITTEN]", "fresh result", "earlier message(s) not shown — brain_read part=history offset=0", "NEXT: brain_reply"} {
		if !strings.Contains(v, want) {
			t.Errorf("delta view lacks %q", want)
		}
	}
	if strings.Contains(v, "round 0 output") || !strings.Contains(v, "round 59 output") {
		t.Error("the oldest messages should go first")
	}
}

// A follow-up turn with a huge tool result is paged within the budget.
func TestDeltaViewHugePending(t *testing.T) {
	const total = 19744
	var c Chain
	first := mkReq(t, []oai.Message{sys("S"), user("go")}, nil)
	c.Next(first, nil)
	huge := "head line\n" + strings.Repeat("z", 200000)
	req := mkReq(t, []oai.Message{sys("S"), user("go"), asst("", call("call_a", "Bash", `{}`)), toolMsg("call_a", huge)}, nil)
	d := c.Next(req, &Answer{ToolCallIDs: []string{"call_a"}})
	v := DeltaView(SessionInfo{Session: "s", Turn: 2, Lease: "L1"}, req, d, Budget{Total: total})
	if len(v) > total {
		t.Fatalf("delta view is %d bytes, budget %d", len(v), total)
	}
	if !strings.Contains(v, "head line") || !strings.Contains(v, "brain_read part=message index=3 offset=") || !strings.HasSuffix(v, "NEXT: brain_reply(session, lease, text?, rationale?, tool_calls[])") {
		t.Errorf("huge result should show its head and a pointer:\n%s", v[len(v)-300:])
	}
}

// Cuts never split a UTF-8 sequence.
func TestCutsAreRuneSafe(t *testing.T) {
	s := strings.Repeat("é", 50) // 2 bytes each
	for max := 1; max < 20; max++ {
		shown, _, _ := capText(s, max)
		if !utf8.ValidString(shown) {
			t.Fatalf("capText(%d) split a rune: %q", max, shown)
		}
		page := pageText(s, 0, max, "message", 0)
		if !utf8.ValidString(page) {
			t.Fatalf("pageText(%d) split a rune: %q", max, page)
		}
	}
	if got := firstLine(strings.Repeat("ü", 100), 7); !utf8.ValidString(got) {
		t.Errorf("firstLine split a rune: %q", got)
	}
}

// The history pointer of a view resumes the rendered history at a message
// boundary.
func TestHistoryOffsetMatchesRenderedHistory(t *testing.T) {
	req := bigConversation(t, 5, 300, []string{"x"})
	_, all := SplitSystem(req)
	names := toolNameByID(req)
	rendered := renderHistory(req)
	for _, m := range all {
		off := historyOffset(all, names, m.Index)
		if !strings.HasPrefix(rendered[off:], renderMessage(m, names, 1<<30)) {
			t.Fatalf("offset %d of message %d does not start its rendering", off, m.Index)
		}
	}
	if historyPtrRE.FindString("brain_read part=history offset=12") == "" {
		t.Fatal("regexp sanity")
	}
}
