package mcpserver

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"artex-mcp/internal/core"
	"artex-mcp/internal/turnlog"
)

// canary stands for a task credential an agent put in the wrong argument.
const canary = "sk-canary-7d1e0c"

// refusedCalls are tools/call requests the SDK, or brain_reply's own
// decoding, refuses before a tool runs, with the action row each must leave.
var refusedCalls = []struct {
	tool    string
	args    map[string]any
	op, out string
	path    string
}{
	{"artex_task", map[string]any{"task": canary}, "artex_task", "invalid_arguments", "/task"},
	{"artex_task", map[string]any{"task": 1, "sections": []any{canary, 7}}, "artex_task", "invalid_arguments", "/sections"},
	{"artex_task", map[string]any{"task": 1, canary: 1}, "artex_task", "invalid_arguments", ""},
	{"artex_task", map[string]any{"session": canary}, "artex_task", "invalid_arguments", ""},
	{"brain_reply", map[string]any{"session": canary, "lease": canary, "tool_calls": []any{map[string]any{"name": 3}}}, "brain_reply", "invalid_arguments", "/tool_calls/0/name"},
	{"brain_reply", map[string]any{"session": canary, canary: true}, "brain_reply", "invalid_arguments", ""},
	{canary, map[string]any{"task": canary}, "tools_call", "unknown_tool", ""},
}

// Every refused call leaves a deny row with its category; calls a tool
// handles leave only the tool's own row.
func TestRefusedCallsAreAudited(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	for _, c := range refusedCalls {
		_, _ = a.Call(t.Context(), c.tool, c.args)
	}
	if res, err := a.Call(t.Context(), "artex_task", map[string]any{"task": 1}); err != nil || res.IsError {
		t.Fatalf("a valid call failed: %v %+v", err, res)
	}
	if _, err := a.Call(t.Context(), "artex_task", map[string]any{"task": 0}); err != nil {
		t.Fatal(err)
	}
	rig.rec.Lock()
	defer rig.rec.Unlock()
	var got []core.ActionRecord
	for _, r := range rig.rec.Actions {
		got = append(got, core.ActionRecord{PrincipalID: r.PrincipalID, Operation: r.Operation, Decision: r.Decision, Outcome: r.Outcome})
	}
	var want []core.ActionRecord
	for _, c := range refusedCalls {
		want = append(want, core.ActionRecord{PrincipalID: "p-codex", Operation: c.op, Decision: decDeny, Outcome: c.out})
	}
	want = append(want,
		core.ActionRecord{PrincipalID: "p-codex", Operation: "artex_task", Decision: decAllow, Outcome: outOK},
		core.ActionRecord{PrincipalID: "p-codex", Operation: "artex_task", Decision: decDeny, Outcome: outInvalid})
	if !slices.Equal(got, want) {
		t.Fatalf("actions\n got %+v\nwant %+v", got, want)
	}
}

// The turn log keeps each refusal's category and argument path, and no
// byte of the arguments: the canary is in none of its files.
func TestRefusalAuditNeverStoresValues(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "turnlog.db")
	store, err := turnlog.Open(context.Background(), path, turnlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const principal = "p_0123456789abcdef01234567"
	rig := newRigWith(t, func(d *Deps) { d.Recorder = store })
	rig.access.AddPrincipal(core.Principal{ID: principal, Label: "canary"}, "tok-canary")
	a := rig.connect(t, "tok-canary")
	for _, c := range refusedCalls {
		_, _ = a.Call(t.Context(), c.tool, c.args)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	files, _ := filepath.Glob(path + "*")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(canary)) {
			t.Fatalf("%s holds the canary", filepath.Base(f))
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT principal_id, operation_code, task_id, decision_code, outcome_code, arg_path FROM actions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct {
		p, op    string
		task     int64
		dec, out string
		path     string
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.p, &r.op, &r.task, &r.dec, &r.out, &r.path); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	var want []row
	for _, c := range refusedCalls {
		want = append(want, row{principal, c.op, 0, decDeny, c.out, c.path})
	}
	if !slices.Equal(got, want) {
		t.Fatalf("rows\n got %+v\nwant %+v", got, want)
	}
}

// schemaPath reads only the schema locations, never the message after them.
func TestSchemaPath(t *testing.T) {
	for msg, want := range map[string]string{
		`validating "arguments": validating root: validating /properties/task: type: x has type "string", want "integer"`:              "/task",
		`validating "arguments": validating root: validating /properties/a: validating /properties/a/properties/b: type: 1`:            "/a/b",
		`validating "arguments": validating root: validating /properties/s: validating /properties/s/items: type: 1`:                   "/s",
		`validating "arguments": validating root: validating /properties/a: validating /$defs/T: validating /$defs/T/properties/b: no`: "/a/b",
		`validating "arguments": validating root: validating /properties/a/anyOf/1: enum: 3`:                                           "/a",
		`validating "arguments": validating root: unexpected additional properties ["validating /properties/sk_secret: "]`:             "",
		`validating "arguments": validating root: validating /properties/q: pattern: "validating /properties/sk_secret: x"`:            "/q",
		`validating "arguments": validating root: validating /properties/Bad Name: type: 1`:                                            "",
		`validating "arguments": unmarshaling arguments: invalid character`:                                                            "",
		`json: cannot unmarshal "1e+30" into Go struct field mcpserver.artexActivityIn.limit of type int`:                              "",
	} {
		if got := schemaPath(msg); got != want {
			t.Errorf("schemaPath(%q) = %q, want %q", msg, got, want)
		}
	}
	for field, want := range map[string]string{"tool_calls.0.name": "/tool_calls/0/name", "text": "/text", "a.B c.d": "/a", "": ""} {
		if got := fieldPointer(field); got != want {
			t.Errorf("fieldPointer(%q) = %q, want %q", field, got, want)
		}
	}
}
