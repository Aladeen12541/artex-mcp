package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"artex-mcp/internal/config"
	"artex-mcp/internal/setup"
)

// runSetup drives internal/setup: it provisions (or tears down) the ARTEX LLM
// profiles that point agent roles at artex-mcp's model port.
func runSetup(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("setup needs a subcommand: preview|apply|rollback|verify")
	}
	action, rest := args[0], args[1:]

	fs := newFlagSet("setup " + action)
	cfgPath := fs.String("config", "", "configuration file (required)")
	stateDir := fs.String("state-dir", "", "directory for the setup journal and profile state")
	labels := fs.String("labels", "", "comma-separated agent labels (empty = every principal in the tokens file)")
	adminDSNEnv := fs.String("admin-dsn-env", "", "env var holding the admin Postgres DSN")
	adminUser := fs.String("admin-user", "", "ARTEX admin username (to create/delete profiles)")
	adminPassEnv := fs.String("admin-pass-env", "", "env var holding the ARTEX admin password")
	modelBaseURL := fs.String("model-base-url", "http://artex-mcp:8790/v1", "base URL ARTEX profiles should call")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}

	opts := setup.Options{
		Config:       cfg,
		AdminDSN:     config.NewSecret(lookupEnv(*adminDSNEnv)),
		StateDir:     *stateDir,
		Labels:       trimList(strings.Split(*labels, ",")),
		ModelBaseURL: *modelBaseURL,
		AdminUser:    *adminUser,
		AdminPass:    config.NewSecret(lookupEnv(*adminPassEnv)),
		Out:          os.Stdout,
	}

	ctx := context.Background()
	switch action {
	case "preview":
		return setup.Preview(ctx, opts)
	case "apply":
		return setup.Apply(ctx, opts)
	case "rollback":
		res, err := setup.Rollback(ctx, opts)
		if err == nil && len(res.Kept) > 0 {
			fmt.Printf("Left in place (setup no longer manages these; delete them yourself if they should go):\n")
			for _, k := range res.Kept {
				fmt.Printf("  %s: %s\n", k.What, k.Reason)
			}
		}
		return err
	case "verify":
		return setup.Verify(ctx, opts)
	default:
		return fmt.Errorf("unknown setup subcommand %q", action)
	}
}

// lookupEnv returns the value of the named env var, or "" when name is empty.
func lookupEnv(name string) string {
	if name == "" {
		return ""
	}
	return os.Getenv(name)
}
