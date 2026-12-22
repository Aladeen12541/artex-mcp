package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// busyAddr returns a loopback address something already listens on.
func busyAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l.Addr().String()
}

// freeAddr returns a loopback address nothing listens on (config refuses
// port 0).
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// A port that cannot be bound is an error (a non-zero exit), reported before
// artex-mcp counts as started, and serve releases what it opened.
func TestServeFailsOnABusyPort(t *testing.T) {
	cases := []struct {
		name, want string
		model, mcp func(t *testing.T) string
	}{
		{"model port", "model port: listen tcp ", busyAddr, freeAddr},
		{"mcp port", "mcp port: listen tcp ", freeAddr, busyAddr},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ARTEX_MCP_PASSWORD", "dummy")
			t.Setenv("MODEL_PORT_KEY", "dummy")
			if err := os.WriteFile(filepath.Join(dir, "tokens.yaml"), []byte("version: 1\nprincipals: []\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			spec := fmt.Sprintf("listen: {model: '%s', mcp: '%s'}\nartex: {url: 'http://127.0.0.1:1', ro_dsn_env: ''}\n"+
				"upstream: {model: dummy, base_url: 'http://127.0.0.1:1/v1'}\nturnlog: {path: '%s/turnlog.db'}\ntokens_file: '%s/tokens.yaml'\n",
				tc.model(t), tc.mcp(t), dir, dir)
			cfg := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(cfg, []byte(spec), 0o600); err != nil {
				t.Fatal(err)
			}
			// Twice: the second run would fail on the turn log, held by a
			// first run that did not close it, instead of on the port.
			for range 2 {
				err := runServe([]string{"--config", cfg})
				if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "address already in use") {
					t.Fatalf("runServe = %v, want %q … address already in use", err, tc.want)
				}
			}
		})
	}
}

// failingListener stops serving at its first Accept, as a listener that dies
// does.
type failingListener struct{ net.Listener }

var errAcceptFailed = errors.New("accept failed")

func (failingListener) Accept() (net.Conn, error) { return nil, errAcceptFailed }

func TestServeUntil(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	listen := func(t *testing.T) net.Listener {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })

	t.Run("a failing port stops both and is the error", func(t *testing.T) {
		good, bad := listen(t), listen(t)
		err := serveUntil(context.Background(), log,
			port{name: "model-port", handler: ok, ln: good},
			port{name: "mcp", handler: ok, ln: failingListener{bad}})
		if !errors.Is(err, errAcceptFailed) || !strings.HasPrefix(err.Error(), "mcp port: ") {
			t.Fatalf("serveUntil = %v", err)
		}
		if c, err := net.Dial("tcp4", good.Addr().String()); err == nil {
			c.Close()
			t.Error("the other port still accepts connections")
		}
	})
	t.Run("a stop signal is a clean stop", func(t *testing.T) {
		l := listen(t)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- serveUntil(ctx, log, port{name: "mcp", handler: ok, ln: l}) }()
		resp, err := http.Get("http://" + l.Addr().String() + "/")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("serveUntil after the signal = %v, want nil", err)
		}
		if c, err := net.Dial("tcp4", l.Addr().String()); err == nil {
			c.Close()
			t.Error("the port still accepts connections")
		}
	})
}
