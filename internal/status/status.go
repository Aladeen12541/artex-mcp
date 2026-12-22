// Package status renders the operator status page served on the MCP port at
// GET /status (HTML) and GET /status.json, token-protected and filtered to the
// caller's tasks (implementation plan §6.8, Part C decision 1). It renders a
// plain View that internal/mcpserver assembles from the broker and the turn
// log, so this package depends on neither.
package status

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"sort"
	"strings"
	"time"
)

// Health is the upstream/ARTEX/DB reachability summary.
type Health struct {
	ArtexOK      bool   `json:"artex_ok"`
	ArtexNote    string `json:"artex_note,omitempty"`
	DBConfigured bool   `json:"db_configured"`
	// DBOK is the answer of the read-only database's latest live check
	// (DBProbe), made at DBCheckedAt: at most DBCheckTTL old.
	DBOK         bool      `json:"db_ok"`
	DBCheckedAt  time.Time `json:"db_checked_at,omitzero"`
	DBNote       string    `json:"db_note,omitempty"`
	UpstreamNote string    `json:"upstream_note,omitempty"`
}

// PendingTurn is one pending/claimed model-port turn visible to the caller.
type PendingTurn struct {
	Session     string `json:"session"`
	TaskID      int64  `json:"task_id"`
	Role        string `json:"role"`
	State       string `json:"state"`
	WaitingSecs int    `json:"waiting_secs"`
}

// Route is one route override visible to the caller.
type Route struct {
	TaskID   int64  `json:"task_id"`
	Role     string `json:"role"`
	Route    string `json:"route,omitempty"`
	OnAbsent string `json:"on_absent,omitempty"`
}

// TaskLine is one task's audit totals.
type TaskLine struct {
	TaskID           int64          `json:"task_id"`
	Turns            int            `json:"turns"`
	ByRoute          map[string]int `json:"by_route,omitempty"`
	ByOutcome        map[string]int `json:"by_outcome,omitempty"`
	PromptTokens     int64          `json:"prompt_tokens"`
	CompletionTokens int64          `json:"completion_tokens"`
	Actions          int            `json:"actions"`
	DeniedActions    int            `json:"denied_actions"`
	PartialBefore    time.Time      `json:"partial_before,omitempty"`
}

// View is everything the status page shows for one caller.
type View struct {
	Now            time.Time     `json:"now"`
	Version        string        `json:"version"`
	Principal      string        `json:"principal"`
	Health         Health        `json:"health"`
	AttachedLabels []string      `json:"attached_labels"`
	Leases         int           `json:"leases"`
	Pending        []PendingTurn `json:"pending"`
	Routes         []Route       `json:"routes"`
	Retention      string        `json:"retention"`
	Oldest         time.Time     `json:"oldest,omitempty"`
	Newest         time.Time     `json:"newest,omitempty"`
	Turns          int           `json:"turns"`
	Actions        int           `json:"actions"`
	Tasks          []TaskLine    `json:"tasks"`
	CleanupErr     string        `json:"cleanup_err,omitempty"`
}

