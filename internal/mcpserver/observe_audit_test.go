package mcpserver

import (
	"strings"
	"testing"
)

// A section ARTEX did not answer is reported as unavailable, never left out
// as if it were empty. The fake ARTEX serves none of these routes (404).
func TestArtexTaskSaysWhatItCouldNotRead(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	res, err := a.Call(t.Context(), "artex_task", map[string]any{
		"task": 1, "sections": []string{"status", "goals", "intents", "findings", "approvals", "llm", "coverage"},
	})
	if err != nil || res.IsError {
		t.Fatalf("artex_task = %v %+v", err, res)
	}
	for _, want := range []string{
		"goals: unavailable (ARTEX refused (404): not found)",
		"intents: unavailable (ARTEX refused (404): not found)",
		"findings: unavailable (ARTEX refused (404): not found)",
		"pending approvals: unavailable (ARTEX refused (404): not found)",
		"llm resolution: unavailable (ARTEX refused (404): not found)",
		"coverage: unavailable (ARTEX refused (404): not found)",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("artex_task lacks %q:\n%s", want, res.Text)
		}
	}
}

// A poll that could not read ARTEX is audited as unavailable, not ok.
func TestStaleEventsAreNotAuditedAsOK(t *testing.T) {
	rig := newRig(t) // the fake ARTEX serves no activity history: polls are stale
	a := rig.connect(t, "tok-codex")
	res, err := a.Call(t.Context(), "artex_events", map[string]any{"task": 1})
	if err != nil || res.IsError || !strings.Contains(res.Text, "status: stale") {
		t.Fatalf("artex_events = %v %+v", err, res)
	}
	if !hasOutcome(rig.rec, "artex_events", decAllow, outUnavailable) || hasOutcome(rig.rec, "artex_events", decAllow, outOK) {
		t.Errorf("a stale poll was not audited as unavailable: %+v", rig.rec.Actions)
	}
}
