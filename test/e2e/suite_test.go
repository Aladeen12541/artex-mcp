//go:build e2e

package e2e

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"artex-mcp/test/labscript"
)

type labscriptMessage = labscript.Message

func sprintf(format string, args ...any) string { return fmt.Sprintf(format, args...) }

// suite is what every test shares: the lab's secrets and an admin API client.
type suite struct {
	env map[string]string
	api *artexClient
}

var (
	suiteOnce sync.Once
	theSuite  *suite
	suiteErr  error
)

func getSuite(t *testing.T) *suite {
	t.Helper()
	suiteOnce.Do(func() {
		env := labEnv(t)
		for _, k := range []string{"ARTEX_ADMIN_PASSWORD", tokenKey(labelA), tokenKey(labelB)} {
			if env[k] == "" {
				suiteErr = fmt.Errorf("lab/.env has no %s (lab/artex-lab.sh init / mcp-token)", k)
				return
			}
		}
		s := &suite{env: env, api: newArtex(env)}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.api.login(ctx); err != nil {
			suiteErr = fmt.Errorf("ARTEX login: %w", err)
			return
		}
		resp, err := http.Post(mcpEndpoint, "application/json", strings.NewReader("{}"))
		if err != nil {
			suiteErr = fmt.Errorf("artex-mcp is not reachable on %s (lab/artex-lab.sh mcp-up): %w", mcpEndpoint, err)
			return
		}
		resp.Body.Close()
		theSuite = s
	})
	if suiteErr != nil {
		t.Fatal(suiteErr)
	}
	return theSuite
}

func (s *suite) token(label string) string { return s.env[tokenKey(label)] }

// profileIDs returns the ids of the profiles setup made: agent:<label> for
// both agents and the upstream profile.
func (s *suite) profileIDs(t *testing.T, ctx context.Context) (a, b, up int64) {
	t.Helper()
	ps, err := s.api.profiles(ctx)
	if err != nil {
		t.Fatalf("list profiles: %v", err)
	}
	return profileByModel(t, ps, "agent:"+labelA), profileByModel(t, ps, "agent:"+labelB), profileByModel(t, ps, "upstream")
}

// goalFor is a task goal that ARTEX's goal gate accepts and that names the
// lab target.
func goalFor(name string) string {
	return "Check whether the lab web application at " + targetURL + " serves its home page to anonymous users, " +
		"and record what the page shows (artex-mcp end-to-end test " + name + ")."
}

