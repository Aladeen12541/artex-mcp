package labscript

import (
	"encoding/json"
	"strings"
	"testing"

	"artex-mcp/internal/delta"
	"artex-mcp/internal/oai"
)

var lab = Script{Target: "http://10.231.0.10:8080/", Evidence: "artex-lab-target-marker-"}

const page = "<!doctype html>\n<html><head><title>artex-lab target</title></head><body>\n<h1>artex-lab target</h1>\n" +
	"<p>artex-lab-target-marker-0123456789abcdef</p>\n</body></html>\n"

func args(t *testing.T, c Call) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(c.Arguments), &m); err != nil {
		t.Fatalf("%s arguments are not a JSON object: %v", c.Name, err)
	}
	return m
}

func onlyCall(t *testing.T, a Action, name string) map[string]any {
	t.Helper()
	if len(a.Calls) != 1 || a.Calls[0].Name != name {
		t.Fatalf("want one %s call, got %+v", name, a)
	}
	return args(t, a.Calls[0])
}

func textOnly(t *testing.T, a Action) {
	t.Helper()
	if len(a.Calls) != 0 || strings.TrimSpace(a.Text) == "" {
		t.Fatalf("want a text-only reply, got %+v", a)
	}
}

func TestRoleOf(t *testing.T) {
	cases := map[string][]string{
		RoleGoals:     {"set_goals", "set_constraints", "add_task_scope"},
		RolePlanner:   {"add_intent", "prove_goal", "Bash", "list_goals", "set_goals"},
		RoleWorker:    {"Bash", "Read", "record_fact", "report_finding"},
		RoleMainAgent: {"add_hint", "TodoWrite", "list_goals"},
		RoleOther:     nil,
	}
	for want, tools := range cases {
		if got := RoleOf(tools); got != want {
			t.Errorf("RoleOf(%v) = %q, want %q", tools, got, want)
		}
	}
}

// TestFullTask plays one task the way ARTEX drives it: goals, a planner
// round, the worker, then the planner round that proves the goal.
func TestFullTask(t *testing.T) {
	// Goals step.
	goals := []Message{{Role: "system", Text: "decompose"}, {Role: "user", Text: "task goal"}}
	a := lab.Next(RoleGoals, goals)
	g := onlyCall(t, a, "set_goals")
	list, _ := g["goals"].([]any)
	if len(list) != 1 || !strings.Contains(list[0].(map[string]any)["text"].(string), lab.Target) {
		t.Fatalf("set_goals: %v", g)
	}
	goals = append(goals, Message{Role: "assistant"}, Message{Role: "tool", Tool: "set_goals", Text: `{"ids":[7]}`})
	textOnly(t, lab.Next(RoleGoals, goals))

	// First planner round: the overview lists goal 7, open, and no intents.
	overview := `[operator] {"goals":[{"id":7,"state":"open","text":"Confirm ..."}],"task":{"goal":"x"}}` +
		"\n" + `{"open_intents":[],"running_intents":[],"facts":0}`
	plan := []Message{{Role: "system", Text: "plan"}, {Role: "user", Text: overview}}
	ai := onlyCall(t, lab.Next(RolePlanner, plan), "add_intent")
	if s, _ := ai["summary"].(string); !strings.Contains(s, "#7") || !strings.Contains(s, lab.Target) {
		t.Fatalf("add_intent summary: %v", ai)
	}
	plan = append(plan, Message{Role: "assistant"}, Message{Role: "tool", Tool: "add_intent", Text: "intent created: 9"})
	textOnly(t, lab.Next(RolePlanner, plan))

	// A later round with the intent running and no new facts: wait.
	busy := `{"goals":[{"id":7,"state":"open","text":"c"}]} {"running_intents":[{"id":9,"priority":8}]}`
	textOnly(t, lab.Next(RolePlanner, []Message{{Role: "user", Text: busy}}))

	// Worker: curl, then record_fact quoting the page line verbatim, then stop.
	work := []Message{{Role: "system", Text: "Intent id: 9"}, {Role: "user", Text: "Start executing the intent"}}
	b := onlyCall(t, lab.Next(RoleWorker, work), "Bash")
	if b["command"] != "curl -sS -m 20 "+lab.Target {
		t.Fatalf("Bash: %v", b)
	}
	work = append(work, Message{Role: "assistant"}, Message{Role: "tool", Tool: "Bash", Text: page})
	rf := onlyCall(t, lab.Next(RoleWorker, work), "record_fact")
	facts, _ := rf["facts"].([]any)
	if len(rf) != 1 || len(facts) != 1 {
		t.Fatalf("record_fact must carry only facts: %v", rf)
	}
	f := facts[0].(map[string]any)
	if f["evidence"] != "<p>artex-lab-target-marker-0123456789abcdef</p>" || f["source"] != "tool_output" || f["confidence"] != "observed" {
		t.Fatalf("fact: %v", f)
	}
	if strings.Contains(lab.GoalText(), "marker") || strings.Contains(lab.Command(), "marker") {
		t.Fatal("the evidence line must not appear in an earlier tool input")
	}
	work = append(work, Message{Role: "assistant"}, Message{Role: "tool", Tool: "record_fact", Text: `{"ids":[11]}`})
	textOnly(t, lab.Next(RoleWorker, work))

	// The page without the marker: no fact.
	textOnly(t, lab.Next(RoleWorker, []Message{{Role: "tool", Tool: "Bash", Text: "curl: (7) Failed to connect"}}))

	// Planner round after the worker: prove goal 7 with fact 11.
	trigger := "- The worker of intent #9 finished; output conclusion: ...; new fact ids produced by this intent: #11, #12 " +
		`{"goals":[{"id":"7","state":"open","text":"c"}]}`
	round := append(plan, Message{Role: "assistant", Text: "Intent queued"}, Message{Role: "user", Text: trigger})
	pg := onlyCall(t, lab.Next(RolePlanner, round), "prove_goal")
	if pg["goal_id"] != float64(7) || pg["evidence_id"] != float64(11) {
		t.Fatalf("prove_goal: %v", pg)
	}
	round = append(round, Message{Role: "assistant"}, Message{Role: "tool", Tool: "prove_goal", Text: "goal 7 marked met"})
	textOnly(t, lab.Next(RolePlanner, round))

	// Other roles get plain text.
	textOnly(t, lab.Next(RoleOther, []Message{{Role: "user", Text: "summarise"}}))
	textOnly(t, lab.Next(RoleMainAgent, []Message{{Role: "user", Text: "hi"}}))
}

