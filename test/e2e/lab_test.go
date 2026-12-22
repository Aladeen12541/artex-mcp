//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The lab as the host sees it (lab/README.md).
const (
	labContainer = "artex-lab"
	artexURL     = "http://127.0.0.1:8797"
	mcpEndpoint  = "http://127.0.0.1:8795/mcp"
	statusURL    = "http://127.0.0.1:8795/status.json"
	adminUser    = "ARTEX"

	// Inside the lab (deploy/docker-compose.dev.yml).
	mcpContainer      = "lab-artex-mcp-1"
	upstreamContainer = "lab-labupstream-1"
	targetIP          = "10.231.0.10"
	targetURL         = "http://" + targetIP + ":8080/"
	// targetMarker is on the lab target's home page (lab/target.Marker).
	targetMarker = "artex-lab-target-marker-7c1e5a93d2b64f08"
	labStateDir  = "/lab/mcp/state"
	labDirMCP    = "/lab/artex"

	// Agent labels with tokens in lab/.env (lab/artex-lab.sh mcp-token).
	labelA = "claude-code" // may create tasks
	labelB = "codex"
)

// labEnv reads lab/.env (KEY=value lines, never sourced or printed).
func labEnv(t *testing.T) map[string]string {
	t.Helper()
	path := os.Getenv("ARTEX_LAB_ENV")
	if path == "" {
		path = filepath.Join("..", "..", "lab", ".env")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("lab env: %v (run lab/artex-lab.sh init and mcp-token first)", err)
	}
	defer f.Close()
	env := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			env[k] = v
		}
	}
	return env
}

func need(t *testing.T, env map[string]string, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if env[k] == "" {
			t.Fatalf("lab/.env has no %s (see lab/README.md)", k)
		}
	}
}

func tokenKey(label string) string {
	return "MCP_TOKEN_" + strings.NewReplacer("-", "_", ".", "_").Replace(strings.ToUpper(label))
}

// labExec runs a command in the lab container (never on the host daemon).
func labExec(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"exec", labContainer}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("lab: %s: %w: %s", strings.Join(args, " "), err, firstLine(stderr.String()))
	}
	return out, nil
}

// compose runs docker compose in the lab's ARTEX checkout (the lab's own
// daemon; COMPOSE_FILE comes from the stack's .env there).
func compose(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"exec", "-w", labDirMCP, labContainer, "docker", "compose"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("lab compose %s: %w: %s", strings.Join(args, " "), err, lastLines(stderr.String(), 3))
	}
	return out, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func lastLines(s string, n int) string {
	ls := strings.Split(strings.TrimSpace(s), "\n")
	if len(ls) > n {
		ls = ls[len(ls)-n:]
	}
	return strings.Join(ls, " | ")
}

// --- ARTEX's API, as the lab admin (the human in the tests) -----------------

type artexClient struct {
	user, pass string
	hc         *http.Client

	mu  sync.Mutex
	jwt string
}

func newArtex(env map[string]string) *artexClient {
	return &artexClient{user: adminUser, pass: env["ARTEX_ADMIN_PASSWORD"], hc: &http.Client{Timeout: 90 * time.Second}}
}

// apiError is a non-2xx answer: the status and a short, single-line reason.
type apiError struct {
	Method, Path string
	Status       int
	Reason       string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("ARTEX %s %s: HTTP %d %s", e.Method, e.Path, e.Status, e.Reason)
}

func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

func (a *artexClient) login(ctx context.Context) error {
	body, _ := json.Marshal(map[string]string{"username": a.user, "password": a.pass})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, artexURL+"/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &apiError{Method: "POST", Path: "/api/auth/login", Status: resp.StatusCode}
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Token == "" {
		return errors.New("ARTEX login: no token")
	}
	a.mu.Lock()
	a.jwt = out.Token
	a.mu.Unlock()
	return nil
}

// do calls the API with the admin's JWT (logging in again once on 401) and
// decodes a JSON answer into out when out is not nil.
func (a *artexClient) do(ctx context.Context, method, path string, in, out any) error {
	for attempt := 0; ; attempt++ {
		a.mu.Lock()
		jwt := a.jwt
		a.mu.Unlock()
		if jwt == "" {
			if err := a.login(ctx); err != nil {
				return err
			}
			continue
		}
		var body io.Reader
		if in != nil {
			b, err := json.Marshal(in)
			if err != nil {
				return err
			}
			body = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, artexURL+path, body)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+jwt)
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := a.hc.Do(req)
		if err != nil {
			return err
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			a.mu.Lock()
			a.jwt = ""
			a.mu.Unlock()
			continue
		}
		if resp.StatusCode/100 != 2 {
			return &apiError{Method: method, Path: path, Status: resp.StatusCode, Reason: reasonOf(raw)}
		}
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("ARTEX %s %s: decode: %w", method, path, err)
			}
		}
		return nil
	}
}

