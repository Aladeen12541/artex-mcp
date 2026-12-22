package setup

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	sqlfiles "artex-mcp/deploy/sql"
	"artex-mcp/internal/config"
)

// secrets are the generated credentials, as the env file holds them.
type secrets struct {
	servicePassword config.Secret // artex.password_env
	modelPortKey    config.Secret // model_port.api_key_env
	roDSN           config.Secret // artex.ro_dsn_env; unset when that is ""
	roPassword      config.Secret // the password inside roDSN
}

// secretVars lists the names of the env file's variables.
func (r *run) secretVars() []string {
	vars := []string{r.cfg.Artex.PasswordEnv, r.cfg.ModelPort.APIKeyEnv}
	if r.cfg.Artex.RODSNEnv != "" {
		vars = append(vars, r.cfg.Artex.RODSNEnv)
	}
	return vars
}

// readSecrets reads the env file. missing lists the variables it lacks (all
// of them when there is no file).
func (r *run) readSecrets() (sec secrets, missing []string, err error) {
	e, err := readEnvFile(r.path(EnvFile))
	if errors.Is(err, os.ErrNotExist) {
		return secrets{}, r.secretVars(), nil
	}
	if err != nil {
		return secrets{}, nil, err
	}
	return r.secretsFrom(e)
}

func (r *run) secretsFrom(e *envFile) (sec secrets, missing []string, err error) {
	get := func(name string) config.Secret {
		v := e.vals[name]
		if v == "" {
			missing = append(missing, name)
		}
		return config.NewSecret(v)
	}
	sec.servicePassword = get(r.cfg.Artex.PasswordEnv)
	sec.modelPortKey = get(r.cfg.ModelPort.APIKeyEnv)
	if r.cfg.Artex.RODSNEnv != "" {
		sec.roDSN = get(r.cfg.Artex.RODSNEnv)
		if sec.roDSN.IsSet() {
			cfg, perr := pgx.ParseConfig(sec.roDSN.Value())
			if perr != nil || cfg.Password == "" {
				return secrets{}, nil, fmt.Errorf("setup: %s in %s does not parse as a DSN with a password", r.cfg.Artex.RODSNEnv, r.path(EnvFile))
			}
			sec.roPassword = config.NewSecret(cfg.Password)
		}
	}
	return sec, missing, nil
}

// ensureSecrets writes the env file with every variable it lacks, generating
// the values. Existing values are never replaced. fresh makes a new file,
// which fails with an error matching os.ErrExist when one has appeared. It
// returns the secrets and the variables it added.
func (r *run) ensureSecrets(adminDSN config.Secret, fresh bool) (secrets, []string, error) {
	path := r.path(EnvFile)
	e, err := &envFile{vals: map[string]string{}}, error(nil)
	if !fresh {
		e, err = readEnvFile(path)
	}
	if err != nil {
		return secrets{}, nil, err
	}
	_, missing, err := r.secretsFrom(e)
	if err != nil {
		return secrets{}, nil, err
	}
	for _, name := range missing {
		var v string
		switch name {
		case r.cfg.Artex.PasswordEnv:
			v, err = randHex(r.d.rand, 24) // 48 characters; ARTEX allows up to 72 bytes
		case r.cfg.ModelPort.APIKeyEnv:
			v, err = randHex(r.d.rand, 32)
		case r.cfg.Artex.RODSNEnv:
			var pw string
			if pw, err = randHex(r.d.rand, 24); err == nil {
				v, err = readOnlyDSN(adminDSN, pw)
			}
		}
		if err != nil {
			return secrets{}, nil, err
		}
		if !envSafe(v) {
			return secrets{}, nil, fmt.Errorf("setup: the generated %s cannot be written to an env file unquoted; set it by hand", name)
		}
		e.set(name, v)
	}
	write := writeFileAtomic
	if fresh {
		write = createFileAtomic
	}
	if len(missing) > 0 {
		if err := write(path, e.bytes()); err != nil {
			return secrets{}, nil, fmt.Errorf("setup: write %s: %w", path, err)
		}
	}
	sec, still, err := r.secretsFrom(e)
	if err != nil {
		return secrets{}, nil, err
	}
	if len(still) > 0 {
		return secrets{}, nil, fmt.Errorf("setup: %s still lacks %s", path, strings.Join(still, ", "))
	}
	return sec, missing, nil
}

func randHex(rnd io.Reader, n int) (string, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(rnd, b); err != nil {
		return "", fmt.Errorf("setup: random: %w", err)
	}
	return hex.EncodeToString(b), nil
}

var sslModes = []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"}

var kvSSLModeRE = regexp.MustCompile(`(?:^|\s)sslmode\s*=\s*'?([a-z-]+)`)

// readOnlyDSN is a URL DSN for the read-only role on the administrator
// DSN's server and database, with its sslmode. Errors never quote the DSN.
func readOnlyDSN(adminDSN config.Secret, password string) (string, error) {
	cfg, err := pgx.ParseConfig(adminDSN.Value())
	if err != nil {
		return "", errors.New("setup: the admin DSN does not parse")
	}
	if cfg.Host == "" || cfg.Database == "" {
		return "", errors.New("setup: the admin DSN must name a host and a database")
	}
	u := url.URL{Scheme: "postgres", User: url.UserPassword(sqlfiles.ReadOnlyRole, password), Path: "/" + cfg.Database}
	q := url.Values{}
	port := strconv.Itoa(int(cfg.Port))
	if strings.HasPrefix(cfg.Host, "/") { // unix socket directory
		q.Set("host", cfg.Host)
		q.Set("port", port)
	} else {
		u.Host = net.JoinHostPort(cfg.Host, port)
	}
	if mode := sslModeOf(adminDSN.Value()); mode != "" {
		q.Set("sslmode", mode)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// sslModeOf returns the DSN's sslmode setting ("" when it has none).
func sslModeOf(dsn string) string {
	var mode string
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		if u, err := url.Parse(dsn); err == nil {
			mode = u.Query().Get("sslmode")
		}
	} else if m := kvSSLModeRE.FindStringSubmatch(dsn); m != nil {
		mode = m[1]
	}
	if slices.Contains(sslModes, mode) {
		return mode
	}
	return ""
}
