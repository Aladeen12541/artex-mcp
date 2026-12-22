package mcpserver

import (
	"testing"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/delta"
	"artex-mcp/internal/session"
)

// An agent reads a whole conversation through brain_read pages that fit the
// result cap; reassembled, the pages are the full rendering.
func TestFakeagentReadsWholeHistoryInPages(t *testing.T) {
	var brk *broker.Broker
	rig := newRigWith(t, func(d *Deps) { brk = d.Broker })
	a := rig.connect(t, "tok-codex")
	ctx := t.Context()
	const sess = "exp101-worker-i8"
	req := turnRequest(t, 12, 7000, "<p>target-marker-0123456789abcdef</p>\n")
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
}

func commonPrefix(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}
