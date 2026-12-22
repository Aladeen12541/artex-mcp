// Package upstream forwards a model-port request to the one configured upstream
// provider (plan §6.6): it replaces Authorization with the upstream key, strips
// X-Artex-Session, rewrites the model, streams the response back with flushing,
// and extracts usage for the turn record. It never logs request or response
// bodies, headers values, or credentials.
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"artex-mcp/internal/oai"
)

// Options configures the upstream client. Part C fills these from config.
type Options struct {
	BaseURL    string // e.g. http://fakeupstream:8080/v1 (no trailing /chat/completions)
	APIKey     string
	Model      string
	HTTPClient *http.Client // optional; a sensible default is used when nil
}

// Client forwards requests to the configured upstream.
type Client struct {
	opts Options
	http *http.Client
}

// Result reports the upstream status and the usage parsed from its response.
type Result struct {
	Status    int  // the upstream's status; 0 when it gave no answer
	Started   bool // Passthrough: the response to ARTEX has begun, so its status is fixed
	Usage     oai.Usage
	HaveUsage bool
}

// noAnswer wraps a transport or read error without the request URL, which a
// *url.Error repeats.
func noAnswer(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return fmt.Errorf("no complete answer from the upstream: %w", err)
}

// New builds a Client. A nil HTTPClient gets a default with no global timeout
// (streaming responses run long; callers pass a context for cancellation).
func New(opts Options) *Client {
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 0}
	}
	return &Client{opts: opts, http: hc}
}

func (c *Client) endpoint() string {
	return strings.TrimRight(c.opts.BaseURL, "/") + "/chat/completions"
}

func (c *Client) buildRequest(ctx context.Context, rawBody []byte, accept, contentType string) (*http.Request, error) {
	body := rewriteModel(rawBody, c.opts.Model)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.opts.APIKey)
	if contentType == "" {
		contentType = "application/json"
	}
	req.Header.Set("Content-Type", contentType)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	// X-Artex-Session is never set on the upstream request (session names are
	// internal); buildRequest simply does not add it.
	return req, nil
}

// Passthrough forwards orig's body to upstream and copies the upstream status,
// headers and body back to w verbatim, with flushing, parsing usage along the
// way. Use it for upstream routes and for an uncommitted on_absent=upstream /
// release-to-upstream turn (the status reaches ARTEX exactly).
//
// An error means ARTEX has no complete answer, and the caller must not let the
// response end as if it had one: while Result.Started is false it can still
// answer with an error status, afterwards it must abort the connection.
func (c *Client) Passthrough(ctx context.Context, w http.ResponseWriter, orig *http.Request, rawBody []byte) (Result, error) {
	req, err := c.buildRequest(ctx, rawBody, orig.Header.Get("Accept"), orig.Header.Get("Content-Type"))
	if err != nil {
		return Result{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Result{}, noAnswer(err)
	}
	defer resp.Body.Close()
	flush := flusherOf(w)

	if isSSE(resp.Header.Get("Content-Type")) {
		copyHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		usage, have, err := oai.CopyUsageFromSSE(w, flush, resp.Body)
		return Result{Status: resp.StatusCode, Started: true, Usage: usage, HaveUsage: have}, err
	}
	// A plain body is read whole first, so that one cut short can still
	// become an error status.
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Result{Status: resp.StatusCode}, noAnswer(err)
	}
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	usage, have := oai.ParseUsage(body)
	res := Result{Status: resp.StatusCode, Started: true, Usage: usage, HaveUsage: have}
	if _, err := w.Write(body); err != nil {
		return res, err
	}
	if flush != nil {
		flush()
	}
	return res, nil
}

// StreamInto forwards rawBody to upstream and copies its SSE body into the
// already-open stream w (headers already committed to ARTEX). A non-200 upstream
// status returns an error so the caller can abort the connection; mid-stream the
// status line can no longer be changed.
func (c *Client) StreamInto(ctx context.Context, w io.Writer, flush func(), accept, contentType string, rawBody []byte) (Result, error) {
	req, err := c.buildRequest(ctx, rawBody, accept, contentType)
	if err != nil {
		return Result{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Result{}, noAnswer(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Result{Status: resp.StatusCode}, fmt.Errorf("upstream status %d after commit", resp.StatusCode)
	}
	if isSSE(resp.Header.Get("Content-Type")) {
		usage, have, err := oai.CopyUsageFromSSE(w, flush, resp.Body)
		return Result{Status: resp.StatusCode, Usage: usage, HaveUsage: have}, err
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Result{Status: resp.StatusCode}, noAnswer(err)
	}
	usage, have := oai.ParseUsage(body)
	res := Result{Status: resp.StatusCode, Usage: usage, HaveUsage: have}
	if _, err := w.Write(body); err != nil {
		return res, err
	}
	if flush != nil {
		flush()
	}
	return res, nil
}

// rewriteModel replaces the value of the top-level "model" member with model
// and leaves every other byte of the body as it was: member order,
// whitespace, number spelling, string escapes and unknown members ARTEX
// merged into the request. Every top-level "model" member is replaced (a
// duplicate key cannot carry the agent model upstream); a body without one
// gets "model" as its first member. A body that is not a single JSON object
// is returned unchanged.
func rewriteModel(raw []byte, model string) []byte {
	value, err := json.Marshal(model)
	if err != nil {
		return raw
	}
	spans, open, ok := topLevelModelSpans(raw)
	if !ok {
		return raw
	}
	if len(spans) == 0 {
		member := append([]byte(`"model":`), value...)
		if !emptyObjectAfter(raw[open:]) {
			member = append(member, ',')
		}
		return slices.Concat(raw[:open], member, raw[open:])
	}
	out := make([]byte, 0, len(raw)+len(spans)*len(value))
	last := 0
	for _, sp := range spans {
		out = append(out, raw[last:sp[0]]...)
		out = append(out, value...)
		last = sp[1]
	}
	return append(out, raw[last:]...)
}

// topLevelModelSpans returns the byte ranges [start, end) of the values of the
// top-level "model" members of a JSON object, and the offset just after its
// opening brace. ok is false unless raw is exactly one valid JSON object
// (surrounding whitespace allowed).
func topLevelModelSpans(raw []byte) (spans [][2]int, open int, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, 0, false
	}
	open = int(dec.InputOffset())
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, 0, false
		}
		key, isKey := tok.(string)
		if !isKey {
			return nil, 0, false
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, 0, false
		}
		if key == "model" {
			end := int(dec.InputOffset())
			spans = append(spans, [2]int{end - len(v), end})
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, 0, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, 0, false
	}
	return spans, open, true
}

// emptyObjectAfter reports whether rest (the bytes after an object's opening
// brace) starts with optional whitespace and the closing brace.
func emptyObjectAfter(rest []byte) bool {
	t := bytes.TrimLeft(rest, " \t\r\n")
	return len(t) > 0 && t[0] == '}'
}

func copyHeaders(dst, src http.Header) {
	for k, vv := range src {
		switch http.CanonicalHeaderKey(k) {
		case "Content-Length", "Transfer-Encoding", "Connection", "Keep-Alive":
			continue // let the Go server manage framing
		}
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

func flusherOf(w io.Writer) func() {
	if f, ok := w.(http.Flusher); ok {
		return f.Flush
	}
	return nil
}

func isSSE(ct string) bool {
	return strings.Contains(strings.ToLower(ct), "text/event-stream")
}
