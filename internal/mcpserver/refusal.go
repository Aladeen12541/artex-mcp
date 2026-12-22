package mcpserver

import (
	"context"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"artex-mcp/internal/core"
)

// Outcome codes of a tools/call refused before any tool ran.
const (
	outInvalidArguments = "invalid_arguments"
	outUnknownTool      = "unknown_tool"
)

// unknownToolOp is the operation recorded for a call to an unknown tool: the
// name is the client's text, which may be anything, so it is not kept.
const unknownToolOp = "tools_call"

// callAudit is what the refusal audit learns of a call from the handlers.
type callAudit struct {
	entered bool   // a tool handler ran: it audits the call itself
	path    string // brain_reply's decoding: the argument at fault
}

type callAuditKey struct{}

// enter marks the call as one a tool handler runs and audits.
func enter(ctx context.Context) {
	if a, ok := ctx.Value(callAuditKey{}).(*callAudit); ok {
		a.entered = true
	}
}

// refuseAt names the argument at fault of a call refused before its tool ran.
func refuseAt(ctx context.Context, path string) {
	if a, ok := ctx.Value(callAuditKey{}).(*callAudit); ok {
		a.path = path
	}
}

// addTool registers a typed tool whose handler marks its calls as entered, so
// the refusal audit tells them from the calls the SDK refuses.
func addTool[In any](s *Server, srv *mcp.Server, t *mcp.Tool, h mcp.ToolHandlerFor[In, any]) {
	s.tools[t.Name] = true
	mcp.AddTool(srv, t, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		enter(ctx)
		return h(ctx, req, in)
	})
}

// auditRefusals records each tools/call refused before a tool handler ran:
// an unknown tool, which the SDK answers with a protocol error, or arguments
// that fail the tool's input schema, which the SDK (or brain_reply's own
// decoding) answers with an error result. The deny row names the principal,
// the tool, the category and the JSON pointer of the argument at fault. It
// never holds the error text or an argument value: either can carry a task
// credential.
func (s *Server) auditRefusals(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		call, ok := req.(*mcp.CallToolRequest)
		if !ok || call.Params == nil {
			return next(ctx, method, req)
		}
		audit := &callAudit{}
		res, err := next(context.WithValue(ctx, callAuditKey{}, audit), method, req)
		if audit.entered {
			return res, err
		}
		op, outcome, path := call.Params.Name, outInvalidArguments, audit.path
		switch r, isResult := res.(*mcp.CallToolResult); {
		case !s.tools[op]:
			op, outcome, path = unknownToolOp, outUnknownTool, ""
		case err == nil && !(isResult && r.IsError):
			return res, err // not refused
		case path == "" && isResult:
			path = schemaPath(resultText(r))
		}
		var pid string
		if call.Extra != nil && call.Extra.TokenInfo != nil {
			pid = call.Extra.TokenInfo.UserID
		}
		s.recordRefusal(ctx, pid, op, outcome, path)
		return res, err
	}
}

// refusalRecorder is a Recorder that also keeps the argument path of a
// refused call; internal/turnlog's Store is one.
type refusalRecorder interface {
	RecordRefusal(ctx context.Context, a core.ActionRecord, argPath string) error
}

func (s *Server) recordRefusal(ctx context.Context, pid, op, outcome, path string) {
	a := core.ActionRecord{TS: s.now().UTC(), PrincipalID: pid, Operation: op, Decision: decDeny, Outcome: outcome}
	ctx = context.WithoutCancel(ctx) // as in record
	var err error
	switch rec := s.deps.Recorder.(type) {
	case refusalRecorder:
		err = rec.RecordRefusal(ctx, a, path)
	case core.Recorder:
		err = rec.RecordAction(ctx, a)
	}
	if err != nil {
		s.log.Warn("the audit record of a refused call was not written", "op", op, "principal", pid, "err", err)
	}
}

func resultText(r *mcp.CallToolResult) string {
	if r == nil || len(r.Content) == 0 {
		return ""
	}
	if t, ok := r.Content[0].(*mcp.TextContent); ok {
		return t.Text
	}
	return ""
}

// argNameRE matches an argument name as the tools' schemas spell them, and
// indexRE an array index.
var (
	argNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	indexRE   = regexp.MustCompile(`^[0-9]{1,9}$`)
)

// schemaPath reads the JSON pointer of the argument at fault from the SDK's
// input validation error: `validating "arguments": validating root:
// validating /properties/x: …`. It reads only those locations, which come
// from the tool's schema, and stops at the first part that is not one: the
// rest can repeat the value. A path ends at an array, whose index the
// locations do not give, and is "" for an unexpected or missing argument.
func schemaPath(msg string) string {
	rest, ok := strings.CutPrefix(msg, `validating "arguments": validating root: `)
	if !ok {
		return ""
	}
	var path []string
	base := ""
	for {
		loc, after, ok := strings.Cut(rest, ": ")
		if !ok || !strings.HasPrefix(loc, "validating /") {
			break
		}
		loc = strings.TrimPrefix(loc, "validating ")
		rel, child := strings.CutPrefix(loc, base+"/")
		base, rest = loc, after
		if !child {
			continue // a $ref: another schema for the same argument
		}
		segs := strings.Split(rel, "/")
		for i := 0; i < len(segs); i++ {
			switch {
			case segs[i] == "properties" && i+1 < len(segs) && argNameRE.MatchString(segs[i+1]):
				path = append(path, segs[i+1])
				i++
			case (segs[i] == "anyOf" || segs[i] == "oneOf" || segs[i] == "allOf") && i+1 < len(segs):
				i++ // another schema for the same argument
			default: // an array item or another keyword: no name to add
				return pointer(path)
			}
		}
	}
	return pointer(path)
}

func pointer(segs []string) string {
	if len(segs) == 0 {
		return ""
	}
	return "/" + strings.Join(segs, "/")
}