// WriteJSON writes v as indented JSON.
func WriteJSON(w io.Writer, v View) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// WriteHTML writes v as a self-contained, dependency-free HTML page.
func WriteHTML(w io.Writer, v View) error {
	var b strings.Builder
	b.WriteString("<!doctype html><html lang=en><head><meta charset=utf-8>")
	b.WriteString("<meta name=viewport content=\"width=device-width,initial-scale=1\">")
	b.WriteString("<title>artex-mcp status</title><style>")
	b.WriteString(`body{font:14px/1.5 system-ui,sans-serif;margin:1.5rem;color:#111;background:#fafafa}` +
		`h1{font-size:1.3rem}h2{font-size:1.05rem;margin:1.4rem 0 .4rem;border-bottom:1px solid #ddd}` +
		`table{border-collapse:collapse;width:100%;background:#fff}th,td{border:1px solid #e0e0e0;padding:.3rem .5rem;text-align:left}` +
		`th{background:#f0f0f0}.ok{color:#137333}.bad{color:#c5221f}.muted{color:#666}code{background:#f0f0f0;padding:0 .2rem}`)
	b.WriteString("</style></head><body>")
	fmt.Fprintf(&b, "<h1>artex-mcp <span class=muted>%s</span></h1>", esc(v.Version))
	fmt.Fprintf(&b, "<p class=muted>principal <code>%s</code> · %s</p>", esc(v.Principal), esc(v.Now.UTC().Format(time.RFC3339)))

	b.WriteString("<h2>Health</h2><table>")
	healthRow(&b, "ARTEX API", v.Health.ArtexOK, v.Health.ArtexNote)
	if v.Health.DBConfigured {
		note := v.Health.DBNote
		if !v.Health.DBCheckedAt.IsZero() {
			note += "; checked " + v.Health.DBCheckedAt.UTC().Format(time.RFC3339)
		}
		healthRow(&b, "Read-only database", v.Health.DBOK, note)
	} else {
		fmt.Fprintf(&b, "<tr><th>Read-only database</th><td class=muted>not configured</td></tr>")
	}
	if v.Health.UpstreamNote != "" {
		fmt.Fprintf(&b, "<tr><th>Upstream</th><td>%s</td></tr>", esc(v.Health.UpstreamNote))
	}
	b.WriteString("</table>")

	fmt.Fprintf(&b, "<h2>Broker</h2><p>attached labels: %s · leases: %d</p>", esc(joinOrNone(v.AttachedLabels)), v.Leases)
	if len(v.Pending) > 0 {
		b.WriteString("<table><tr><th>session</th><th>task</th><th>role</th><th>state</th><th>waiting s</th></tr>")
		for _, p := range v.Pending {
			fmt.Fprintf(&b, "<tr><td><code>%s</code></td><td>%d</td><td>%s</td><td>%s</td><td>%d</td></tr>",
				esc(p.Session), p.TaskID, esc(p.Role), esc(p.State), p.WaitingSecs)
		}
		b.WriteString("</table>")
	} else {
		b.WriteString("<p class=muted>no pending turns</p>")
	}
	if len(v.Routes) > 0 {
		b.WriteString("<h2>Routes</h2><table><tr><th>task</th><th>role</th><th>route</th><th>on_absent</th></tr>")
		for _, r := range v.Routes {
			fmt.Fprintf(&b, "<tr><td>%d</td><td>%s</td><td>%s</td><td>%s</td></tr>",
				r.TaskID, esc(r.Role), esc(r.Route), esc(r.OnAbsent))
		}
		b.WriteString("</table>")
	}

	b.WriteString("<h2>Audit log</h2>")
	fmt.Fprintf(&b, "<p>retention %s · turns %d · actions %d", esc(v.Retention), v.Turns, v.Actions)
	if !v.Oldest.IsZero() {
		fmt.Fprintf(&b, " · retained %s … %s", esc(v.Oldest.Format(time.RFC3339)), esc(v.Newest.Format(time.RFC3339)))
	}
	b.WriteString("</p>")
	if v.CleanupErr != "" {
		fmt.Fprintf(&b, "<p class=bad>cleanup failing: %s</p>", esc(v.CleanupErr))
	}
	if len(v.Tasks) > 0 {
		b.WriteString("<table><tr><th>task</th><th>turns</th><th>by route</th><th>by outcome</th><th>prompt tok</th><th>compl tok</th><th>actions</th><th>denied</th><th>partial before</th></tr>")
		for _, t := range v.Tasks {
			partial := ""
			if !t.PartialBefore.IsZero() {
				partial = t.PartialBefore.Format(time.RFC3339)
			}
			fmt.Fprintf(&b, "<tr><td>%d</td><td>%d</td><td>%s</td><td>%s</td><td>%d</td><td>%d</td><td>%d</td><td>%d</td><td class=muted>%s</td></tr>",
				t.TaskID, t.Turns, esc(kvs(t.ByRoute)), esc(kvs(t.ByOutcome)), t.PromptTokens, t.CompletionTokens, t.Actions, t.DeniedActions, esc(partial))
		}
		b.WriteString("</table>")
	} else {
		b.WriteString("<p class=muted>no turns recorded for your tasks</p>")
	}
	b.WriteString("</body></html>")
	_, err := io.WriteString(w, b.String())
	return err
}

func healthRow(b *strings.Builder, name string, ok bool, note string) {
	cls, word := "ok", "ok"
	if !ok {
		cls, word = "bad", "unreachable"
	}
	fmt.Fprintf(b, "<tr><th>%s</th><td class=%s>%s", esc(name), cls, word)
	if note != "" {
		fmt.Fprintf(b, " <span class=muted>(%s)</span>", esc(note))
	}
	b.WriteString("</td></tr>")
}

func kvs(m map[string]int) string {
	if len(m) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", k, m[k]))
	}
	return strings.Join(parts, " ")
}

func joinOrNone(s []string) string {
	if len(s) == 0 {
		return "(none)"
	}
	return strings.Join(s, ", ")
}

func esc(s string) string { return html.EscapeString(s) }