// reasonOf keeps ARTEX's error message short (it never carries secrets for
// the calls the tests make, but stays one line).
func reasonOf(raw []byte) string {
	var e struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil {
		switch v := e.Error.(type) {
		case string:
			return clip(v, 200)
		case map[string]any:
			if m, ok := v["message"].(string); ok {
				return clip(m, 200)
			}
		}
		if e.Message != "" {
			return clip(e.Message, 200)
		}
	}
	return clip(strings.TrimSpace(string(raw)), 200)
}

func clip(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// id decodes ARTEX ids, which its DTOs write as strings or numbers.
type id int64

func (i *id) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*i = 0
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	*i = id(v)
	return nil
}

type task struct {
	ID                 id      `json:"id"`
	ExplorationID      int64   `json:"exploration_id"`
	Name               string  `json:"name"`
	Status             string  `json:"status"`
	Paused             bool    `json:"paused"`
	GoalsTotal         int     `json:"goals_total"`
	GoalsMet           int     `json:"goals_met"`
	InFlight           int     `json:"in_flight"`
	LLMProfileIDs      []int64 `json:"llm_profile_ids"`
	ActiveLLMProfileID *int64  `json:"active_llm_profile_id"`
	LLMFailoverState   string  `json:"llm_failover_state"`  // default | ready | chain_exhausted
	LLMFailoverReason  string  `json:"llm_failover_reason"` // the last error of an exhausted profile
	Turbo              bool    `json:"turbo"`
	TargetGate         bool    `json:"target_gate"`
	Planning           *struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	} `json:"planning"`
}

func (t task) terminal() bool {
	return t.Status == "done" || t.Status == "failed" || t.Status == "timeout"
}

type credential struct {
	Domain   string `json:"domain"`
	Username string `json:"username"`
	Password string `json:"password"`
	Note     string `json:"note,omitempty"`
}

type taskSpec struct {
	Name           string       `json:"name"`
	Description    string       `json:"description"`
	Goal           string       `json:"goal"`
	LLMProfileIDs  []int64      `json:"llm_profile_ids,omitempty"`
	Turbo          bool         `json:"turbo"`
	TargetGate     bool         `json:"target_gate"`
	TimeoutSeconds int          `json:"timeout_seconds"`
	Credentials    []credential `json:"credentials,omitempty"`
}

// createTask creates a task as the UI does: turbo and target gate off, the
// lab target in its goal.
func (a *artexClient) createTask(ctx context.Context, s taskSpec) (task, error) {
	var out task
	err := a.do(ctx, http.MethodPost, "/api/tasks", s, &out)
	return out, err
}

func (a *artexClient) task(ctx context.Context, tid int64) (task, error) {
	var out task
	err := a.do(ctx, http.MethodGet, fmt.Sprintf("/api/tasks/%d", tid), nil, &out)
	return out, err
}

// tasks lists ARTEX's tasks.
func (a *artexClient) tasks(ctx context.Context) ([]task, error) {
	var out struct {
		Tasks []task `json:"tasks"`
	}
	err := a.do(ctx, http.MethodGet, "/api/tasks", nil, &out)
	return out.Tasks, err
}

// addTargetScope puts the lab target's address in the task's operator scope,
// the only way ARTEX lets a worker's egress proxy reach it (POST
// /api/tasks/{id}/scope, kind ip: approved, stored as /32).
func (a *artexClient) addTargetScope(ctx context.Context, tid int64) error {
	return a.do(ctx, http.MethodPost, fmt.Sprintf("/api/tasks/%d/scope", tid),
		map[string]string{"kind": "ip", "value": targetIP, "reason": "artex-lab target (e2e)"}, nil)
}

func (a *artexClient) control(ctx context.Context, tid int64, action string) error {
	return a.do(ctx, http.MethodPost, fmt.Sprintf("/api/tasks/%d/control", tid), map[string]string{"action": action}, nil)
}

type goal struct {
	ID    id     `json:"id"`
	Text  string `json:"text"`
	State string `json:"state"`
}

func (a *artexClient) goals(ctx context.Context, tid int64) ([]goal, error) {
	var out struct {
		Goals []goal `json:"goals"`
	}
	err := a.do(ctx, http.MethodGet, fmt.Sprintf("/api/tasks/%d/goals", tid), nil, &out)
	return out.Goals, err
}

type node struct {
	ID      id     `json:"id"`
	Type    string `json:"type"`
	Payload string `json:"payload"` // a JSON object, as a string
	State   string `json:"state"`
	Origin  string `json:"origin"`
}

type edge struct {
	Src id     `json:"src"`
	Dst id     `json:"dst"`
	Rel string `json:"rel"`
}

func (a *artexClient) nodes(ctx context.Context, tid int64, kinds string) ([]node, []edge, error) {
	var out struct {
		Items []node `json:"items"`
		Edges []edge `json:"edges"`
	}
	err := a.do(ctx, http.MethodGet, fmt.Sprintf("/api/exploration/nodes?task=%d&kind=%s&size=200", tid, kinds), nil, &out)
	return out.Items, out.Edges, err
}

