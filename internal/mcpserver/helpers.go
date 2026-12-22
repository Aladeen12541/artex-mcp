package mcpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
)

// errARTEXFailed is the generic message for transport failures and anything
// else that is not ARTEX's own answer.
var errARTEXFailed = errors.New("the ARTEX request failed; check brain_status for connectivity")

// maxReason bounds the ARTEX reason a refusal shows, in characters.
const maxReason = 200

// apiError turns an ARTEX error into a one-line, client-safe message. A 4xx
// answer becomes "ARTEX refused (<status>): <reason>", the reason being
// ARTEX's own short JSON error message (it may echo task data, which the
// authorised caller may see) on one line, control characters stripped, at most
// 200 characters. Any other status keeps a short status summary and a
// transport failure the generic message: never a response body, and nothing
// here is logged (plan §6.8, §6.10).
func apiError(err error) error {
	var e *artexapi.Error
	if errors.As(err, &e) {
		if e.Status >= 400 && e.Status < 500 {
			reason := oneLineReason(e.Reason)
			if reason == "" && e.Status == http.StatusConflict {
				reason = "the task or resource is busy; try again"
			}
			if reason == "" {
				reason = strings.ToLower(orText(http.StatusText(e.Status), "request refused"))
			}
			if e.RetryAfter > 0 {
				reason += fmt.Sprintf(" (retry after %s)", e.RetryAfter)
			}
			return fmt.Errorf("ARTEX refused (%d): %s", e.Status, reason)
		}
		return fmt.Errorf("ARTEX %s returned %d", e.Route, e.Status)
	}
	if errors.Is(err, artexapi.ErrNotAllowed) {
		return errors.New("that ARTEX call is not permitted by artex-mcp")
	}
	return errARTEXFailed
}

// oneLineReason keeps the printable characters of s on one line, collapsing
// whitespace and control characters into single spaces, and cuts it to
// maxReason characters.
func oneLineReason(s string) string {
	words := strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) })
	out := []rune(strings.Join(words, " "))
	if len(out) > maxReason {
		out = append(out[:maxReason-1], '…')
	}
	return string(out)
}

// operateError maps an operate call's error to a client message: ARTEX
// answers through apiError, artex-mcp's and the ARTEX client's own input
// checks verbatim (they name the bad argument), everything else (transport,
// decoding, a closed client) the generic message.
func operateError(err error) error {
	var e *artexapi.Error
	switch {
	case errors.As(err, &e), errors.Is(err, artexapi.ErrNotAllowed):
		return apiError(err)
	case errors.Is(err, artexapi.ErrClosed):
		return errARTEXFailed
	case errors.Is(err, artexapi.ErrFindingNotInTask), errors.Is(err, artexapi.ErrExchangeNotInTask):
		return errors.New(strings.TrimPrefix(err.Error(), "artexapi: "))
	case errors.Unwrap(err) != nil:
		return errARTEXFailed // wraps a transport or decoding error
	}
	msg, fromClient := strings.CutPrefix(err.Error(), "artexapi: ")
	if !fromClient {
		return err // artex-mcp's own input check
	}
	// The ARTEX client's argument checks name no route and are not a login
	// failure; anything else it says stays generic.
	if strings.Contains(msg, "/") || strings.HasPrefix(msg, "login") {
		return errARTEXFailed
	}
	return errors.New(msg)
}

// dbError turns a read-only database error into a client-safe message.
func dbError(err error, what string) error {
	if errors.Is(err, artexdb.ErrNotFound) {
		return fmt.Errorf("%s not found for this task", what)
	}
	return fmt.Errorf("the read-only database read failed (%s)", what)
}

func dbOutcome(err error) string {
	switch {
	case err == nil:
		return outOK
	case errors.Is(err, artexdb.ErrNotFound):
		return outNotFound
	default:
		return outError
	}
}

// extractJSONField returns a top-level field of a JSON object: a string value
// verbatim, any other value as compact JSON, or "" when absent or not an object.
func extractJSONField(raw []byte, key string) string {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	v, ok := m[key]
	if !ok {
		return ""
	}
	var str string
	if json.Unmarshal(v, &str) == nil {
		return str
	}
	return string(v)
}
