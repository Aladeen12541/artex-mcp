package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"artex-mcp/internal/core"
)

// planExample is the configuration example of implementation plan §5.
const planExample = `
listen:
  model: ":8790"
  mcp: ":8795"
artex:
  url: http://artex:8787
  username: artex-mcp
  password_env: ARTEX_MCP_PASSWORD
  ro_dsn_env: ARTEX_MCP_RO_DSN
  transcripts_dir: ""
upstream:
  base_url: http://fakeupstream:8080/v1
  api_key_env: LAB_DUMMY_KEY
  model: synthetic
model_port:
  api_key_env: MODEL_PORT_KEY
  keepalive: 15s
  header_deadline: 4m
routing:
  attach_window: 90s
  attach_timeout: 120s
  on_absent: fail
  agent_roles: {goals: agent, planner: agent, worker: agent, mainagent: agent, compactor: upstream, btw: upstream}
brain:
  lease_ttl: 5m
  max_wait: 40s
  view_chars: 20000
  orphan_grace: 20s
operate:
  allow_turbo: false
  allow_finding_status: false
  allow_goal_waive_delete: false
turnlog:
  path: /data/turnlog.db
  retention: 30d
tokens_file: /config/tokens.yaml
`

const minimal = `
upstream:
  base_url: http://fakeupstream:8080/v1
  model: synthetic
`

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestParsePlanExample(t *testing.T) {
	c, err := Parse([]byte(planExample), env(map[string]string{
		"ARTEX_MCP_PASSWORD": "pw-123", "MODEL_PORT_KEY": "mk", "LAB_DUMMY_KEY": "uk", "ARTEX_MCP_RO_DSN": "postgres://x",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.ModelPort.HeaderDeadline.D() != 4*time.Minute || c.Turnlog.Retention.D() != 30*24*time.Hour {
		t.Errorf("durations: %v %v", c.ModelPort.HeaderDeadline, c.Turnlog.Retention)
	}
	if c.Artex.Password.Value() != "pw-123" || c.ModelPort.APIKey.Value() != "mk" || c.Upstream.APIKey.Value() != "uk" || !c.Artex.RODSN.IsSet() {
		t.Error("secrets not resolved")
	}
	if err := c.RequireServeSecrets(); err != nil {
		t.Error(err)
	}
	if c.Review.SQLEnabled || c.Operate.AllowTurbo || c.Operate.AllowFindingStatus || c.Operate.AllowGoalWaiveDelete {
		t.Error("gates must default to off")
	}
	if c.Routing.AgentRole(core.RoleCompactor) != core.RouteUpstream || c.Routing.AgentRole(core.RolePlanner) != core.RouteAgent {
		t.Error("agent roles")
	}
}

func TestDefaultsAndPartialAgentRoles(t *testing.T) {
	c, err := Parse([]byte(minimal+"routing:\n  agent_roles: {btw: agent}\n"), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	d := Default()
	if c.Listen != d.Listen || c.Artex.URL != d.Artex.URL || c.Brain != d.Brain || c.TokensFile != d.TokensFile || c.Routing.OnAbsent != core.AbsentFail {
		t.Errorf("defaults not applied: %+v", c)
	}
	// A partial map overrides only the roles it names.
	if c.Routing.AgentRole(core.RoleBtw) != core.RouteAgent || c.Routing.AgentRole(core.RoleGoals) != core.RouteAgent || c.Routing.AgentRole(core.RoleCompactor) != core.RouteUpstream {
		t.Errorf("agent_roles merge: %v", c.Routing.AgentRoles)
	}
	if c.Routing.AgentRole(core.RoleConv) != core.RouteUpstream {
		t.Error("unknown roles must be upstream")
	}
	if c.Artex.RODSN.IsSet() {
		t.Error("unset DSN must stay unset")
	}
	err = c.RequireServeSecrets()
	if err == nil || !strings.Contains(err.Error(), "ARTEX_MCP_PASSWORD") || !strings.Contains(err.Error(), "MODEL_PORT_KEY") {
		t.Errorf("RequireServeSecrets = %v", err)
	}
}

func TestParseRejects(t *testing.T) {
	cases := []struct{ name, yaml, want string }{
		{"unknown key", minimal + "bogus: 1\n", "bogus"},
		{"typo in nested key", minimal + "brain:\n  lease: 5m\n", "lease"},
		{"missing upstream", "listen: {model: ':1', mcp: ':2'}\n", "upstream.base_url"},
		{"bare number duration", minimal + "model_port: {keepalive: 15}\n", "duration"},
		{"header deadline beyond ARTEX", minimal + "model_port: {header_deadline: 5m}\n", "header_deadline"},
		{"attach timeout past deadline", minimal + "routing: {attach_timeout: 4m}\n", "attach_timeout"},
		{"keepalive beyond idle", minimal + "model_port: {keepalive: 3m}\n", "keepalive"},
		{"bad on_absent", minimal + "routing: {on_absent: maybe}\n", "on_absent"},
		{"bad role", minimal + "routing: {agent_roles: {judge: agent}}\n", "unknown role"},
		{"bad role route", minimal + "routing: {agent_roles: {goals: agent:claude}}\n", "agent or upstream"},
		{"max wait over 40s", minimal + "brain: {max_wait: 41s}\n", "max_wait"},
		{"view chars", minimal + "brain: {view_chars: 10}\n", "view_chars"},
		{"credentials in url", "upstream: {base_url: 'http://u:p@up/v1', model: m}\n", "credentials"},
		{"artex url path", minimal + "artex: {url: 'http://artex:8787/api'}\n", "path"},
		{"artex url scheme", minimal + "artex: {url: 'ftp://artex'}\n", "scheme"},
		{"env name", minimal + "artex: {password_env: 'NOT A NAME'}\n", "environment variable"},
		{"missing password env", minimal + "artex: {password_env: ''}\n", "password_env is required"},
		{"relative transcripts", minimal + "artex: {transcripts_dir: data/transcripts}\n", "transcripts_dir"},
		{"origin with path", minimal + "mcp: {allowed_origins: ['http://localhost:3000/x']}\n", "allowed_origins"},
		{"same listen", minimal + "listen: {model: ':9', mcp: ':9'}\n", "differ"},
		{"bad listen", minimal + "listen: {model: 'nope'}\n", "listen.model"},
		{"retention too short", minimal + "turnlog: {retention: 1m}\n", "retention"},
		{"turnlog path query", minimal + "turnlog: {path: '/data/x.db?mode=memory'}\n", "turnlog.path"},
		{"log level", minimal + "log_level: verbose\n", "log_level"},
		{"username control", minimal + "artex: {username: \"a\\tb\"}\n", "control"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml), env(nil))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestOrigins(t *testing.T) {
	c, err := Parse([]byte(minimal+"mcp: {allowed_origins: ['HTTP://LocalHost:3000/', 'http://localhost:3000', 'https://ui.example']}\n"), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.MCP.AllowedOrigins) != 2 || c.MCP.AllowedOrigins[0] != "http://localhost:3000" {
		t.Errorf("normalised origins = %v", c.MCP.AllowedOrigins)
	}
	for o, want := range map[string]bool{
		"http://localhost:3000": true, "http://LOCALHOST:3000": true, "https://ui.example": true,
		"http://localhost:3001": false, "null": false, "": false, "https://ui.example.evil": false,
	} {
		if got := c.MCP.AllowsOrigin(o); got != want {
			t.Errorf("AllowsOrigin(%q) = %v", o, got)
		}
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"15s": 15 * time.Second, "4m": 4 * time.Minute, "30d": 30 * 24 * time.Hour, "1d12h": 36 * time.Hour, " 2h ": 2 * time.Hour,
	} {
		got, err := ParseDuration(in)
		if err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "15", "-5s", "1d-5h", "d", "99999999d", "abc"} {
		if _, err := ParseDuration(in); err == nil {
			t.Errorf("ParseDuration(%q) accepted", in)
		}
	}
}

func TestSecretNeverPrints(t *testing.T) {
	const value = "s3cr3t-value"
	s := NewSecret(value)
	c := Default()
	c.Artex.Password = s
	var logBuf bytes.Buffer
	slog.New(slog.NewJSONHandler(&logBuf, nil)).Info("cfg", "secret", s, "artex", c.Artex)
	js, _ := json.Marshal(c.Artex)
	ys, _ := yaml.Marshal(struct{ S Secret }{s})
	outputs := []string{
		fmt.Sprint(s), fmt.Sprintf("%v %+v %#v %s %q %x %d", s, s, s, s, s, s, s),
		fmt.Sprintf("%+v %#v", c.Artex, c), logBuf.String(), string(js), string(ys), s.String(),
	}
	for _, o := range outputs {
		if strings.Contains(o, value) || strings.Contains(o, fmt.Sprintf("%x", value)) {
			t.Fatalf("secret leaked: %s", o)
		}
	}
	if !strings.Contains(fmt.Sprint(s), "redacted") || NewSecret("").String() != "[unset]" {
		t.Error("placeholders")
	}
	if s.Value() != value || !s.IsSet() {
		t.Error("Value")
	}
}

func TestSlogLevel(t *testing.T) {
	for lvl, want := range map[string]slog.Level{"debug": slog.LevelDebug, "info": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError} {
		c := Default()
		c.LogLevel = lvl
		if c.SlogLevel() != want {
			t.Errorf("%s", lvl)
		}
	}
}

func TestEmptyDocumentUsesDefaultsButNeedsUpstream(t *testing.T) {
	if _, err := Parse(nil, env(nil)); err == nil || !strings.Contains(err.Error(), "upstream") {
		t.Fatalf("err = %v", err)
	}
}
