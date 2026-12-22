// Package artexapi is artex-mcp's ARTEX REST client. The base URL is pinned,
// redirects are refused and every call must match a compiled allowlist of
// methods, path patterns and query parameters (plan §6.9, BUILD-SPEC §2);
// anything else fails in-process before a request is made. The client logs
// in with the service user, logs in again once on a 401, honours a short 429
// Retry-After, refreshes its session before it expires and logs out on Close.
//
// Errors carry the status and, separately, ARTEX's short reason; response
// bodies are never logged or put into error strings.
package artexapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"artex-mcp/internal/config"
)

// Errors returned before any request is made.
var (
	ErrNotAllowed = errors.New("artexapi: call not in the allowlist")
	ErrClosed     = errors.New("artexapi: client closed")
)

// Error is a non-2xx answer from ARTEX (or a refused redirect).
type Error struct {
	Method string
	Route  string // the allowlisted path pattern, e.g. /api/tasks/{id}/control
	Status int
	// Reason is ARTEX's own short error message for a 4xx answer, sanitised
	// and truncated. It can echo task data: show it to the authorised caller,
	// never log it. Error() does not include it.
	Reason     string
	RetryAfter time.Duration // set on 429
}

func (e *Error) Error() string {
	s := fmt.Sprintf("artex: %s %s: %d %s", e.Method, e.Route, e.Status, http.StatusText(e.Status))
	if e.RetryAfter > 0 {
		s += fmt.Sprintf(" (retry after %s)", e.RetryAfter)
	}
	return s
}

// StatusOf returns the HTTP status of an *Error in err's chain, or 0.
func StatusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// Options configures a Client or Setup.
type Options struct {
	BaseURL  string // e.g. http://artex:8787 (no path, query or credentials)
	Username string
	Password config.Secret

	HTTPClient       *http.Client  // optional; redirects are refused and cookies dropped regardless
	Timeout          time.Duration // per attempt; default 60s
	MaxRetryAfter    time.Duration // longest 429 Retry-After honoured once; default 5s
	MaxResponseBytes int64         // default 32 MiB
	RefreshMargin    time.Duration // log in again this long before the session expires; default 1h
	Logger           *slog.Logger  // default slog.Default()
	Now              func() time.Time
	Sleep            func(ctx context.Context, d time.Duration) error // waits out Retry-After; default timer
}

// Response is a successful ARTEX answer.
type Response struct {
	Status      int
	ContentType string // media type without parameters
	Body        []byte
}

// conn is the shared HTTP and session machinery of Client and Setup.
type conn struct {
	base     *url.URL
	user     string
	password config.Secret
	http     *http.Client
	timeout  time.Duration
	maxWait  time.Duration
	maxBody  int64
	margin   time.Duration
	log      *slog.Logger
	now      func() time.Time
	sleep    func(context.Context, time.Duration) error
	routes   []route

	authMu  sync.Mutex // serialises logins; guards the fields below
	token   string
	expires time.Time
	closed  bool
}