type activity struct {
	Seq       id              `json:"seq"`
	IntentID  id              `json:"intent_id"`
	Worker    string          `json:"worker"`
	Kind      string          `json:"kind"`
	Tool      string          `json:"tool"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Summary   string          `json:"summary"`
	Metadata  json.RawMessage `json:"metadata"`
}

func (a *artexClient) activity(ctx context.Context, tid int64) ([]activity, error) {
	var out struct {
		Items []activity `json:"items"`
	}
	err := a.do(ctx, http.MethodGet, fmt.Sprintf("/api/exploration/activity?task=%d&limit=500", tid), nil, &out)
	return out.Items, err
}

type profile struct {
	ID          id     `json:"id"`
	Name        string `json:"name"`
	Model       string `json:"model"`
	BaseURL     string `json:"base_url"`
	IsDefault   bool   `json:"is_default"`
	PoolExclude bool   `json:"pool_exclude"`
}

func (a *artexClient) profiles(ctx context.Context) ([]profile, error) {
	var out struct {
		Profiles []profile `json:"profiles"`
	}
	err := a.do(ctx, http.MethodGet, "/api/llm/profiles", nil, &out)
	return out.Profiles, err
}

// profileByModel finds the profile setup made for model (agent:<label> or
// upstream).
func profileByModel(t *testing.T, ps []profile, model string) int64 {
	t.Helper()
	for _, p := range ps {
		if p.Model == model && strings.HasSuffix(p.BaseURL, ":8790/v1") {
			return int64(p.ID)
		}
	}
	t.Fatalf("no ARTEX profile with model %s at artex-mcp (run lab/artex-lab.sh mcp-setup apply)", model)
	return 0
}

// waitFor polls cond every interval until it returns true or an error, or
// the context ends.
func waitFor(ctx context.Context, interval time.Duration, cond func() (bool, error)) error {
	for {
		ok, err := cond()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// deleteTask removes a task (the UI's delete).
func (a *artexClient) deleteTask(ctx context.Context, tid int64) error {
	return a.do(ctx, http.MethodDelete, fmt.Sprintf("/api/tasks/%d", tid), nil, nil)
}

// setTaskLLM switches a task's profile chain (PUT /api/tasks/{id}/llm); it
// applies from the task's next model call.
func (a *artexClient) setTaskLLM(ctx context.Context, tid int64, ids []int64) error {
	return a.do(ctx, http.MethodPut, fmt.Sprintf("/api/tasks/%d/llm", tid), map[string]any{"llm_profile_ids": ids}, nil)
}

type interceptRule struct {
	ID          id     `json:"id"`
	Name        string `json:"name"`
	Enabled     bool   `json:"enabled"`
	Priority    int    `json:"priority"`
	MatchTarget string `json:"match_target"`
	MatchType   string `json:"match_type"`
	Pattern     string `json:"pattern"`
	Action      string `json:"action"`
	Message     string `json:"message,omitempty"`
}

// addRule creates a global intercept rule.
func (a *artexClient) addRule(ctx context.Context, r interceptRule) (int64, error) {
	var out struct {
		ID   id `json:"id"`
		Rule *struct {
			ID id `json:"id"`
		} `json:"rule"`
	}
	if err := a.do(ctx, http.MethodPost, "/api/intercept/rules", r, &out); err != nil {
		return 0, err
	}
	if out.ID == 0 && out.Rule != nil {
		out.ID = out.Rule.ID
	}
	return int64(out.ID), nil
}

func (a *artexClient) deleteRule(ctx context.Context, rid int64) error {
	return a.do(ctx, http.MethodDelete, fmt.Sprintf("/api/intercept/rules/%d", rid), nil, nil)
}

type interceptItem struct {
	ID       id     `json:"id"`
	RuleID   id     `json:"rule_id"`
	TaskID   id     `json:"task_id"`
	ToolName string `json:"tool_name"`
	Status   string `json:"status"`
}

func (a *artexClient) pendingItems(ctx context.Context, tid int64) ([]interceptItem, error) {
	var out struct {
		Items []interceptItem `json:"items"`
	}
	err := a.do(ctx, http.MethodGet, fmt.Sprintf("/api/intercept/task/%d?status=pending", tid), nil, &out)
	return out.Items, err
}

// decide answers an approval as the human in the UI does.
func (a *artexClient) decide(ctx context.Context, item int64, decision string) error {
	return a.do(ctx, http.MethodPost, fmt.Sprintf("/api/intercept/pending/%d/decide", item), map[string]string{"decision": decision}, nil)
}

// createProfile adds an ARTEX LLM profile and returns its id.
func (a *artexClient) createProfile(ctx context.Context, body map[string]any) (int64, error) {
	var out struct {
		ID      id `json:"id"`
		Profile *struct {
			ID id `json:"id"`
		} `json:"profile"`
	}
	if err := a.do(ctx, http.MethodPost, "/api/llm/profiles", body, &out); err != nil {
		return 0, err
	}
	if out.ID == 0 && out.Profile != nil {
		out.ID = out.Profile.ID
	}
	return int64(out.ID), nil
}

func (a *artexClient) deleteProfile(ctx context.Context, pid int64) error {
	return a.do(ctx, http.MethodDelete, fmt.Sprintf("/api/llm/profiles/%d", pid), nil, nil)
}
