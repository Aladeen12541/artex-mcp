package status

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func sampleView() View {
	return View{
		Now:            time.Unix(1_700_000_000, 0).UTC(),
		Version:        "test",
		Principal:      "pA",
		Health:         Health{ArtexOK: true, DBConfigured: true, DBOK: true, DBNote: "verified", UpstreamNote: "https://up.example"},
		AttachedLabels: []string{"codex"},
		Leases:         1,
		Pending:        []PendingTurn{{Session: "exp12-plan", TaskID: 12, Role: "planner", State: "open", WaitingSecs: 3}},
		Routes:         []Route{{TaskID: 12, Role: "planner", Route: "agent:codex", OnAbsent: "upstream"}},
		Retention:      "720h0m0s",
		Turns:          4,
		Actions:        9,
		Tasks:          []TaskLine{{TaskID: 12, Turns: 4, ByRoute: map[string]int{"agent": 4}, ByOutcome: map[string]int{"ok": 8, "denied": 1}, Actions: 9, DeniedActions: 1}},
	}
}

func TestWriteJSON(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteJSON(&buf, sampleView()); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	if got["principal"] != "pA" || got["version"] != "test" {
		t.Fatalf("unexpected fields: %v", got)
	}
	if tasks, ok := got["tasks"].([]any); !ok || len(tasks) != 1 {
		t.Fatalf("tasks = %v", got["tasks"])
	}
}

func TestWriteHTMLContents(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteHTML(&buf, sampleView()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"artex-mcp", "pA", "exp12-plan", "agent:codex", "ok"} {
		if !strings.Contains(out, want) {
			t.Fatalf("HTML missing %q", want)
		}
	}
}

func TestWriteHTMLEscapesPrincipal(t *testing.T) {
	v := sampleView()
	v.Principal = "<script>alert(1)</script>"
	v.Pending[0].Session = "<img src=x onerror=1>"
	var buf bytes.Buffer
	if err := WriteHTML(&buf, v); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, "<script>alert") || strings.Contains(out, "<img src=x") {
		t.Fatal("HTML did not escape attacker-controlled text")
	}
	if !strings.Contains(out, "&lt;script&gt;") {
		t.Fatal("expected escaped principal in output")
	}
}

func TestWriteHTMLDBNotConfigured(t *testing.T) {
	v := sampleView()
	v.Health.DBConfigured = false
	var buf bytes.Buffer
	if err := WriteHTML(&buf, v); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "not configured") {
		t.Fatal("expected 'not configured' for the database row")
	}
}
