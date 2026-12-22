package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
	"artex-mcp/internal/config"
)

// runCheck validates configuration and probes ARTEX, the read-only database and
// the upstream provider. Output is redacted: no secrets, no response bodies.
func runCheck(args []string) error {
	fs := newFlagSet("check")
	cfgPath := fs.String("config", "", "configuration file (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var failed bool
	okmark := func(ok bool) string {
		if ok {
			return "ok"
		}
		failed = true
		return "FAIL"
	}

	fmt.Printf("config:      ok (%s)\n", *cfgPath)
	if err := cfg.RequireServeSecrets(); err != nil {
		failed = true
		fmt.Printf("secrets:     FAIL (%v)\n", err)
	} else {
		fmt.Println("secrets:     ok (resolved from the environment)")
	}
	fmt.Printf("model_port:  %s\n", cfg.Listen.Model)
	fmt.Printf("mcp_port:    %s\n", cfg.Listen.MCP)

	// ARTEX login + reachability.
	api, aerr := artexapi.New(artexapi.Options{BaseURL: cfg.Artex.URL, Username: cfg.Artex.Username, Password: cfg.Artex.Password})
	if aerr != nil {
		fmt.Printf("artex:       FAIL (%v)\n", aerr)
		failed = true
	} else {
		_, lerr := api.ListTasks(ctx, 0)
		fmt.Printf("artex:       %s (%s, user %s)\n", okmark(lerr == nil), shortURL(cfg.Artex.URL), cfg.Artex.Username)
		if lerr != nil {
			fmt.Printf("             %s\n", artexStatusNote(lerr))
		}
		api.Close(ctx)
	}

	// Read-only database (optional).
	if cfg.Artex.RODSN.IsSet() {
		db, derr := artexdb.Open(ctx, cfg.Artex.RODSN, artexdb.Options{})
		fmt.Printf("database:    %s (read-only views)\n", okmark(derr == nil))
		if derr != nil {
			fmt.Printf("             %s\n", redactDBErr(derr))
		} else {
			db.Close()
		}
	} else {
		fmt.Println("database:    not configured (API task resolver in use)")
	}

	// Upstream reachability (GET <base>/models).
	fmt.Printf("upstream:    %s (%s)\n", okmark(probeUpstream(ctx, cfg) == nil), shortURL(cfg.Upstream.BaseURL))

	if failed {
		return errors.New("one or more checks failed")
	}
	fmt.Println("all checks passed")
	return nil
}

func probeUpstream(ctx context.Context, cfg *config.Config) error {
	if cfg.Upstream.BaseURL == "" {
		return errors.New("no upstream base_url")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.Upstream.BaseURL+"/models", nil)
	if err != nil {
		return err
	}
	if cfg.Upstream.APIKey.IsSet() {
		req.Header.Set("Authorization", "Bearer "+cfg.Upstream.APIKey.Value())
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// redactDBErr returns a DSN-free summary of a database error.
func redactDBErr(err error) string {
	if err == nil {
		return ""
	}
	// artexdb errors are already DSN-free; keep only a short class.
	return "could not open or verify the read-only views"
}
