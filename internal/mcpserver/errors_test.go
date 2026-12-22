package mcpserver

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"artex-mcp/internal/artexapi"
)

// ARTEX's own 4xx reasons reach the caller as one sanitised, bounded line;
// 5xx answers keep a status summary and transport failures the generic text.
func TestAPIErrorRefusals(t *testing.T) {
	long := strings.Repeat("x", 500)
	cases := []struct {
		err      error
		want     string
		mustNot  []string
		maxRunes int
	}{
		{&artexapi.Error{Method: "POST", Route: "/api/tasks", Status: 400, Reason: "goal\n is \x07too\tvague\r\n"},
			"ARTEX refused (400): goal is too vague", nil, 0},
		{&artexapi.Error{Method: "POST", Route: "/api/tasks/{id}/control", Status: 422, Reason: "task is \u202edone"},
			"ARTEX refused (422): task is done", nil, 0},
		{&artexapi.Error{Status: 409}, "ARTEX refused (409): the task or resource is busy; try again", nil, 0},
		{&artexapi.Error{Status: 404}, "ARTEX refused (404): not found", nil, 0},
		{&artexapi.Error{Status: 429, Reason: "slow down", RetryAfter: 3 * time.Second}, "ARTEX refused (429): slow down (retry after 3s)", nil, 0},
		{&artexapi.Error{Status: 400, Reason: long}, "", nil, len("ARTEX refused (400): ") + 200},
		{&artexapi.Error{Method: "POST", Route: "/api/tasks", Status: 500, Reason: "PROVIDER-SECRET"},
			"ARTEX /api/tasks returned 500", []string{"PROVIDER-SECRET"}, 0},
		{&artexapi.Error{Method: "POST", Route: "/api/tasks", Status: 502}, "ARTEX /api/tasks returned 502", nil, 0},
		{fmt.Errorf("artexapi: POST /api/tasks: %w", errors.New("dial tcp 10.9.8.7:8787: connect: connection refused")),
			"the ARTEX request failed; check brain_status for connectivity", []string{"10.9.8.7"}, 0},
	}
	for _, c := range cases {
		got := apiError(c.err).Error()
		if c.want != "" && got != c.want {
			t.Errorf("apiError(%v) = %q, want %q", c.err, got, c.want)
		}
		if strings.ContainsAny(got, "\n\r\t\x07") {
			t.Errorf("apiError(%v) is not one clean line: %q", c.err, got)
		}
		for _, bad := range c.mustNot {
			if strings.Contains(got, bad) {
				t.Errorf("apiError(%v) leaks %q: %q", c.err, bad, got)
			}
		}
		if c.maxRunes > 0 && utf8.RuneCountInString(got) > c.maxRunes {
			t.Errorf("apiError(long reason) has %d characters, want at most %d", utf8.RuneCountInString(got), c.maxRunes)
		}
	}
}

// Operate tools: ARTEX answers through apiError, input checks verbatim,
// transport and decoding failures generic.
func TestOperateErrorClassifies(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&artexapi.Error{Status: 400, Reason: "bad goal"}, "ARTEX refused (400): bad goal"},
		{errors.New("artexapi: a task needs a goal or a description"), "a task needs a goal or a description"},
		{errors.New("artexapi: seconds must be 1..3600"), "seconds must be 1..3600"},
		{errors.New("extend needs seconds (1..3600)"), "extend needs seconds (1..3600)"},
		{artexapi.ErrFindingNotInTask, "finding is not part of this task"},
		{artexapi.ErrClosed, errARTEXFailed.Error()},
		{fmt.Errorf("artexapi: POST /api/chat: %w", errors.New("read: connection reset by peer")), errARTEXFailed.Error()},
		{errors.New("artexapi: POST /api/tasks: response larger than 1024 bytes"), errARTEXFailed.Error()},
		{errors.New("artexapi: login: malformed answer"), errARTEXFailed.Error()},
		{fmt.Errorf("%w: POST /api/x", artexapi.ErrNotAllowed), "that ARTEX call is not permitted by artex-mcp"},
	}
	for _, c := range cases {
		if got := operateError(c.err).Error(); got != c.want {
			t.Errorf("operateError(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	if controlOutcome(errors.New("artexapi: seconds must be 1..3600")) != outInvalid ||
		controlOutcome(fmt.Errorf("artexapi: x: %w", errors.New("eof"))) != outError {
		t.Error("controlOutcome should tell input errors from failures")
	}
}

// End to end: artex_task_create and artex_control show ARTEX's 4xx reason and
// hide a 5xx body.
func TestOperateToolsShowARTEXRefusals(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	rig.artex.failRoute("POST /api/tasks", http.StatusBadRequest, `{"error":"goal must name\nan in-scope target"}`)
	res, err := a.Call(t.Context(), "artex_task_create", map[string]any{"name": "Zeta", "goal": "find a bug", "llm_profile_ids": []int64{1}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || res.Text != "ARTEX refused (400): goal must name an in-scope target" {
		t.Fatalf("artex_task_create on a 400 = %s", res.Describe())
	}

	rig.artex.failRoute("POST /api/tasks/{id}/control", http.StatusConflict, `{"error":"task 1 is already paused"}`)
	res, err = a.Call(t.Context(), "artex_control", map[string]any{"task": 1, "action": "pause"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || res.Text != "ARTEX refused (409): task 1 is already paused" {
		t.Fatalf("artex_control on a 409 = %s", res.Describe())
	}

	rig.artex.failRoute("POST /api/tasks/{id}/control", http.StatusInternalServerError, `{"error":"upstream provider said: sk-PROVIDER-SECRET"}`)
	res, err = a.Call(t.Context(), "artex_control", map[string]any{"task": 1, "action": "pause"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || strings.Contains(res.Text, "SECRET") || !strings.Contains(res.Text, "returned 500") {
		t.Fatalf("artex_control on a 500 = %s", res.Describe())
	}

	// The ARTEX client's own input check names the problem instead of the
	// generic failure.
	res, err = a.Call(t.Context(), "artex_task_create", map[string]any{"name": "Zeta", "goal": "", "llm_profile_ids": []int64{1}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || res.Text != "a task needs a goal or a description" {
		t.Fatalf("artex_task_create without goal = %s", res.Describe())
	}
}
