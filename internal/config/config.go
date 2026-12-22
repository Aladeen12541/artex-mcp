// Package config loads artex-mcp's YAML configuration (implementation plan
// §5), applies defaults, validates the result and resolves the credentials
// named by the *_env fields from the environment. Credentials are held as
// Secret values, which never print.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"artex-mcp/internal/core"
)

// Config is the whole configuration file.
type Config struct {
	Listen     Listen    `yaml:"listen"`
	Artex      Artex     `yaml:"artex"`
	Upstream   Upstream  `yaml:"upstream"`
	ModelPort  ModelPort `yaml:"model_port"`
	Routing    Routing   `yaml:"routing"`
	Brain      Brain     `yaml:"brain"`
	Operate    Operate   `yaml:"operate"`
	Review     Review    `yaml:"review"`
	MCP        MCP       `yaml:"mcp"`
	Turnlog    Turnlog   `yaml:"turnlog"`
	TokensFile string    `yaml:"tokens_file"`
	LogLevel   string    `yaml:"log_level"` // debug | info | warn | error
}

// Listen holds the two listen addresses.
type Listen struct {
	Model string `yaml:"model"` // OpenAI-compatible port only ARTEX calls; never published
	MCP   string `yaml:"mcp"`   // MCP port for agents
}

// Artex locates the ARTEX server and the service identity artex-mcp uses.
type Artex struct {
	URL            string `yaml:"url"`
	Username       string `yaml:"username"`
	PasswordEnv    string `yaml:"password_env"`
	RODSNEnv       string `yaml:"ro_dsn_env"`      // "" = no read-only database
	TranscriptsDir string `yaml:"transcripts_dir"` // "" = artex_transcript disabled

	Password Secret `yaml:"-"` // from PasswordEnv
	RODSN    Secret `yaml:"-"` // from RODSNEnv; unset means the read-only database is not used
}

// Upstream is the one configured upstream provider (OpenAI-compatible).
type Upstream struct {
	BaseURL   string `yaml:"base_url"`
	APIKeyEnv string `yaml:"api_key_env"` // "" = the upstream takes no key
	Model     string `yaml:"model"`

	APIKey Secret `yaml:"-"` // from APIKeyEnv
}

// ModelPort configures the port ARTEX's LLM profiles point at.
type ModelPort struct {
	APIKeyEnv      string   `yaml:"api_key_env"`
	Keepalive      Duration `yaml:"keepalive"`
	HeaderDeadline Duration `yaml:"header_deadline"`

	APIKey Secret `yaml:"-"` // from APIKeyEnv: the key ARTEX's profiles send
}

// Routing holds the default routing policy (BUILD-SPEC §6.1).
type Routing struct {
	AttachWindow  Duration             `yaml:"attach_window"`
	AttachTimeout Duration             `yaml:"attach_timeout"`
	OnAbsent      string               `yaml:"on_absent"`   // upstream | wait | fail
	AgentRoles    map[core.Role]string `yaml:"agent_roles"` // role → agent | upstream
}

// AgentRole reports whether turns of role may go to an agent at all:
// it returns core.RouteAgent or core.RouteUpstream. Unknown roles are upstream.
func (r Routing) AgentRole(role core.Role) string {
	if r.AgentRoles[role] == core.RouteAgent {
		return core.RouteAgent
	}
	return core.RouteUpstream
}

// Brain tunes the brain tools.
type Brain struct {
	LeaseTTL    Duration `yaml:"lease_ttl"`
	MaxWait     Duration `yaml:"max_wait"`
	ViewChars   int      `yaml:"view_chars"`
	OrphanGrace Duration `yaml:"orphan_grace"`
}

// Operate holds the opt-in gates of plan §6.10; all default to false.
type Operate struct {
	AllowTurbo           bool `yaml:"allow_turbo"`
	AllowFindingStatus   bool `yaml:"allow_finding_status"`
	AllowGoalWaiveDelete bool `yaml:"allow_goal_waive_delete"`
}

// Review configures review tools.
type Review struct {
	SQLEnabled bool `yaml:"sql_enabled"` // artex_sql; off until task isolation is proven (plan §6.9)
}

// MCP configures the MCP port.
type MCP struct {
	// AllowedOrigins lists the browser origins ("scheme://host[:port]") that
	// may call the MCP port. A request with any other Origin header gets 403;
	// requests without an Origin header are not affected. Normalised to lower
	// case without a trailing slash.
	AllowedOrigins []string `yaml:"allowed_origins"`
}

// AllowsOrigin reports whether origin is in the allowlist (case-insensitive).
func (m MCP) AllowsOrigin(origin string) bool {
	o, err := normalizeOrigin(origin)
	return err == nil && slices.Contains(m.AllowedOrigins, o)
}

// Turnlog configures the SQLite audit store.
type Turnlog struct {
	Path      string   `yaml:"path"`
	Retention Duration `yaml:"retention"`
}

