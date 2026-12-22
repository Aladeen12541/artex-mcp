package main

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"strings"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/auth"
	"artex-mcp/internal/config"
	"artex-mcp/internal/core"
	"artex-mcp/internal/turnlog"
)

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	return fs
}

// loadConfig loads configuration for an admin command (secrets resolved from
// the environment, but serve-only secrets not required).
func loadConfig(path string) (*config.Config, error) {
	if path == "" {
		return nil, fmt.Errorf("--config <file> is required")
	}
	return config.Load(path)
}

// openAdmin opens the tokens file for administration, backed by the turn log's
// automatic-grant store. The caller must close the returned store.
func openAdmin(ctx context.Context, cfg *config.Config) (*auth.Admin, *turnlog.Store, error) {
	store, err := turnlog.OpenAdmin(ctx, cfg.Turnlog.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("open turn log: %w", err)
	}
	return auth.NewAdmin(cfg.TokensFile, store), store, nil
}

// parseGrants validates grant names against the four grant kinds.
func parseGrants(names []string) ([]core.Grant, error) {
	var out []core.Grant
	for _, n := range names {
		switch core.Grant(n) {
		case core.GrantReview, core.GrantTranscript, core.GrantSession, core.GrantOperator:
			out = append(out, core.Grant(n))
		default:
			return nil, fmt.Errorf("unknown grant %q (want review|transcript|session|operator)", n)
		}
	}
	return out, nil
}

// shortURL strips any credentials from a base URL for safe display.
func shortURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return u.Scheme + "://" + u.Host
}

// artexStatusNote summarises an ARTEX error as a short status, never a body.
func artexStatusNote(err error) string {
	if s := artexapi.StatusOf(err); s != 0 {
		return fmt.Sprintf("HTTP %d", s)
	}
	return "unreachable"
}

func trimList(ss []string) []string {
	out := ss[:0]
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}
