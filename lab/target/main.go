// Command target is the only pentest target in artex-lab (lab/README.md): a
// tiny HTTP service on the lab's own Docker daemon that ARTEX's sandboxed
// workers reach through their egress proxy. Its home page carries a fixed
// marker, so an end-to-end test can tell that a fact quotes what a worker
// actually fetched. It serves synthetic content only, keeps no state and logs
// only its listen address.
//
//	target [-listen :8080]   serve
//	target -probe URL        exit 0 when URL answers 200 (the container's health check)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Marker is on the home page and nowhere else in the lab.
const Marker = "artex-lab-target-marker-7c1e5a93d2b64f08"

func main() {
	addr := flag.String("listen", ":8080", "listen address")
	probe := flag.String("probe", "", "check that this URL answers 200, then exit")
	flag.Parse()
	if *probe != "" {
		if err := check(*probe); err != nil {
			fmt.Fprintln(os.Stderr, "target:", err)
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Addr: *addr, Handler: handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("target: listening on %s", *addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// handler serves the home page (with the marker), a login form and a health
// path; everything else is 404.
func handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<!doctype html>\n<html><head><title>artex-lab target</title></head><body>\n"+
			"<h1>artex-lab target</h1>\n<p>%s</p>\n<p><a href=\"/login\">Sign in</a></p>\n</body></html>\n", Marker)
	})
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<!doctype html>\n<html><body><form method=\"post\" action=\"/login\">"+
			"<input name=\"username\"><input name=\"password\" type=\"password\"><button>Sign in</button></form></body></html>\n")
	})
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}

func check(url string) error {
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	return nil
}