// Default returns the defaults of plan §5.
func Default() *Config {
	return &Config{
		Listen: Listen{Model: ":8790", MCP: ":8795"},
		Artex: Artex{
			URL:         "http://artex:8787",
			Username:    "artex-mcp",
			PasswordEnv: "ARTEX_MCP_PASSWORD",
			RODSNEnv:    "ARTEX_MCP_RO_DSN",
		},
		ModelPort: ModelPort{
			APIKeyEnv:      "MODEL_PORT_KEY",
			Keepalive:      Duration(15 * time.Second),
			HeaderDeadline: Duration(4 * time.Minute),
		},
		Routing: Routing{
			AttachWindow:  Duration(90 * time.Second),
			AttachTimeout: Duration(120 * time.Second),
			OnAbsent:      core.AbsentFail,
			AgentRoles: map[core.Role]string{
				core.RoleGoals:     core.RouteAgent,
				core.RolePlanner:   core.RouteAgent,
				core.RoleWorker:    core.RouteAgent,
				core.RoleMainAgent: core.RouteAgent,
				core.RoleCompactor: core.RouteUpstream,
				core.RoleBtw:       core.RouteUpstream,
			},
		},
		Brain: Brain{
			LeaseTTL:    Duration(5 * time.Minute),
			MaxWait:     Duration(40 * time.Second),
			ViewChars:   20000,
			OrphanGrace: Duration(20 * time.Second),
		},
		Turnlog:    Turnlog{Path: "/data/turnlog.db", Retention: Duration(30 * 24 * time.Hour)},
		TokensFile: "/config/tokens.yaml",
		LogLevel:   "info",
	}
}

// Load reads the YAML file at path, applies defaults, validates the result
// and resolves the *_env credentials with os.LookupEnv. Missing credentials
// are not an error here; serve checks them with RequireServeSecrets.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return Parse(data, os.LookupEnv)
}

// Parse is Load for YAML already in memory, with an injectable environment.
// Unknown keys are rejected so a typo cannot silently fall back to a default.
func Parse(data []byte, lookupEnv func(string) (string, bool)) (*Config, error) {
	c := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c.resolveSecrets(lookupEnv)
	return c, nil
}

// RequireServeSecrets reports the credentials `serve` needs but the
// environment does not provide. It names the variables, never values.
func (c *Config) RequireServeSecrets() error {
	var missing []string
	if !c.Artex.Password.IsSet() {
		missing = append(missing, c.Artex.PasswordEnv)
	}
	if !c.ModelPort.APIKey.IsSet() {
		missing = append(missing, c.ModelPort.APIKeyEnv)
	}
	if c.Upstream.APIKeyEnv != "" && !c.Upstream.APIKey.IsSet() {
		missing = append(missing, c.Upstream.APIKeyEnv)
	}
	if len(missing) > 0 {
		return fmt.Errorf("config: environment variables not set: %s", strings.Join(missing, ", "))
	}
	return nil
}

