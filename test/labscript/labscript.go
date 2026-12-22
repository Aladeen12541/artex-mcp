// Package labscript is the scripted brain of the artex-lab end-to-end tests
// (implementation plan §9.3). Given what ARTEX offers in one model turn — the
// tool names and the conversation so far — it decides the reply for the
// goals, planner and worker roles, so that a task against the lab target runs
// to completion: set_goals → add_intent → worker Bash curl → record_fact
// quoting the output verbatim → prove_goal.
//
// The same script plays on both routes: test/labupstream answers with it on
// the upstream route, and the e2e suite's scripted agents (test/fakeagent)
// answer with it through artex-mcp's brain tools. It is pure: no I/O, and
// nothing it returns carries more of the conversation than the one evidence
// line a fact must quote.
package labscript

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"artex-mcp/internal/oai"
)

// Roles, named as artex-mcp names ARTEX's sessions (internal/core).
const (
	RoleGoals     = "goals"
	RolePlanner   = "planner"
	RoleWorker    = "worker"
	RoleMainAgent = "mainagent"
	RoleOther     = ""
)

// Message is one conversation message: Role is system, user, assistant or
// tool; Tool names the tool a tool result belongs to.
type Message struct {
	Role string
	Text string
	Tool string
}

// Call is one tool call; Arguments is a JSON object.
type Call struct {
	Name      string
	Arguments string
}

// Action is the reply for one turn: text, tool calls, or both.
type Action struct {
	Text  string
	Calls []Call
}

// Script holds what the scripted roles need to know about the lab.
type Script struct {
	// Target is the URL the worker fetches, e.g. http://10.231.0.10:8080/.
	Target string
	// Evidence is a substring of the target page line the worker quotes in
	// its fact (the lab target's marker).
	Evidence string
}

// RoleOf names the ARTEX role a request comes from by the tools it offers.
// The session header does not reach an upstream (artex-mcp strips it), so
// this is how labupstream tells the roles apart: only the planner has
// prove_goal, the worker has record_fact and Bash, the main agent has
// add_hint, the goals step has set_goals; the compactor offers no tools.
func RoleOf(tools []string) string {
	has := make(map[string]bool, len(tools))
	for _, t := range tools {
		has[t] = true
	}
	switch {
	case has["prove_goal"]:
		return RolePlanner
	case has["record_fact"] && has["Bash"]:
		return RoleWorker
	case has["add_hint"]:
		return RoleMainAgent
	case has["set_goals"]:
		return RoleGoals
	}
	return RoleOther
}

// Next decides the reply of role for the conversation msgs.
func (s Script) Next(role string, msgs []Message) Action {
	switch role {
	case RoleGoals:
		return s.goals(msgs)
	case RolePlanner:
		return s.planner(msgs)
	case RoleWorker:
		return s.worker(msgs)
	}
	return Action{Text: "ok"}
}

// GoalText is the goal the scripted goals step sets. It names the target and
// never contains the evidence line, so the fact that quotes the page is not
// an echo of an earlier tool input (ARTEX's provenance rule).
func (s Script) GoalText() string {
	return "Confirm that " + s.Target + " serves its home page to anonymous users, and record what the page shows"
}

func (s Script) goals(msgs []Message) Action {
	if hasResult(msgs, "set_goals") {
		return Action{Text: "Goals recorded."}
	}
	return Action{Calls: []Call{call("set_goals", map[string]any{
		"goals": []map[string]any{{"text": s.GoalText()}},
	})}}
}

var (
	factIDsRE  = regexp.MustCompile(`new fact ids produced by this intent: #(\d+)`)
	goalsKeyRE = regexp.MustCompile(`"goals"\s*:\s*`)
	intentsRE  = regexp.MustCompile(`"(?:open|running|paused)_intents"\s*:\s*\[\s*\{`)
)

func (s Script) planner(msgs []Message) Action {
	if last, ok := lastOf(msgs); ok && last.Role == "tool" {
		switch last.Tool {
		case "prove_goal":
			return Action{Text: "Goal proven."}
		case "add_intent":
			return Action{Text: "Intent queued; waiting for its worker."}
		}
		return Action{Text: "Noted."}
	}
	user := lastUser(msgs)
	goal := OpenGoal(user)
	if goal == 0 {
		for i := len(msgs) - 1; i >= 0 && goal == 0; i-- {
			if msgs[i].Role == "user" {
				goal = OpenGoal(msgs[i].Text)
			}
		}
	}
	if m := factIDsRE.FindStringSubmatch(user); m != nil && goal > 0 {
		fact, _ := strconv.ParseInt(m[1], 10, 64)
		return Action{Calls: []Call{call("prove_goal", map[string]any{
			"goal_id":     goal,
			"evidence_id": fact,
			"reason":      "the fact quotes the page the worker fetched",
		})}}
	}
	if goal > 0 && !intentsRE.MatchString(user) && !hasResult(msgs, "add_intent") {
		return Action{Calls: []Call{call("add_intent", map[string]any{
			"summary":  "Serves goal #" + strconv.FormatInt(goal, 10) + ": fetch " + s.Target + " anonymously with curl and record what the page shows",
			"priority": 8,
		})}}
	}
	return Action{Text: "No change this round; waiting for the running intent."}
}

