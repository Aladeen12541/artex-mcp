// Package setup provisions what artex-mcp needs in ARTEX and removes it again
// (implementation plan §6.13):
//
//  1. an env file with generated secrets for the deployment: the service
//     user's password, the model-port key and the read-only DSN;
//  2. the ARTEX service user (a local account, inserted with the Postgres
//     administrator DSN);
//  3. the read-only role artex_brain_ro with the brain_ro views (only when
//     artex.ro_dsn_env is set);
//  4. one ARTEX LLM profile per agent label, "<Label> (MCP)" with model
//     agent:<label>, and one upstream profile with model upstream, all
//     pointing at the model port;
//  5. profiles.json, the profile → agent label map.
//
// Every change is written to StateDir/manifest.json (0600, fsynced) before it
// is made. Apply is idempotent: what the manifest records and still exists is
// kept, what it records but is gone is created again, and a resource that
// exists without being recorded, or a user or role replaced under the
// recorded name (another id or OID), is never touched (Apply refuses and
// changes nothing). State files are created without ever replacing one.
//
// Rollback removes, in reverse order, only what the manifest records and only
// while it is as setup left it: the service user with the recorded id and
// name, the read-only role with the recorded OID, a profile with every
// readable setting setup gave it, a file with the recorded checksum. Anything
// else (changed since, or not provably setup's) is left in place, reported,
// and handed back to the operator: the manifest lists it as released, and
// setup never touches it again. Secrets are written to the env file only;
// they are never printed.
//
// StateDir must be accessible by its owner only. It holds manifest.json,
// artex-mcp.env, profiles.json and .setup.lock.
package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"artex-mcp/internal/auth"
	"artex-mcp/internal/config"
)

// Options configures a setup run.
type Options struct {
	Config       *config.Config // loaded artex-mcp config (ARTEX URL, service user env names, …)
	AdminDSN     config.Secret  // Postgres admin DSN, read by the CLI from the env var named by --admin-dsn-env
	StateDir     string         // holds manifest.json (journal) and profiles.json
	Labels       []string       // agent labels to create ARTEX profiles for; empty = every principal in the tokens file
	ModelBaseURL string         // base URL ARTEX uses for the model port; default "http://artex-mcp:8790/v1"
	AdminUser    string         // ARTEX admin username used only to create/delete profiles
	AdminPass    config.Secret  // its password (from env); never stored
	Out          io.Writer      // human-readable progress, no secrets
}

// DefaultModelBaseURL is the model port as ARTEX reaches it on the compose
// network.
const DefaultModelBaseURL = "http://artex-mcp:8790/v1"

// File names in StateDir.
const (
	ManifestFile = "manifest.json"
	EnvFile      = "artex-mcp.env"
	ProfilesFile = "profiles.json"
	lockFile     = ".setup.lock"
)

// sessionHeader is the header ARTEX profiles send with every model call.
const sessionHeader = "X-Artex-Session"

// Preview prints what Apply would do, without changing anything. It inspects
// the database and ARTEX when the credentials for them are set and says so
// when they are not.
func Preview(ctx context.Context, o Options) error { return preview(ctx, o, realDeps()) }

// Apply creates or repairs everything setup manages. It needs the admin DSN
// and the ARTEX admin account. When ARTEX refuses a profile because it cannot
// reach the model port yet, start artex-mcp with the env file Apply wrote and
// run Apply again: what is done is recorded and kept.
func Apply(ctx context.Context, o Options) error { return apply(ctx, o, realDeps()) }

// Rollback removes, in reverse order, what the manifest records, then the
// manifest itself. Stop artex-mcp first. Resources setup did not create are
// never touched. A resource that changed since setup created it, or that
// setup cannot prove it created, is left in place and reported; Rollback
// still succeeds and returns it in the result.
func Rollback(ctx context.Context, o Options) (RollbackResult, error) {
	return rollback(ctx, o, realDeps())
}

// RollbackResult reports what Rollback left in place.
type RollbackResult struct {
	// Kept lists the resources rollback handed back to the operator, in this
	// run or an earlier one. Setup no longer manages them.
	Kept []Kept
}

// Kept is a resource Rollback left in place.
type Kept struct {
	Kind   string    // env_file, profiles_file, service_user, read_only_role or profile
	What   string    // the resource, as the progress output names it
	Reason string    // why setup left it: it changed, or setup cannot prove it created it
	Since  time.Time // when it was handed back
}