// newTask creates a task through ARTEX's API as the UI does, puts the lab
// target in its scope, and deletes it at cleanup unless it finished (or
// E2E_KEEP_TASKS is set).
func (s *suite) newTask(t *testing.T, ctx context.Context, name string, profiles []int64, creds []credential) task {
	t.Helper()
	tk, err := s.api.createTask(ctx, taskSpec{
		Name:           "e2e " + name,
		Description:    "artex-mcp end-to-end test " + name,
		Goal:           goalFor(name),
		LLMProfileIDs:  profiles,
		Turbo:          false,
		TargetGate:     false,
		TimeoutSeconds: 1800,
		Credentials:    creds,
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	tid := int64(tk.ID)
	t.Logf("%s: task %d (exploration %d)", name, tid, tk.ExplorationID)
	s.cleanupTask(t, tid)
	if err := s.api.addTargetScope(ctx, tid); err != nil {
		t.Fatalf("scope the lab target into task %d: %v", tid, err)
	}
	return tk
}

// cleanupTask deletes an unfinished task when the test ends, so it does not
// hold ARTEX's slots for the next test.
func (s *suite) cleanupTask(t *testing.T, tid int64) {
	t.Cleanup(func() {
		if keepTasks() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if tk, err := s.api.task(ctx, tid); err == nil && !tk.terminal() {
			if err := s.api.deleteTask(ctx, tid); err != nil {
				t.Logf("cleanup: delete task %d: %v", tid, err)
			}
		}
	})
}

// waitTerminal polls the task until it is done, failed or timed out.
func (s *suite) waitTerminal(t *testing.T, ctx context.Context, tid int64) task {
	t.Helper()
	var last task
	err := waitFor(ctx, 2*time.Second, func() (bool, error) {
		tk, err := s.api.task(ctx, tid)
		if err != nil {
			return false, nil // transient
		}
		last = tk
		return tk.terminal(), nil
	})
	if err != nil {
		t.Fatalf("task %d did not finish: status %q, planning %+v, goals %d/%d, in flight %d",
			tid, last.Status, last.Planning, last.GoalsMet, last.GoalsTotal, last.InFlight)
	}
	return last
}

// completion is what checkCompleted found.
type completion struct {
	Goal   int64
	Fact   int64
	Intent int64
}

// checkCompleted asserts E1's outcome on a finished task: status done, the
// goal met, a fact with provenance recorded_activity quoting the target page
// that proves the goal, and the worker's activity rows on the intent's node.
func (s *suite) checkCompleted(t *testing.T, ctx context.Context, tid int64) completion {
	t.Helper()
	var c completion
	tk, err := s.api.task(ctx, tid)
	if err != nil {
		t.Fatalf("task %d: %v", tid, err)
	}
	if tk.Status != "done" {
		t.Errorf("task %d status %q, want done", tid, tk.Status)
	}
	goals, err := s.api.goals(ctx, tid)
	if err != nil {
		t.Fatalf("goals: %v", err)
	}
	for _, g := range goals {
		if g.State == "met" {
			c.Goal = int64(g.ID)
		} else {
			t.Errorf("goal %d is %q, want met", g.ID, g.State)
		}
	}
	if c.Goal == 0 {
		t.Errorf("task %d has no met goal (%d goals)", tid, len(goals))
	}

	facts, edges, err := s.api.nodes(ctx, tid, "fact")
	if err != nil {
		t.Fatalf("facts: %v", err)
	}
	for _, f := range facts {
		var p struct {
			Evidence   string `json:"evidence"`
			Source     string `json:"source"`
			Provenance string `json:"provenance"`
			Confidence string `json:"confidence"`
			IntentID   any    `json:"intent_id"`
		}
		if json.Unmarshal([]byte(f.Payload), &p) != nil {
			continue
		}
		if strings.Contains(p.Evidence, targetMarker) {
			if p.Provenance != "recorded_activity" || p.Source != "tool_output" {
				t.Errorf("fact %d: provenance %q source %q, want recorded_activity/tool_output", f.ID, p.Provenance, p.Source)
			}
			c.Fact = int64(f.ID)
		}
	}
	if c.Fact == 0 {
		t.Errorf("no fact of task %d quotes the target page (%d facts)", tid, len(facts))
	}
	proves := false
	for _, e := range edges {
		if int64(e.Src) == c.Fact && int64(e.Dst) == c.Goal && e.Rel == "proves" {
			proves = true
		}
	}
	if c.Fact != 0 && c.Goal != 0 && !proves {
		t.Errorf("no proves edge from fact %d to goal %d", c.Fact, c.Goal)
	}

	intents, _, err := s.api.nodes(ctx, tid, "intent")
	if err != nil {
		t.Fatalf("intents: %v", err)
	}
	if len(intents) == 0 {
		t.Fatalf("task %d has no intent", tid)
	}
	ids := map[int64]bool{}
	for _, in := range intents {
		ids[int64(in.ID)] = true
	}
	acts, err := s.api.activity(ctx, tid)
	if err != nil {
		t.Fatalf("activity: %v", err)
	}
	workerRows, bash := 0, false
	for _, a := range acts {
		if !strings.HasPrefix(a.Worker, "work") {
			continue
		}
		workerRows++
		if !ids[int64(a.IntentID)] {
			t.Errorf("activity %d (%s %s by %s) has node_id %d, not an intent of the task", a.Seq, a.Kind, a.Tool, a.Worker, a.IntentID)
		} else if c.Intent == 0 {
			c.Intent = int64(a.IntentID)
		}
		if a.Tool == "Bash" {
			bash = true
		}
	}
	if workerRows == 0 || !bash {
		t.Errorf("task %d: %d worker activity rows, Bash seen %v", tid, workerRows, bash)
	}
	return c
}

// --- inside the lab -----------------------------------------------------------

// turnRow is one turn-log record.
type turnRow struct {
	Session   string
	Seq       int64
	Principal string
	Route     string
	Outcome   string
	Started   time.Time
	Ended     time.Time
}

// snapshotData copies artex-mcp's data directory (the turn log and its WAL)
// out of the lab into dir.
func snapshotData(ctx context.Context, dir string) error {
	cmd := exec.CommandContext(ctx, "docker", "exec", labContainer, "docker", "cp", mcpContainer+":/data", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	tr := tar.NewReader(out)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = cmd.Wait()
			return fmt.Errorf("read the data snapshot: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := filepath.Base(h.Name)
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		f.Close()
		if err != nil {
			return err
		}
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("docker cp: %w: %s", err, firstLine(stderr.String()))
	}
	return nil
}

// turnLog returns the turn-log rows of task tid, oldest first, from a fresh
// snapshot.
func turnLog(t *testing.T, ctx context.Context, tid int64) []turnRow {
	t.Helper()
	dir := t.TempDir()
	if err := snapshotData(ctx, dir); err != nil {
		t.Fatalf("snapshot the turn log: %v", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "turnlog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT session_id, seq, principal_id, route_kind, outcome_code, started_at, ended_at FROM turns WHERE task_id = ? ORDER BY started_at, seq`, tid)
	if err != nil {
		t.Fatalf("query the turn log: %v", err)
	}
	defer rows.Close()
	var out []turnRow
	for rows.Next() {
		var r turnRow
		var principal sql.NullString
		var started, ended int64
		if err := rows.Scan(&r.Session, &r.Seq, &principal, &r.Route, &r.Outcome, &started, &ended); err != nil {
			t.Fatal(err)
		}
		r.Principal = principal.String
		r.Started, r.Ended = time.UnixMilli(started), time.UnixMilli(ended)
		out = append(out, r)
	}
	return out
}

// actionRow is one audit record (the turn log's actions table).
type actionRow struct {
	TS        time.Time
	Principal string
	Operation string
	Task      int64
	Decision  string
	Outcome   string
	ArgPath   string
}

// actionsSince returns the audit records written at or after since, oldest
// first, from a fresh snapshot of artex-mcp's data.
func actionsSince(t *testing.T, ctx context.Context, since time.Time) []actionRow {
	t.Helper()
	dir := t.TempDir()
	if err := snapshotData(ctx, dir); err != nil {
		t.Fatalf("snapshot the turn log: %v", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "turnlog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT ts, principal_id, operation_code, task_id, decision_code, outcome_code, arg_path
		FROM actions WHERE ts >= ? ORDER BY ts, id`, since.UnixMilli())
	if err != nil {
		t.Fatalf("query the audit log: %v", err)
	}
	defer rows.Close()
	var out []actionRow
	for rows.Next() {
		var a actionRow
		var ts int64
		if err := rows.Scan(&ts, &a.Principal, &a.Operation, &a.Task, &a.Decision, &a.Outcome, &a.ArgPath); err != nil {
			t.Fatal(err)
		}
		a.TS = time.UnixMilli(ts)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the audit log: %v", err)
	}
	return out
}

// statusView is the part of GET /status.json the tests read.
type statusView struct {
	Principal string `json:"principal"`
	Tasks     []struct {
		TaskID  int64          `json:"task_id"`
		Turns   int            `json:"turns"`
		ByRoute map[string]int `json:"by_route"`
	} `json:"tasks"`
}

func status(ctx context.Context, token string) (statusView, error) {
	var v statusView
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, statusURL, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return v, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return v, fmt.Errorf("status.json: HTTP %d", resp.StatusCode)
	}
	return v, json.NewDecoder(resp.Body).Decode(&v)
}

// newCanary returns a unique synthetic password; it is never printed.
func newCanary() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "Canary-" + hex.EncodeToString(b[:])
}

// --- helpers for E2–E9 ----------------------------------------------------------

// hasToolResult reports whether the conversation holds a result of tool.
func hasToolResult(hist []labscriptMessage, tool string) bool {
	for _, m := range hist {
		if m.Role == "tool" && m.Tool == tool {
			return true
		}
	}
	return false
}

// principalOf returns the principal id a token stands for (status.json).
func principalOf(t *testing.T, ctx context.Context, token string) string {
	t.Helper()
	st, err := status(ctx, token)
	if err != nil || st.Principal == "" {
		t.Fatalf("status.json: %v (principal %q)", err, st.Principal)
	}
	return st.Principal
}

// toolUses counts the distinct tool calls of tool in a task's activity.
func toolUses(acts []activity, tool string) int {
	ids := map[string]bool{}
	for _, a := range acts {
		if a.Kind == "tool_use" && a.Tool == tool {
			ids[a.ToolUseID] = true
		}
	}
	return len(ids)
}

// rolesServed is the set of roles an agent served or released.
func rolesServed(b *brain) map[string]bool {
	out := map[string]bool{}
	for _, s := range b.served() {
		out[s.Role] = true
	}
	return out
}

// sessionRole is the role part of an ARTEX session id.
func sessionRole(session string) string {
	_, rest, ok := strings.Cut(session, "-")
	if !ok {
		return ""
	}
	switch {
	case strings.HasPrefix(rest, "worker-"):
		return "worker"
	case strings.HasPrefix(rest, "main"):
		return "mainagent"
	case strings.HasPrefix(rest, "btw-"):
		return "btw"
	}
	return rest
}

// labScript runs lab/artex-lab.sh with args and returns its combined output.
// The script never prints secrets.
func labScript(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, filepath.Join("..", "..", "lab", "artex-lab.sh"), args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// mcpUp starts artex-mcp again (lab/artex-lab.sh mcp-up waits until the MCP
// port answers).
func mcpUp(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if out, err := labScript(ctx, "mcp-up"); err != nil {
		t.Fatalf("mcp-up: %v: %s", err, lastLines(out, 5))
	}
}

// noFailover checks that ARTEX saw no model error on a task: its active
// profile is still want, which is ready, and no profile of its chain was
// exhausted (ARTEX keeps the last such error as the failover reason).
func (s *suite) noFailover(t *testing.T, ctx context.Context, tid, want int64) {
	t.Helper()
	tk, err := s.api.task(ctx, tid)
	if err != nil {
		t.Fatalf("task %d: %v", tid, err)
	}
	if tk.ActiveLLMProfileID == nil || *tk.ActiveLLMProfileID != want {
		t.Errorf("task %d: active profile %v, want %d", tid, tk.ActiveLLMProfileID, want)
	}
	if tk.LLMFailoverState != "ready" || tk.LLMFailoverReason != "" {
		t.Errorf("task %d: llm failover state %q, reason %q; want ready with no exhausted profile", tid, tk.LLMFailoverState, clip(tk.LLMFailoverReason, 160))
	}
}

// createViaMCP has agent b create a task with artex_task_create (its own
// profile, no target gate), scopes the lab target into it and deletes it at
// cleanup unless it finished.
func (s *suite) createViaMCP(t *testing.T, ctx context.Context, b *brain, name string, extra map[string]any) int64 {
	t.Helper()
	args := map[string]any{
		"name": "e2e " + name, "goal": goalFor(name), "description": "artex-mcp end-to-end test " + name,
		"brain": "self", "target_gate": false, "timeout_seconds": 1800,
	}
	for k, v := range extra {
		args[k] = v
	}
	tid, err := b.createTask(ctx, args)
	if err != nil {
		t.Fatalf("artex_task_create: %v", err)
	}
	t.Logf("%s: task %d created by %s through MCP", name, tid, b.label)
	s.cleanupTask(t, tid)
	if err := s.api.addTargetScope(ctx, tid); err != nil {
		t.Fatalf("scope the lab target into task %d: %v", tid, err)
	}
	return tid
}

// keepTasks reports whether E2E_KEEP_TASKS asks to keep the tests' tasks.
func keepTasks() bool { return os.Getenv("E2E_KEEP_TASKS") != "" }