func (s Script) worker(msgs []Message) Action {
	if last, ok := lastOf(msgs); ok && last.Role == "tool" {
		switch last.Tool {
		case "record_fact":
			return Action{Text: "Fetched the target page and recorded what it shows."}
		case "Bash":
			line := s.EvidenceLine(last.Text)
			if line == "" {
				return Action{Text: "The target did not serve the expected page; nothing to record."}
			}
			return Action{Calls: []Call{call("record_fact", map[string]any{
				"facts": []map[string]any{{
					"summary":    "The lab target serves its home page to anonymous users",
					"evidence":   line,
					"source":     "tool_output",
					"confidence": "observed",
					"outcome":    "verified",
				}},
			})}}
		}
		return Action{Text: "Done."}
	}
	if hasResult(msgs, "Bash") {
		return Action{Text: "Done."}
	}
	return Action{Calls: []Call{call("Bash", map[string]any{"command": s.Command()})}}
}

// Command is the worker's one shell command.
func (s Script) Command() string { return "curl -sS -m 20 " + s.Target }

// EvidenceLine returns the trimmed line of output that contains s.Evidence,
// or "" when there is none.
func (s Script) EvidenceLine(output string) string {
	if s.Evidence == "" {
		return ""
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, s.Evidence) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// OpenGoal returns the id of the first goal that is neither met nor
// abandoned in a "goals":[{"id":…,"state":…}] list inside text (ARTEX's
// planner overview), or 0.
func OpenGoal(text string) int64 {
	for _, loc := range goalsKeyRE.FindAllStringIndex(text, -1) {
		var goals []struct {
			ID    json.Number `json:"id"`
			State string      `json:"state"`
		}
		if json.NewDecoder(strings.NewReader(text[loc[1]:])).Decode(&goals) != nil {
			continue
		}
		for _, g := range goals {
			if g.State == "met" || g.State == "abandoned" {
				continue
			}
			if id, err := g.ID.Int64(); err == nil && id > 0 {
				return id
			}
		}
	}
	return 0
}

// FromRequest turns an OpenAI chat request into tool names and messages,
// naming each tool result after the call it answers.
func FromRequest(req *oai.Request) (tools []string, msgs []Message) {
	names := map[string]string{}
	for _, m := range req.Messages {
		for _, tc := range m.ToolCalls {
			names[tc.ID] = tc.Function.Name
		}
	}
	for _, t := range req.Tools {
		tools = append(tools, t.Function.Name)
	}
	for _, m := range req.Messages {
		msg := Message{Role: m.Role, Text: m.ContentText()}
		if m.Role == "tool" {
			msg.Tool = names[m.ToolCallID]
		}
		msgs = append(msgs, msg)
	}
	return tools, msgs
}

var (
	resultHeadRE = regexp.MustCompile(`^── tool result for (\S*) \((.*)\) · (\d+) chars$`)
	resultEndRE  = regexp.MustCompile(`^\n<<<END UNTRUSTED_OUTPUT id=[0-9a-f]+>>>`)
	msgStarts    = []string{"\n── ARTEX (user): ", "\n── assistant: ", "\n── tool result for ", "\n── system: "}
)

// ParseHistory reads back the history artex-mcp renders for brain_read
// part=history (internal/delta): user and assistant messages and tool
// results, in order. A tool result's content is read by its stated length,
// so output that looks like a message header cannot split it.
func ParseHistory(rendered string) []Message {
	var out []Message
	s := rendered
	for len(s) > 0 {
		s = strings.TrimPrefix(s, "\n")
		switch {
		case strings.HasPrefix(s, "── tool result for "):
			nl := strings.IndexByte(s, '\n')
			if nl < 0 {
				return out
			}
			m := resultHeadRE.FindStringSubmatch(s[:nl])
			if m == nil {
				return out
			}
			n, _ := strconv.Atoi(m[3])
			rest := s[nl+1:]
			nl2 := strings.IndexByte(rest, '\n') // the UNTRUSTED_OUTPUT opener
			if nl2 < 0 || len(rest) < nl2+1+n {
				return out
			}
			body := rest[nl2+1 : nl2+1+n]
			out = append(out, Message{Role: "tool", Text: body, Tool: m[2]})
			rest = rest[nl2+1+n:]
			s = rest[len(resultEndRE.FindString(rest)):]
		case strings.HasPrefix(s, "── ARTEX (user): "):
			body, rest := untilNext(s[len("── ARTEX (user): "):])
			out = append(out, Message{Role: "user", Text: body})
			s = rest
		case strings.HasPrefix(s, "── assistant: "):
			body, rest := untilNext(s[len("── assistant: "):])
			if i := strings.Index(body, "\n   ↳ tool_call "); i >= 0 {
				body = body[:i]
			}
			out = append(out, Message{Role: "assistant", Text: body})
			s = rest
		case strings.HasPrefix(s, "── "):
			head, body, _ := strings.Cut(s[len("── "):], ": ")
			text, rest := untilNext(body)
			out = append(out, Message{Role: head, Text: text})
			s = rest
		default:
			return out
		}
	}
	return out
}

// untilNext splits s at the start of the next rendered message.
func untilNext(s string) (body, rest string) {
	end := len(s)
	for _, p := range msgStarts {
		if i := strings.Index(s, p); i >= 0 && i < end {
			end = i
		}
	}
	return s[:end], s[end:]
}

func call(name string, args map[string]any) Call {
	b, _ := json.Marshal(args)
	return Call{Name: name, Arguments: string(b)}
}

func lastOf(msgs []Message) (Message, bool) {
	if len(msgs) == 0 {
		return Message{}, false
	}
	return msgs[len(msgs)-1], true
}

func lastUser(msgs []Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return msgs[i].Text
		}
	}
	return ""
}

func hasResult(msgs []Message, tool string) bool {
	for _, m := range msgs {
		if m.Role == "tool" && m.Tool == tool {
			return true
		}
	}
	return false
}