// SlogLevel returns LogLevel as a slog.Level.
func (c *Config) SlogLevel() slog.Level {
	switch c.LogLevel {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func (c *Config) resolveSecrets(lookupEnv func(string) (string, bool)) {
	get := func(name string) Secret {
		if name == "" {
			return Secret{}
		}
		v, _ := lookupEnv(name)
		return Secret{v: v}
	}
	c.Artex.Password = get(c.Artex.PasswordEnv)
	c.Artex.RODSN = get(c.Artex.RODSNEnv)
	c.Upstream.APIKey = get(c.Upstream.APIKeyEnv)
	c.ModelPort.APIKey = get(c.ModelPort.APIKeyEnv)
}

// Limits from ARTEX and the MCP clients (BUILD-SPEC §2, §4).
const (
	artexHeaderTimeout = 5 * time.Minute // ARTEX_LLM_RESPONSE_HEADER_TIMEOUT
	artexIdleTimeout   = 3 * time.Minute // ARTEX_LLM_STREAM_IDLE_TIMEOUT
	maxWaitCap         = 40 * time.Second
)

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (c *Config) validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	for _, l := range []struct{ name, addr string }{{"listen.model", c.Listen.Model}, {"listen.mcp", c.Listen.MCP}} {
		if err := checkListenAddr(l.addr); err != nil {
			bad("%s: %v", l.name, err)
		}
	}
	if c.Listen.Model == c.Listen.MCP {
		bad("listen.model and listen.mcp must differ")
	}

	if err := checkBaseURL(c.Artex.URL, false); err != nil {
		bad("artex.url: %v", err)
	}
	if err := checkUsername(c.Artex.Username); err != nil {
		bad("artex.username: %v", err)
	}
	checkEnv := func(field, name string, required bool) {
		switch {
		case name == "" && required:
			bad("%s is required", field)
		case name != "" && !envNameRE.MatchString(name):
			bad("%s: %q is not an environment variable name", field, name)
		}
	}
	checkEnv("artex.password_env", c.Artex.PasswordEnv, true)
	checkEnv("artex.ro_dsn_env", c.Artex.RODSNEnv, false)
	if d := c.Artex.TranscriptsDir; d != "" && !filepath.IsAbs(d) {
		bad("artex.transcripts_dir must be an absolute path")
	}

	if err := checkBaseURL(c.Upstream.BaseURL, true); err != nil {
		bad("upstream.base_url: %v", err)
	}
	checkEnv("upstream.api_key_env", c.Upstream.APIKeyEnv, false)
	if m := c.Upstream.Model; m == "" || strings.IndexFunc(m, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		bad("upstream.model must be a non-empty model name without spaces")
	}

	checkEnv("model_port.api_key_env", c.ModelPort.APIKeyEnv, true)
	ka, hd := c.ModelPort.Keepalive.D(), c.ModelPort.HeaderDeadline.D()
	if ka <= 0 || ka >= artexIdleTimeout {
		bad("model_port.keepalive must be above 0 and below ARTEX's %s stream idle timeout", artexIdleTimeout)
	}
	if hd <= 0 || hd >= artexHeaderTimeout {
		bad("model_port.header_deadline must be above 0 and below ARTEX's %s header timeout", artexHeaderTimeout)
	}

	if c.Routing.AttachWindow <= 0 {
		bad("routing.attach_window must be above 0")
	}
	if at := c.Routing.AttachTimeout.D(); at <= 0 || at >= hd {
		bad("routing.attach_timeout must be above 0 and below model_port.header_deadline")
	}
	switch c.Routing.OnAbsent {
	case core.AbsentUpstream, core.AbsentWait, core.AbsentFail:
	default:
		bad("routing.on_absent must be upstream, wait or fail")
	}
	for role, route := range c.Routing.AgentRoles {
		if !slices.Contains(core.RoutableRoles, role) {
			bad("routing.agent_roles: unknown role %q", role)
		}
		if route != core.RouteAgent && route != core.RouteUpstream {
			bad("routing.agent_roles.%s must be agent or upstream", role)
		}
	}

	if lt := c.Brain.LeaseTTL.D(); lt < 10*time.Second || lt > 24*time.Hour {
		bad("brain.lease_ttl must be between 10s and 24h")
	}
	if mw := c.Brain.MaxWait.D(); mw <= 0 || mw > maxWaitCap {
		bad("brain.max_wait must be above 0 and at most %s", maxWaitCap)
	}
	if vc := c.Brain.ViewChars; vc < 1000 || vc > 1_000_000 {
		bad("brain.view_chars must be between 1000 and 1000000")
	}
	if og := c.Brain.OrphanGrace.D(); og <= 0 || og > 5*time.Minute {
		bad("brain.orphan_grace must be above 0 and at most 5m")
	}

	origins := make([]string, 0, len(c.MCP.AllowedOrigins))
	for _, o := range c.MCP.AllowedOrigins {
		n, err := normalizeOrigin(o)
		if err != nil {
			bad("mcp.allowed_origins: %q: %v", o, err)
			continue
		}
		if !slices.Contains(origins, n) {
			origins = append(origins, n)
		}
	}
	c.MCP.AllowedOrigins = origins

	if p := c.Turnlog.Path; p == "" || strings.ContainsAny(p, "?#") {
		bad("turnlog.path must be a file path without '?' or '#'")
	}
	if r := c.Turnlog.Retention.D(); r < time.Hour || r > maxDays*24*time.Hour {
		bad("turnlog.retention must be between 1h and %dd", maxDays)
	}
	if c.TokensFile == "" {
		bad("tokens_file is required")
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		bad("log_level must be debug, info, warn or error")
	}
	return errors.Join(errs...)
}

func checkListenAddr(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("want host:port")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("port must be 1-65535")
	}
	return nil
}

// checkBaseURL requires an absolute http(s) URL without credentials, query
// or fragment, so nothing secret can sit in a value that gets logged.
func checkBaseURL(raw string, pathAllowed bool) error {
	u, err := url.Parse(raw)
	if err != nil || raw == "" {
		return fmt.Errorf("not a URL")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return fmt.Errorf("scheme must be http or https")
	case u.Host == "" || u.Hostname() == "":
		return fmt.Errorf("host is required")
	case u.User != nil:
		return fmt.Errorf("credentials do not belong in the URL")
	case u.RawQuery != "" || u.Fragment != "" || u.ForceQuery:
		return fmt.Errorf("query and fragment are not allowed")
	case !pathAllowed && u.Path != "" && u.Path != "/":
		return fmt.Errorf("path is not allowed")
	}
	return nil
}

// checkUsername mirrors ARTEX's users_username_* checks.
func checkUsername(name string) error {
	switch {
	case strings.TrimSpace(name) != name || name == "":
		return fmt.Errorf("must be non-empty without surrounding spaces")
	case !utf8.ValidString(name) || utf8.RuneCountInString(name) > 128:
		return fmt.Errorf("must be valid UTF-8 of at most 128 characters")
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return fmt.Errorf("must not contain control characters")
	}
	return nil
}

func normalizeOrigin(o string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(o))
	if err != nil {
		return "", fmt.Errorf("not a URL")
	}
	scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	switch {
	case scheme != "http" && scheme != "https":
		return "", fmt.Errorf("scheme must be http or https")
	case host == "" || u.User != nil:
		return "", fmt.Errorf("want scheme://host[:port]")
	case (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery:
		return "", fmt.Errorf("an origin has no path, query or fragment")
	}
	return scheme + "://" + host, nil
}
