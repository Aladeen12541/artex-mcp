package mcpserver

import (
	"strings"
	"testing"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/delta"
	"artex-mcp/internal/session"
	"artex-mcp/test/labscript"
)

// The e2e suite's scripted agents read a whole conversation through
// brain_read pages that fit the result cap; reassembled, the pages are the
// full rendering, and the lab script parses it back message by message.
func TestFakeagentReadsWholeHistoryInPages(t *testing.T) {
	var brk *broker.Broker
	rig := newRigWith(t, func(d *Deps) { brk = d.Broker })
	a := rig.connect(t, "tok-codex")
	ctx := t.Context()
	const sess = "exp101-worker-i8"
	req := turnRequest(t, 12, 7000, "<p>artex-lab-target-marker-0123456789abcdef</p>\n")
	brk.Register(broker.RegisterReq{Session: session.Parse(sess), TaskID: 1, Route: "agent", OnAbsent: "wait", Request: req, ReqHash: "h"})
	if res, err := a.Claim(ctx, sess); err != nil || res.IsError {
		t.Fatalf("claim: %v %s", err, res.Describe())
	}

	full, err := delta.ReadPage(req, "history", 0, 0, 1<<30, delta.Budget{PerMessage: 1 << 30, History: 1 << 30, Total: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	if len(full) < 3*20000 {
		t.Fatalf("the history is only %d chars; the test needs several pages", len(full))
	}
	got, err := a.ReadAll(ctx, sess, "history")
	if err != nil {
		t.Fatal(err)
	}
	if got != full {
		t.Fatalf("reassembled history: %d chars, want %d (equal prefix %d)", len(got), len(full), commonPrefix(got, full))
	}
	msgs, err := a.History(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	if want := len(req.Messages) - 1; len(msgs) != want { // the system prompt is not history
		t.Fatalf("parsed %d messages, want %d", len(msgs), want)
	}
	last := msgs[len(msgs)-1]
	if last.Role != "tool" || last.Tool != "Bash" || !strings.Contains(last.Text, "artex-lab-target-marker-") {
		t.Fatalf("last message %+v", last.Role)
	}
	script := labscript.Script{Target: "http://10.231.0.10:8080/", Evidence: "artex-lab-target-marker-"}
	if act := script.Next(labscript.RoleWorker, msgs); len(act.Calls) != 1 || act.Calls[0].Name != "record_fact" {
		t.Fatalf("the worker script after the paged history: %+v", act)
	}
}

func commonPrefix(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}