func newConn(o Options, routes []route) (*conn, error) {
	u, err := url.Parse(o.BaseURL)
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
		return nil, fmt.Errorf("artexapi: base URL must be http(s)://host[:port]")
	case u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/"):
		return nil, fmt.Errorf("artexapi: base URL must not carry credentials, a path, query or fragment")
	case o.Username == "" || !o.Password.IsSet():
		return nil, fmt.Errorf("artexapi: service username and password are required")
	}
	c := &conn{
		base:     &url.URL{Scheme: u.Scheme, Host: u.Host},
		user:     o.Username,
		password: o.Password,
		timeout:  o.Timeout,
		maxWait:  o.MaxRetryAfter,
		maxBody:  o.MaxResponseBytes,
		margin:   o.RefreshMargin,
		log:      o.Logger,
		now:      o.Now,
		sleep:    o.Sleep,
		routes:   routes,
	}
	if c.timeout <= 0 {
		c.timeout = 60 * time.Second
	}
	if c.maxWait <= 0 {
		c.maxWait = 5 * time.Second
	}
	if c.maxBody <= 0 {
		c.maxBody = 32 << 20
	}
	if c.margin <= 0 {
		c.margin = time.Hour
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.sleep == nil {
		c.sleep = sleepCtx
	}
	hc := &http.Client{Transport: &http.Transport{
		Proxy:                 nil, // never an environment proxy: ARTEX is reached directly
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}}
	if o.HTTPClient != nil {
		cp := *o.HTTPClient
		hc = &cp
	}
	hc.Jar = nil
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.http = hc
	return c, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// do runs an allowlisted call with the session token: one re-login and
// retry on 401, one bounded wait and retry on 429.
func (c *conn) do(ctx context.Context, method, path string, query url.Values, body any) (*Response, error) {
	r := match(c.routes, method, path)
	if r == nil {
		return nil, fmt.Errorf("%w: %s %s", ErrNotAllowed, method, clip(path, 120))
	}
	if !r.checkQuery(query) {
		return nil, fmt.Errorf("%w: query of %s %s", ErrNotAllowed, method, r.pattern)
	}
	var payload []byte
	switch {
	case body != nil && !r.body:
		return nil, fmt.Errorf("%w: %s %s takes no body", ErrNotAllowed, method, r.pattern)
	case body != nil:
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("artexapi: encode %s %s: %w", method, r.pattern, err)
		}
	case r.body:
		payload = []byte("{}")
	}
	tok, err := c.currentToken(ctx)
	if err != nil {
		return nil, err
	}
	reloggedIn, waited := false, false
	for {
		res, err := c.send(ctx, r, method, path, query, payload, tok)
		if err != nil {
			return nil, err
		}
		if res.err == nil {
			return &Response{Status: res.status, ContentType: res.contentType, Body: res.body}, nil
		}
		apiErr := res.err
		switch {
		case apiErr.Status == http.StatusUnauthorized && !reloggedIn:
			reloggedIn = true
			c.log.Warn("artex session rejected; logging in again", "route", r.pattern)
			if tok, err = c.relogin(ctx, tok); err != nil {
				return nil, err
			}
		case apiErr.Status == http.StatusTooManyRequests && !waited && apiErr.RetryAfter <= c.maxWait:
			waited = true
			if err := c.sleep(ctx, apiErr.RetryAfter); err != nil {
				return nil, err
			}
		default:
			return nil, apiErr
		}
	}
}

// result is one attempt's outcome: a body on 2xx, an *Error otherwise.
type result struct {
	status      int
	contentType string
	body        []byte
	err         *Error
}

