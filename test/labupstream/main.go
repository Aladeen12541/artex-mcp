// Command labupstream is the offline, OpenAI-compatible upstream of the
// artex-lab stack (deploy/docker-compose.dev.yml), so artex-mcp's upstream
// route can be exercised without a real provider. Every chat completion gets
// the same short answer (-reply), streamed when the request asks for it.
// With -target, requests from ARTEX's goals, planner and worker roles (told
// apart by the tools they offer) are answered by the lab script instead
// (test/labscript), which runs a task against the lab target to completion.
// It keeps no state and logs only its listen address; request bodies are
// read and dropped.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"io"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"artex-mcp/internal/oai"
	"artex-mcp/test/labscript"
)

func main() {
	addr := flag.String("listen", ":8080", "listen address")
	reply := flag.String("reply", "ok", "the answer to every chat completion the script does not take")
	target := flag.String("target", "", "the lab target URL; when set, the goals, planner and worker roles follow the lab script")
	evidence := flag.String("evidence", "artex-lab-target-marker-", "the substring of the target page line the scripted worker quotes")
	flag.Parse()

	var script *labscript.Script
	if *target != "" {
		script = &labscript.Script{Target: *target, Evidence: *evidence}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Addr: *addr, Handler: handler(*reply, script), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("labupstream: listening on %s", *addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// handler answers GET /v1/models with one model and every POST
// /v1/chat/completions with reply, or with the script's decision for the
// roles it plays when script is not nil.
func handler(reply string, script *labscript.Script) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"lab-upstream","object":"model","owned_by":"artex-lab"}]}`)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
		if err != nil {
			http.Error(w, `{"error":{"message":"bad request","type":"invalid_request_error"}}`, http.StatusBadRequest)
			return
		}
		req, err := oai.DecodeRequest(body)
		if err != nil {
			http.Error(w, `{"error":{"message":"bad request","type":"invalid_request_error"}}`, http.StatusBadRequest)
			return
		}
		act := labscript.Action{Text: reply}
		if script != nil {
			tools, msgs := labscript.FromRequest(req)
			if role := labscript.RoleOf(tools); role != labscript.RoleOther {
				act = script.Next(role, msgs)
			}
		}
		calls := make([]oai.ReplyToolCall, len(act.Calls))
		for i, c := range act.Calls {
			calls[i] = oai.ReplyToolCall{ID: callID(), Name: c.Name, Arguments: c.Arguments}
		}
		finish := "stop"
		if len(calls) > 0 {
			finish = "tool_calls"
		}
		usage := oai.Usage{PromptTokens: oai.EstimateTokens(len(body)), CompletionTokens: 1 + oai.EstimateTokens(len(act.Text))}
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_ = oai.WriteCompletion(w, req.Model, act.Text, "", calls, finish, usage)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		sw := oai.NewStreamWriter(w, req.Model)
		if act.Text != "" {
			_ = sw.Content(act.Text)
		}
		for i, c := range calls {
			_ = sw.ToolCall(i, c.ID, c.Name, c.Arguments)
		}
		_ = sw.Finish(finish)
		_ = sw.UsageChunk(usage)
		_ = sw.Done()
	})
	return mux
}

// callID returns a fresh tool-call id.
func callID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "call_" + hex.EncodeToString(b[:])
}