// Verify checks that each recorded resource exists and works: the env file,
// a login as the service user, the read-only role's limits, and the profiles'
// model, endpoint, session header and key. It returns an error if any check
// fails. It needs neither the admin DSN nor the ARTEX admin account.
func Verify(ctx context.Context, o Options) error { return verify(ctx, o, realDeps()) }

// run is one setup invocation.
type run struct {
	o       Options
	d       deps
	cfg     *config.Config
	out     io.Writer
	dir     string
	m       *manifest // nil until loaded or first journaled
	baseURL string
	unlock  func()
}

// newRun checks the options. create makes StateDir (0700) if it is missing.
func newRun(o Options, d deps, create bool) (*run, error) {
	if o.Config == nil {
		return nil, errors.New("setup: no configuration")
	}
	if o.StateDir == "" {
		return nil, errors.New("setup: no state directory")
	}
	dir, err := filepath.Abs(o.StateDir)
	if err != nil {
		return nil, fmt.Errorf("setup: state directory: %w", err)
	}
	base := o.ModelBaseURL
	if base == "" {
		base = DefaultModelBaseURL
	}
	if err := checkModelBaseURL(base); err != nil {
		return nil, err
	}
	for _, l := range o.Labels {
		if !auth.ValidLabel(l) {
			return nil, fmt.Errorf("setup: %q is not a valid agent label", l)
		}
	}
	out := o.Out
	if out == nil {
		out = io.Discard
	}
	r := &run{o: o, d: d, cfg: o.Config, out: out, dir: dir, baseURL: base, unlock: func() {}}
	if err := checkStateDir(dir, create); err != nil {
		return nil, err
	}
	return r, nil
}

// checkModelBaseURL requires an http(s) URL with a host and nothing secret
// in it, as ARTEX stores it in clear.
func checkModelBaseURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return errors.New("setup: the model base URL does not parse")
	case u.Scheme != "http" && u.Scheme != "https":
		return errors.New("setup: the model base URL must use http or https")
	case u.Hostname() == "":
		return errors.New("setup: the model base URL needs a host")
	case u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery:
		return errors.New("setup: the model base URL must not carry credentials, a query or a fragment")
	}
	return nil
}

// privateEndpoint is the host:port ARTEX_LLM_PRIVATE_ENDPOINTS must list for
// ARTEX to accept the model base URL.
func (r *run) privateEndpoint() string {
	u, err := url.Parse(r.baseURL)
	if err != nil {
		return r.baseURL
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// checkStateDir refuses a state directory that group or others can access:
// it holds the generated secrets.
func checkStateDir(dir string, create bool) error {
	fi, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) && create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("setup: create the state directory: %w", err)
		}
		fi, err = os.Stat(dir)
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil // preview and verify of a fresh install
	case err != nil:
		return fmt.Errorf("setup: state directory: %w", err)
	case !fi.IsDir():
		return fmt.Errorf("setup: %s is not a directory", dir)
	case fi.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("setup: the state directory %s has mode %04o; only its owner may access it (chmod 700)", dir, fi.Mode().Perm())
	}
	return nil
}

func (r *run) path(name string) string { return filepath.Join(r.dir, name) }

func (r *run) close() { r.unlock() }

// labels returns the agent labels to provision: Options.Labels, or every
// principal in the tokens file. Sorted, without duplicates.
func (r *run) labels(ctx context.Context) ([]string, error) {
	labels := slices.Clone(r.o.Labels)
	if len(labels) == 0 {
		ps, err := auth.NewAdmin(r.cfg.TokensFile, nil).List(ctx)
		if err != nil {
			return nil, fmt.Errorf("setup: read the agent labels: %w", err)
		}
		for _, p := range ps {
			labels = append(labels, p.Label)
		}
	}
	slices.Sort(labels)
	return slices.Compact(labels), nil
}

// profileName is "<Label> (MCP)" with the label's words capitalised:
// claude-code becomes "Claude Code (MCP)".
func profileName(label string) string {
	words := strings.FieldsFunc(label, func(r rune) bool { return r == '-' || r == '_' || r == '.' })
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ") + " (MCP)"
}

// upstreamProfileName names the upstream profile after the provider when it
// is DeepSeek (the plan's "DeepSeek (via MCP)"), generically otherwise.
func upstreamProfileName(model string) string {
	if strings.Contains(strings.ToLower(model), "deepseek") {
		return "DeepSeek (via MCP)"
	}
	return "Upstream (via MCP)"
}

func (r *run) printf(format string, args ...any) { fmt.Fprintf(r.out, format, args...) }

// line prints one aligned "verb  what" line.
func (r *run) line(verb, what string) { r.printf("  %-9s %s\n", verb, what) }
