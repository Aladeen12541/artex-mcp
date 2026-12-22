package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/broker"
	"artex-mcp/internal/config"
	"artex-mcp/internal/core"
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

// Access withdrawn while artex_events waits ends the poll with a refusal: the
// activity that arrived meanwhile is not shown, and the audit has the deny.
func TestEventsRechecksAccessAfterTheWait(t *testing.T) {
	for name, withdraw := range map[string]func(*testRig){
		"grant":     func(r *testRig) { r.access.Revoke("p-codex", 1, core.GrantReview) },
		"principal": func(r *testRig) { r.access.RemovePrincipal("p-codex") },
	} {
		t.Run(name, func(t *testing.T) {
			rig := newRig(t)
			rig.artex.serveLists(fakeLists{History: 5, Nodes: 1, NodesTotal: 1})
			a := rig.connect(t, "tok-codex")
			res, err := a.Call(t.Context(), "artex_events", map[string]any{"task": 1})
			if err != nil || res.IsError {
				t.Fatalf("baseline: %v %s", err, res.Describe())
			}
			m := cursorRE.FindStringSubmatch(res.Text)
			if m == nil {
				t.Fatalf("no cursor in:\n%s", res.Text)
			}
			go func() {
				time.Sleep(100 * time.Millisecond)
				withdraw(rig)
				rig.artex.serveLists(fakeLists{History: 9, Nodes: 1, NodesTotal: 1})
			}()
			res, err = a.Call(t.Context(), "artex_events", map[string]any{"task": 1, "cursor": m[1], "wait_s": 20})
			if err != nil {
				t.Fatal(err)
			}
			if !res.IsError || strings.Contains(res.Text, "row ") {
				t.Errorf("artex_events answered an agent without access:\n%s", res.Text)
			}
			if !hasOutcome(rig.rec, "artex_events", decDeny, outDenied) {
				t.Errorf("the refusal is not in the audit: %+v", rig.rec.Actions)
			}
		})
	}
}

// approvalItems makes n pending Bash approvals, newest first, with ids n..1.
func approvalItems(n int) []artexapi.InterceptItem {
	out := make([]artexapi.InterceptItem, n)
	for i := range out {
		id := n - i
		out[i] = artexapi.InterceptItem{ID: artexapi.ID(id), Status: "pending", ToolName: "Bash", AgentName: "worker",
			ToolInput: json.RawMessage(fmt.Sprintf(`{"command":"run %d"}`, id))}
	}
	return out
}

// ARTEX pages filtered approvals, 20 at a time unless asked for more:
// artex_task counts them all.
func TestArtexTaskCountsEveryPendingApproval(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	for n, want := range map[int]string{
		0:   "pending approvals: 0\n",
		45:  "pending approvals: 45\n",
		250: "pending approvals: 250 (the newest 100 shown)\n",
	} {
		items := append(approvalItems(n), artexapi.InterceptItem{ID: 9000, Status: "allowed", ToolName: "Bash"})
		rig.artex.serveLists(fakeLists{Approvals: items})
		res, err := a.Call(t.Context(), "artex_task", map[string]any{"task": 1, "sections": []string{"approvals"}})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(res.Text, "human decision only"); !strings.Contains(res.Text+"\n", want) || got != min(n, 100) {
			t.Errorf("%d pending: %d listed in\n%s", n, got, res.Text)
		}
	}
}

// The approval that blocks a turn is found on any page of the list, and an
// exact match wins over a newer approval of the same tool.
func TestMatchApprovalReadsEveryPage(t *testing.T) {
	fa := &fakeArtex{}
	fa.serveLists(fakeLists{Approvals: approvalItems(250)})
	ts := httptest.NewServer(fa.handler())
	t.Cleanup(ts.Close)
	api, err := artexapi.New(artexapi.Options{BaseURL: ts.URL, Username: "svc", Password: config.NewSecret("pw")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { api.Close(context.Background()) })
	s := &Server{deps: Deps{API: api}}
	for _, id := range []int64{250, 200, 1} {
		call := broker.ToolCall{Name: "Bash", Arguments: fmt.Sprintf(`{"command": "run %d"}`, id)}
		if got, _, ok := s.matchApproval(t.Context(), 1, []broker.ToolCall{call}); !ok || got != id {
			t.Errorf("approval %d matched as %d, %v", id, got, ok)
		}
	}
	// review reads them all too.
	if items, err := newReviewData(api, nil).Approvals(t.Context(), 1); err != nil || len(items) != 250 {
		t.Errorf("review sees %d approvals, %v", len(items), err)
	}
}

// ARTEX's enabled flag is its capture switch now; what was recorded before it
// was turned off is still there.
func TestTrafficShowsRecordedExchangesWithCaptureOff(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	call := func(l fakeLists) string {
		t.Helper()
		rig.artex.serveLists(l)
		res, err := a.Call(t.Context(), "artex_traffic", map[string]any{"task": 1})
		if err != nil || res.IsError {
			t.Fatalf("artex_traffic: %v %s", err, res.Describe())
		}
		return res.Text
	}
	if text := call(fakeLists{Exchanges: 3, ExchangeTotal: 3, CaptureOff: true}); !strings.Contains(text, "3 of 3 exchange(s)") ||
		!strings.Contains(text, "x3 ") || !strings.Contains(text, "capture is off") {
		t.Errorf("recorded exchanges with capture off:\n%s", text)
	}
	if text := call(fakeLists{CaptureOff: true}); !strings.Contains(text, "0 of 0 exchange(s)") || !strings.Contains(text, "capture is off") {
		t.Errorf("nothing recorded, capture off:\n%s", text)
	}
	if text := call(fakeLists{Exchanges: 3, ExchangeTotal: 3}); strings.Contains(text, "capture is off") {
		t.Errorf("capture on:\n%s", text)
	}
}
