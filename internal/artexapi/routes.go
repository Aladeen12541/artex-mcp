package artexapi

import (
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// route is one allowlisted ARTEX call: a method, a path pattern whose "{id}"
// segments match positive decimal integers only, the query parameters it may
// carry and whether it takes a JSON body. Anything else fails in-process
// with ErrNotAllowed before a request is made.
type route struct {
	method  string
	pattern string
	query   map[string]param
	body    bool
	segs    []string
}

type param struct {
	required bool
	valid    func(string) bool
}

func req(v func(string) bool) param { return param{required: true, valid: v} }
func opt(v func(string) bool) param { return param{valid: v} }

var posIntRE = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

// posInt accepts a positive int64 written without sign or leading zeros.
func posInt(s string) bool {
	if !posIntRE.MatchString(s) {
		return false
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

func nonNegInt(s string) bool { return s == "0" || posInt(s) }

// text accepts up to max bytes of valid UTF-8 without control characters.
func text(max int) func(string) bool {
	return func(s string) bool {
		return len(s) <= max && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
	}
}

func oneOf(vals ...string) func(string) bool {
	return func(s string) bool { return slices.Contains(vals, s) }
}

// csvOf accepts a comma-separated list of the given values.
func csvOf(vals ...string) func(string) bool {
	return func(s string) bool {
		if s == "" {
			return false
		}
		for _, v := range strings.Split(s, ",") {
			if !slices.Contains(vals, v) {
				return false
			}
		}
		return true
	}
}

func rfc3339(s string) bool {
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}

// activitySession accepts main, main:<N>, plan and intent:<id>.
func activitySession(s string) bool {
	switch {
	case s == "main" || s == "plan":
		return true
	case strings.HasPrefix(s, "main:"):
		return nonNegInt(s[len("main:"):])
	case strings.HasPrefix(s, "intent:"):
		return posInt(s[len("intent:"):])
	}
	return false
}

var (
	blobHashRE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	exchangeRE   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	httpMethodRE = regexp.MustCompile(`^[A-Z]{1,16}$`)
	httpStatusRE = regexp.MustCompile(`^[1-5]([0-9]{2}|xx)$`)
	pathCharsRE  = regexp.MustCompile(`^(/[A-Za-z0-9_-]+)+$`)
)

// Node kinds and states (ARTEX schema ck_node_kind, ck_node_state).
var (
	nodeKinds  = []string{"begin", "goal", "intent", "fact", "finding", "hint", "digest"}
	nodeStates = []string{"open", "running", "paused", "done", "blocked", "exhausted", "stopped", "deleted",
		"met", "abandoned", "confirmed", "dismissed", "origin", "active", "consumed", "superseded"}
)

var (
	taskQ   = map[string]param{"task": req(posInt)}
	pagingQ = map[string]param{"page": opt(nonNegInt), "size": opt(posInt)}
)

// runtimeRoutes is the compiled allowlist of the server (plan §6.9,
// BUILD-SPEC §2). Every per-task read names its task explicitly: an empty
// or "active" task parameter would mean ARTEX's global active task.
var runtimeRoutes = compile([]route{
	// Tasks.
	{method: "GET", pattern: "/api/tasks", query: map[string]param{"company": opt(posInt)}},
	{method: "POST", pattern: "/api/tasks", body: true},
	{method: "GET", pattern: "/api/tasks/{id}"},
	{method: "GET", pattern: "/api/tasks/{id}/outcome"},
	{method: "GET", pattern: "/api/tasks/{id}/goals"},
	{method: "GET", pattern: "/api/tasks/{id}/coverage"},
	{method: "GET", pattern: "/api/tasks/{id}/llm/resolution"},
	{method: "POST", pattern: "/api/tasks/{id}/control", body: true},
	{method: "POST", pattern: "/api/tasks/{id}/extend", body: true},
	{method: "POST", pattern: "/api/tasks/{id}/goals", body: true},
	{method: "PATCH", pattern: "/api/tasks/{id}/goals/{id}", body: true},
	{method: "DELETE", pattern: "/api/tasks/{id}/goals/{id}"},
	{method: "POST", pattern: "/api/tasks/{id}/intents/{id}/control", body: true},
	{method: "POST", pattern: "/api/tasks/{id}/intents/{id}/messages", body: true},
	{method: "POST", pattern: "/api/tasks/{id}/intents/{id}/rerun"},
	{method: "POST", pattern: "/api/tasks/{id}/intents/rerun-blocked"},
	// Main-agent chat.
	{method: "POST", pattern: "/api/chat", query: taskQ, body: true},
	{method: "POST", pattern: "/api/tasks/{id}/chat/stop"},
	{method: "GET", pattern: "/api/tasks/{id}/chat/status"},
	// Exploration.
	{method: "GET", pattern: "/api/exploration/activity/history", query: map[string]param{
		"task": req(posInt), "session": opt(activitySession), "before": opt(nonNegInt), "limit": opt(posInt)}},
	{method: "GET", pattern: "/api/exploration/activity", query: map[string]param{
		"task": req(posInt), "since": opt(nonNegInt), "limit": opt(posInt), "intent": opt(posInt)}},
	{method: "GET", pattern: "/api/exploration/activity/{id}", query: taskQ},
	{method: "GET", pattern: "/api/exploration/nodes", query: map[string]param{
		"task": req(posInt), "kind": opt(csvOf(nodeKinds...)), "state": opt(csvOf(nodeStates...)),
		"q": opt(text(500)), "order": opt(oneOf("asc", "desc")), "page": opt(posInt), "size": opt(posInt)}},
	{method: "GET", pattern: "/api/exploration/graph", query: taskQ},
	// Findings. A finding read must name its task as context_task, so ARTEX
	// answers 404 for a finding outside it. The other id-addressed routes are
	// not scoped by ARTEX: the typed helpers check ownership first.
	{method: "GET", pattern: "/api/exploration/findings", query: taskQ},
	{method: "GET", pattern: "/api/exploration/findings/{id}", query: map[string]param{"context_task": req(posInt)}},
	{method: "GET", pattern: "/api/exploration/findings/{id}/traffic", query: map[string]param{"context_task": req(posInt)}},
	{method: "GET", pattern: "/api/exploration/findings/{id}/retests"},
	{method: "POST", pattern: "/api/exploration/findings/{id}/deepen", body: true},
	{method: "POST", pattern: "/api/exploration/findings/{id}/retests", body: true},
	{method: "PATCH", pattern: "/api/exploration/findings/{id}", body: true},
	// Report, traffic, approvals, stats.
	{method: "GET", pattern: "/api/report", query: taskQ},
	{method: "GET", pattern: "/api/traffic", query: map[string]param{
		"task_id": req(posInt), "host": opt(text(255)), "method": opt(httpMethodRE.MatchString),
		"path": opt(text(2048)), "status": opt(httpStatusRE.MatchString), "q": opt(text(500)),
		"since": opt(rfc3339), "until": opt(rfc3339), "page": opt(nonNegInt), "size": opt(posInt)}},
	{method: "GET", pattern: "/api/traffic/exchange", query: map[string]param{"id": req(exchangeRE.MatchString)}},
	{method: "GET", pattern: "/api/traffic/blob", query: map[string]param{"hash": req(blobHashRE.MatchString)}},
	{method: "GET", pattern: "/api/intercept/task/{id}", query: map[string]param{
		"page": opt(posInt), "size": opt(posInt), "status": opt(oneOf("pending", "allowed", "denied", "timeout"))}},
	{method: "GET", pattern: "/api/intercept/task/{id}/pending-summary"},
	{method: "GET", pattern: "/api/stats", query: taskQ},
	// LLM profiles, read-only, for ProfileModels. Checked against ARTEX
	// 6519b6ed (server/dto.go LLMProfileDTO, db/config.go ListProfiles): the
	// list never carries a key in clear. The sealed values are omitted
	// (api_key, custom_headers) or masked (proxy); what remains is an
	// api_key_hint (the last four characters, shown to every ARTEX user),
	// base_url, extra_body and tuning fields. ProfileModels decodes only the
	// id and the model, so nothing else is retained.
	{method: "GET", pattern: "/api/llm/profiles"},
})

// authRoutes are used internally for the service login only.
var authRoutes = compile([]route{
	{method: "POST", pattern: "/api/auth/login", body: true},
	{method: "POST", pattern: "/api/auth/logout"},
	{method: "GET", pattern: "/api/me"},
})

// setupRoutes are the setup-only calls (plan §6.13), never available to the server.
var setupRoutes = compile([]route{
	{method: "GET", pattern: "/api/llm/profiles"},
	{method: "POST", pattern: "/api/llm/profiles", body: true},
	{method: "DELETE", pattern: "/api/llm/profiles/{id}"},
})

func compile(rs []route) []route {
	for i := range rs {
		rs[i].segs = strings.Split(rs[i].pattern, "/")
		if rs[i].query == nil {
			rs[i].query = map[string]param{}
		}
	}
	return rs
}

// match finds the route for method and path, or nil.
func match(routes []route, method, path string) *route {
	if !pathCharsRE.MatchString(path) {
		return nil
	}
	segs := strings.Split(path, "/")
	for i := range routes {
		r := &routes[i]
		if r.method != method || len(r.segs) != len(segs) {
			continue
		}
		ok := true
		for j, s := range r.segs {
			if s == "{id}" {
				ok = posInt(segs[j])
			} else {
				ok = s == segs[j]
			}
			if !ok {
				break
			}
		}
		if ok {
			return r
		}
	}
	return nil
}

// checkQuery validates the query against the route: known keys only, one
// value each, required ones present, every value well-formed.
func (r *route) checkQuery(q url.Values) bool {
	for k, vs := range q {
		p, ok := r.query[k]
		if !ok || len(vs) != 1 || !p.valid(vs[0]) {
			return false
		}
	}
	for k, p := range r.query {
		if p.required && len(q[k]) == 0 {
			return false
		}
	}
	return true
}