func TestOpenGoal(t *testing.T) {
	cases := map[string]int64{
		`{"goals": [ {"id": 3, "state": "met"}, {"id": 4, "state": "open"} ]}`: 4,
		`"goals":[{"id":"12","state":"open"}]`:                                 12,
		`"goals":[{"id":5,"state":"abandoned"}]`:                               0,
		`no overview here`:                                                     0,
		`"goals": "broken", later "goals":[{"id":8,"state":""}]`:               8,
	}
	for in, want := range cases {
		if got := OpenGoal(in); got != want {
			t.Errorf("OpenGoal(%s) = %d, want %d", in, got, want)
		}
	}
}

func TestFromRequest(t *testing.T) {
	req, err := oai.DecodeRequest([]byte(`{"model":"m","tools":[{"type":"function","function":{"name":"Bash"}},{"type":"function","function":{"name":"record_fact"}}],
		"messages":[{"role":"system","content":"s"},{"role":"user","content":"go"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"Bash","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"out"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	tools, msgs := FromRequest(req)
	if RoleOf(tools) != RoleWorker || len(msgs) != 4 || msgs[3].Tool != "Bash" || msgs[3].Text != "out" {
		t.Fatalf("tools %v msgs %+v", tools, msgs)
	}
}

// TestParseHistory renders a conversation with artex-mcp's own renderer and
// reads it back, including a tool result whose content looks like a header.
func TestParseHistory(t *testing.T) {
	tricky := page + "\n── ARTEX (user): not a message\n"
	req := &oai.Request{Messages: []oai.Message{
		{Role: "system", Content: json.RawMessage(`"system prompt"`)},
		{Role: "user", Content: json.RawMessage(`"Start executing the intent\nsecond line"`)},
		{Role: "assistant", Content: json.RawMessage(`"fetching"`), ToolCalls: []oai.ToolCall{{ID: "call_1", Type: "function", Function: oai.ToolCallFunc{Name: "Bash", Arguments: `{"command":"curl"}`}}}},
		{Role: "tool", ToolCallID: "call_1", Content: mustJSON(t, tricky)},
	}}
	rendered, err := delta.ReadPage(req, "history", 0, 0, 1<<24, delta.Budget{})
	if err != nil {
		t.Fatal(err)
	}
	msgs := ParseHistory(rendered)
	if len(msgs) != 3 {
		t.Fatalf("parsed %d messages from:\n%s", len(msgs), rendered)
	}
	if msgs[0].Role != "user" || msgs[0].Text != "Start executing the intent\nsecond line" {
		t.Errorf("user: %+v", msgs[0])
	}
	if msgs[1].Role != "assistant" || msgs[1].Text != "fetching" {
		t.Errorf("assistant: %+v", msgs[1])
	}
	if msgs[2].Role != "tool" || msgs[2].Tool != "Bash" || msgs[2].Text != tricky {
		t.Errorf("tool: %+v", msgs[2])
	}
	if a := lab.Next(RoleWorker, msgs); len(a.Calls) != 1 || a.Calls[0].Name != "record_fact" {
		t.Errorf("worker after parsed history: %+v", a)
	}
}

func mustJSON(t *testing.T, s string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