// send performs one attempt. A transport failure is returned as error; an
// HTTP answer is returned as result (with err set for non-2xx).
func (c *conn) send(ctx context.Context, r *route, method, path string, query url.Values, payload []byte, tok string) (*result, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	u := *c.base
	u.Path = path
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, fmt.Errorf("artexapi: %s %s: %w", method, r.pattern, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/markdown;q=0.9, */*;q=0.1")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	start := c.now()
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("artexapi: %s %s: %w", method, r.pattern, transportErr(err))
	}
	defer resp.Body.Close()
	c.log.Debug("artex call", "method", method, "route", r.pattern, "status", resp.StatusCode, "ms", c.now().Sub(start).Milliseconds())

	res := &result{status: resp.StatusCode}
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err == nil {
		res.contentType = mt
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		body, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
		if err != nil {
			return nil, fmt.Errorf("artexapi: %s %s: read response: %w", method, r.pattern, transportErr(err))
		}
		if int64(len(body)) > c.maxBody {
			return nil, fmt.Errorf("artexapi: %s %s: response larger than %d bytes", method, r.pattern, c.maxBody)
		}
		res.body = body
		return res, nil
	}
	e := &Error{Method: method, Route: r.pattern, Status: resp.StatusCode}
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		e.Reason = "redirect refused"
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		e.Reason = errorReason(resp.Body)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		e.RetryAfter = retryAfter(resp.Header.Get("Retry-After"), c.now())
	}
	res.err = e
	return res, nil
}

// transportErr strips the URL from *url.Error (it names the host only, but
// keeps messages short and uniform).
func transportErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// errorReason extracts ARTEX's {"error": "..."} message from a 4xx body,
// sanitised to one short printable line.
func errorReason(body io.Reader) string {
	raw, _ := io.ReadAll(io.LimitReader(body, 4096))
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return ""
	}
	return clip(e.Error, 160)
}

// clip keeps printable characters, collapses whitespace and truncates to n runes.
func clip(s string, n int) string {
	var b strings.Builder
	count, space := 0, false
	for _, r := range s {
		if count >= n {
			b.WriteString("…")
			break
		}
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
			count++
		}
		space = false
		b.WriteRune(r)
		count++
	}
	return b.String()
}

// retryAfter parses a Retry-After header (seconds or HTTP date); unknown or
// missing values count as one second.
func retryAfter(h string, now time.Time) time.Duration {
	h = strings.TrimSpace(h)
	if secs, err := strconv.Atoi(h); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		if d := t.Sub(now); d > 0 {
			return d.Round(time.Second)
		}
		return 0
	}
	return time.Second
}

// currentToken returns a session token, logging in when there is none or
// when the session is about to expire.
func (c *conn) currentToken(ctx context.Context) (string, error) {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if c.closed {
		return "", ErrClosed
	}
	if c.token != "" && c.now().Add(c.margin).Before(c.expires) {
		return c.token, nil
	}
	return c.loginLocked(ctx)
}

// relogin replaces a token ARTEX rejected, unless another caller already did.
func (c *conn) relogin(ctx context.Context, rejected string) (string, error) {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if c.closed {
		return "", ErrClosed
	}
	if c.token != "" && c.token != rejected {
		return c.token, nil
	}
	c.token = "" // the rejected session needs no logout
	return c.loginLocked(ctx)
}

// loginLocked logs in, reads the session expiry and logs the previous
// session out. c.authMu must be held.
func (c *conn) loginLocked(ctx context.Context) (string, error) {
	type creds struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	payload, err := json.Marshal(creds{Username: c.user, Password: c.password.Value()})
	if err != nil {
		return "", fmt.Errorf("artexapi: login: %w", err)
	}
	login := match(authRoutes, "POST", "/api/auth/login")
	var res *result
	for attempt := 0; ; attempt++ {
		if res, err = c.send(ctx, login, "POST", login.pattern, nil, payload, ""); err != nil {
			return "", err
		}
		if res.err != nil && res.err.Status == http.StatusTooManyRequests && attempt == 0 && res.err.RetryAfter <= c.maxWait {
			if err := c.sleep(ctx, res.err.RetryAfter); err != nil {
				return "", err
			}
			continue
		}
		break
	}
	if res.err != nil {
		if res.err.Status == http.StatusUnauthorized || res.err.Status == http.StatusForbidden {
			c.log.Error("ARTEX refused the service login; check artex.username and the password variable")
		}
		return "", res.err
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(res.body, &out); err != nil || out.Token == "" || len(out.Token) > 8192 || strings.ContainsAny(out.Token, " \t\r\n") {
		return "", fmt.Errorf("artexapi: login: malformed answer")
	}
	expires := c.now().Add(c.margin + time.Hour) // fallback when /api/me is unavailable
	me := match(authRoutes, "GET", "/api/me")
	if r, err := c.send(ctx, me, "GET", me.pattern, nil, nil, out.Token); err == nil && r.err == nil {
		var m struct {
			ExpiresAt time.Time `json:"expires_at"`
		}
		if json.Unmarshal(r.body, &m) == nil && !m.ExpiresAt.IsZero() {
			expires = m.ExpiresAt
		}
	}
	if old := c.token; old != "" {
		c.logoutLocked(ctx, old)
	}
	c.token, c.expires = out.Token, expires
	c.log.Info("logged in to ARTEX", "expires", expires.UTC().Format(time.RFC3339))
	return out.Token, nil
}

// logoutLocked ends a session, best effort.
func (c *conn) logoutLocked(ctx context.Context, tok string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	lo := match(authRoutes, "POST", "/api/auth/logout")
	if r, err := c.send(ctx, lo, "POST", lo.pattern, nil, nil, tok); err != nil || r.err != nil {
		c.log.Warn("ARTEX logout failed; the session expires on its own")
	}
}

// close logs the session out and refuses further calls.
func (c *conn) close(ctx context.Context) {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	if c.token != "" {
		c.logoutLocked(ctx, c.token)
		c.token = ""
	}
	c.http.CloseIdleConnections()
}
