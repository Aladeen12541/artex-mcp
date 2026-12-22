package fakeagent

import (
	"testing"

	"artex-mcp/test/labscript"
)

// The texts below follow internal/mcpserver/brain.go's renderings.

func TestParseNext(t *testing.T) {
	text := "2 claimable session(s):\n" +
		"  exp12-worker-i34 · worker · task 7 · intent 34 · waiting 3s · route agent:claude-code\n" +
		"      Serves goal #5: fetch http://10.231.0.10:8080/\n" +
		"  exp12-planner · planner · task 7 · waiting 0s · route agent\n" +
		"NEXT: brain_claim(session) to take a lease and read the turn"
	got := ParseNext(text)
	want := []Pending{
		{Session: "exp12-worker-i34", Role: "worker", Task: 7, Intent: 34, Route: "agent:claude-code"},
		{Session: "exp12-planner", Role: "planner", Task: 7, Route: "agent"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: got %+v want %+v", i, got[i], want[i])
		}
	}
	if len(ParseNext("no claimable sessions for you right now; call brain_next again to keep polling")) != 0 {
		t.Error("empty listing parsed as sessions")
	}
}

func TestParseLease(t *testing.T) {
	if l, ok := ParseLease("LEASE L0123abcd (expires 2026-12-21T10:00:00Z)\n\nSESSION exp1-goals"); !ok || l != "L0123abcd" {
		t.Errorf("lease %q %v", l, ok)
	}
	if _, ok := ParseLease("access denied"); ok {
		t.Error("parsed a lease from an error")
	}
}

func TestParseOutcome(t *testing.T) {
	cases := []struct {
		r        Result
		kind     string
		approval int64
	}{
		{Result{Text: "SESSION exp1-worker-i2 · worker · task 1\nTURN 2"}, "delta", 0},
		{Result{Text: "running: ARTEX is executing this turn's tool call(s). Call brain_wait to continue.\nin flight: Bash\nwaiting_on: approval #42 (tool Bash) — a human must decide it in ARTEX"}, "running", 42},
		{Result{Text: "running: ARTEX is executing this turn's tool call(s). Call brain_wait to continue.\nwaiting_on: tool Bash"}, "running", 0},
		{Result{Text: "ended: the turn finished with a text-only reply and no follow-up."}, "ended", 0},
		{Result{Text: "cancelled: ARTEX ended the turn"}, "cancelled", 0},
		{Result{Text: "lease expired or not yours: call brain_claim again", IsError: true}, "error", 0},
	}
	for _, c := range cases {
		o := ParseOutcome(c.r)
		if o.Kind != c.kind || o.Approval != c.approval {
			t.Errorf("%q: got %s #%d, want %s #%d", c.r.Text, o.Kind, o.Approval, c.kind, c.approval)
		}
	}
}

func TestCalls(t *testing.T) {
	calls, err := Calls(labscript.Action{Calls: []labscript.Call{{Name: "Bash", Arguments: `{"command":"curl -sS x"}`}}})
	if err != nil || len(calls) != 1 || calls[0].Name != "Bash" || calls[0].Arguments["command"] != "curl -sS x" {
		t.Fatalf("calls %+v err %v", calls, err)
	}
	if _, err := Calls(labscript.Action{Calls: []labscript.Call{{Name: "x", Arguments: "not json"}}}); err == nil {
		t.Fatal("bad arguments accepted")
	}
}
