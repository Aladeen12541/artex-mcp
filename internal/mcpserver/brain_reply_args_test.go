package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"artex-mcp/internal/config"
	"artex-mcp/internal/core"
	"artex-mcp/internal/modelport"
	"artex-mcp/test/fakeagent"
)

// Regression (found by the artex-lab E2E suite): brain_reply's inferred input
// schema typed tool_calls[].arguments (json.RawMessage) as an array of bytes,
// so the SDK refused every tool call whose arguments were a JSON object
// before the handler ran. This drives the whole path with a real MCP client:
// ARTEX's request arrives on the model port, the agent answers with one call
// whose arguments are an object and one whose arguments are a string holding
// an object, and the bytes ARTEX reads back carry each call whole, with its
// own index and its arguments as a compact JSON string.
func TestBrainReplyArgumentsReachTheModelPort(t *testing.T) {
	var deps Deps
	rig := newRigWith(t, func(d *Deps) { deps = *d })
	mp := modelport.New(deps.Broker, deps.Resolver, rig.access, rig.rec, modelport.Options{
		ModelPortKey: "model-port-key",
		AgentRoles: map[core.Role]string{
			core.RoleGoals: "agent", core.RolePlanner: "agent", core.RoleWorker: "agent",
			core.RoleMainAgent: "agent", core.RoleCompactor: "upstream", core.RoleBtw: "upstream",
		},
		DefaultOnAbsent: core.AbsentWait,
		KeepAlive:       20 * time.Millisecond,
		AgentLabels:     func() []string { return []string{"codex"} },
	})
	port := httptest.NewServer(mp.Routes())
	t.Cleanup(port.Close)
	a := rig.connect(t, "tok-codex") // session access on task 1 (exploration 101)
	ctx := t.Context()
	const sess = "exp101-worker-i7"

	body, _ := json.Marshal(map[string]any{
		"model": "agent:codex", "stream": true,
		"messages": []map[string]any{{"role": "system", "content": "worker"}, {"role": "user", "content": "go"}},
		"tools": []map[string]any{
			{"type": "function", "function": map[string]any{"name": "Bash", "parameters": map[string]any{
				"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}, "required": []string{"command"}}}},
			{"type": "function", "function": map[string]any{"name": "record_fact", "parameters": map[string]any{"type": "object"}}},
		},
	})
	type answer struct {
		status int
		body   []byte
		err    error
	}
	got := make(chan answer, 1)
	go func() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, port.URL+"/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer model-port-key")
		req.Header.Set("X-Artex-Session", sess)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			got <- answer{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		got <- answer{status: resp.StatusCode, body: b, err: err}
	}()

	var lease string
	deadline := time.Now().Add(10 * time.Second)
	for lease == "" {
		if time.Now().After(deadline) {
			t.Fatal("the turn never became claimable")
		}
		res, err := a.Next(ctx, 1, 1)
		if err != nil || res.IsError {
			t.Fatalf("brain_next: %v %s", err, res.Describe())
		}
		for _, p := range fakeagent.ParseNext(res.Text) {
			if p.Session != sess {
				continue
			}
			c, err := a.Claim(ctx, sess)
			if err != nil || c.IsError {
				t.Fatalf("claim: %v %s", err, c.Describe())
			}
			lease, _ = fakeagent.ParseLease(c.Text)
		}
	}
	res, err := a.Call(ctx, "brain_reply", map[string]any{"session": sess, "lease": lease, "wait_s": 0, "tool_calls": []map[string]any{
		{"name": "Bash", "arguments": map[string]any{"command": "curl -sS http://10.0.0.1/"}},
		{"name": "record_fact", "arguments": "{ \"facts\": [ {\"summary\": \"s\"} ] }"},
	}})
	if err != nil || res.IsError {
		t.Fatalf("brain_reply with object and string arguments: %v %s", err, res.Describe())
	}

	var ans answer
	select {
	case ans = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("ARTEX's request did not finish")
	}
	if ans.err != nil || ans.status != http.StatusOK {
		t.Fatalf("model port: %v HTTP %d", ans.err, ans.status)
	}
	type fn struct {
		Name      *string `json:"name"`
		Arguments *string `json:"arguments"`
	}
	type call struct {
		Index    *int   `json:"index"`
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function fn     `json:"function"`
	}
	chunks := map[int][]call{}
	sc := bufio.NewScanner(bytes.NewReader(ans.body))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var c struct {
			Choices []struct {
				Delta struct {
					ToolCalls []call `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("SSE chunk is not JSON: %v", err)
		}
		for _, ch := range c.Choices {
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Index == nil {
					t.Fatalf("a tool-call delta has no index")
				}
				chunks[*tc.Index] = append(chunks[*tc.Index], tc)
			}
		}
	}
	want := []struct{ name, args string }{
		{"Bash", `{"command":"curl -sS http://10.0.0.1/"}`},
		{"record_fact", `{"facts":[{"summary":"s"}]}`},
	}
	if len(chunks) != len(want) {
		t.Fatalf("tool calls at %d indexes, want %d", len(chunks), len(want))
	}
	ids := map[string]bool{}
	for i, w := range want {
		cs := chunks[i]
		if len(cs) != 1 {
			t.Errorf("call %d arrives in %d chunks, want it whole in one", i, len(cs))
			continue
		}
		c := cs[0]
		if c.ID == "" || ids[c.ID] || c.Type != "function" || c.Function.Name == nil || *c.Function.Name != w.name {
			t.Errorf("call %d: id %q type %q name %v", i, c.ID, c.Type, c.Function.Name)
		}
		ids[c.ID] = true
		if c.Function.Arguments == nil || *c.Function.Arguments != w.args {
			t.Errorf("call %d arguments = %v, want the JSON string %s", i, c.Function.Arguments, w.args)
		}
	}
}

// Malformed brain_reply arguments get a tool error that names the field and
// the expected shape, and never repeats the value sent.
func TestBrainReplyRefusalsDoNotEchoValues(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	ctx := t.Context()
	const secret = "SECRET-VALUE-4711"
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"session": "s", "lease": "l", "tool_calls": []map[string]any{{"name": "Bash", "arguments": []any{secret}}}}, "tool_calls[0].arguments must be a JSON object, or a string holding one"},
		{map[string]any{"session": "s", "lease": "l", "tool_calls": []map[string]any{{"name": "Bash", "arguments": map[string]any{"a": 1}}, {"name": "Read", "arguments": secret}}}, "tool_calls[1].arguments must be a JSON object, or a string holding one"},
		{map[string]any{"session": "s", "lease": "l", "tool_calls": []map[string]any{{"name": "Bash", "arguments": "[\"" + secret + "\"]"}}}, "tool_calls[0].arguments must be a JSON object"},
		{map[string]any{"session": "s", "lease": "l", "tool_calls": []map[string]any{{"name": "Bash", "arguments": 4711}}}, "tool_calls[0].arguments must be a JSON object"},
		{map[string]any{"session": "s", "lease": "l", "tool_calls": []map[string]any{{"arguments": map[string]any{"x": secret}}}}, "tool_calls[0].name is required"},
		{map[string]any{"session": "s", "lease": "l", "tool_calls": []any{map[string]any{"name": "Bash"}, map[string]any{"name": 4711}}}, "tool_calls[1].name must be a string"},
		{map[string]any{"session": "s", "lease": "l", "tool_calls": []any{4711}}, "tool_calls[0] must be an object"},
		{map[string]any{"session": "s", "lease": "l", "tool_calls": map[string]any{"name": secret}}, "tool_calls must be an array"},
		{map[string]any{"session": []any{secret}, "lease": "l"}, "session must be a string"},
		{map[string]any{"session": "s", "lease": "l", "wait_s": secret}, "wait_s must be an integer"},
		{map[string]any{"session": "s", "lease": "l", "extra": secret}, `"extra" is not a brain_reply argument`},
		{map[string]any{"lease": "l"}, "session and lease are required"},
	}
	for i, c := range cases {
		res, err := a.Call(ctx, "brain_reply", c.args)
		if err != nil {
			t.Fatalf("case %d: transport error %v", i, err)
		}
		if !res.IsError || !strings.Contains(res.Text, c.want) {
			t.Errorf("case %d: %s, want an error containing %q", i, res.Describe(), c.want)
		}
		if strings.Contains(res.Text, secret) || strings.Contains(res.Text, "4711") {
			t.Errorf("case %d: the error repeats the value: %q", i, res.Text)
		}
	}
	// Well-formed arguments get past decoding: the error is about the session.
	res, err := a.Call(ctx, "brain_reply", map[string]any{"session": "exp101-worker-i9", "lease": "l",
		"tool_calls": []map[string]any{{"name": "Bash", "arguments": map[string]any{"command": "id"}}}})
	if err != nil || !res.IsError || !strings.Contains(res.Text, "unknown session") {
		t.Errorf("well-formed reply to an unknown session: %v %s", err, res.Describe())
	}
}

// decodeBrainReply names the same argument path on every Go version:
// encoding/json's error path holds an array index only from Go 1.27 on
// ("tool_calls.1.name" there, "tool_calls.name" before), so the index comes
// from decodeBrainReply itself.
func TestDecodeBrainReplyPaths(t *testing.T) {
	cases := []struct{ raw, path, msg string }{
		{`{"session":"s","lease":"l","tool_calls":[{"name":"a"},{"name":true}]}`, "/tool_calls/1/name", "brain_reply: tool_calls[1].name must be a string"},
		{`{"session":"s","lease":"l","tool_calls":[3]}`, "/tool_calls/0", "brain_reply: tool_calls[0] must be an object"},
		{`{"session":"s","lease":"l","tool_calls":{"name":"x"}}`, "/tool_calls", "brain_reply: tool_calls must be an array"},
		{`{"session":"s","lease":"l","tool_calls":[{"name":"a","bogus":1}]}`, "", `brain_reply: "bogus" is not a field of tool_calls[0]`},
		{`{"session":"s","lease":"l","tool_calls":[{"arguments":{}}]}`, "/tool_calls/0/name", "brain_reply: tool_calls[0].name is required"},
		{`{"session":5,"lease":"l"}`, "/session", "brain_reply: session must be a string"},
		{`{"session":"s","lease":"l","wait_s":"x"}`, "/wait_s", "brain_reply: wait_s must be an integer"},
		{`{"session":"s","lease":"l","bogus":1}`, "", `brain_reply: "bogus" is not a brain_reply argument`},
		{`[]`, "", "brain_reply: the arguments must be a JSON object"},
		{`{"session":"s"`, "", "brain_reply: the arguments are not valid JSON"},
		{``, "", "brain_reply: session and lease are required"},
	}
	for _, c := range cases {
		_, path, err := decodeBrainReply(json.RawMessage(c.raw))
		if path != c.path || err == nil || err.Error() != c.msg {
			t.Errorf("decodeBrainReply(%s) = %q, %v; want %q, %q", c.raw, path, err, c.path, c.msg)
		}
	}
	in, path, err := decodeBrainReply(json.RawMessage(`{"session":"s","lease":"l","tool_calls":[{"name":"a","arguments":{"k":1}},null]}`))
	if err == nil || path != "/tool_calls/1/name" {
		t.Errorf("a null tool call: %q, %v; want /tool_calls/1/name and an error", path, err)
	}
	in, path, err = decodeBrainReply(json.RawMessage(`{"session":"s","lease":"l","tool_calls":[{"name":"a","arguments":{"k":1}}]}`))
	if err != nil || path != "" || len(in.ToolCalls) != 1 || in.ToolCalls[0].Name != "a" || string(in.ToolCalls[0].Arguments) != `{"k":1}` {
		t.Errorf("well-formed reply: %+v %q %v", in, path, err)
	}
}

func TestCallArguments(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{``, `{}`, true},
		{`null`, `{}`, true},
		{`""`, `{}`, true},
		{`{"a":1}`, `{"a":1}`, true},
		{` { "a" : [ 1, 2 ] } `, `{"a":[1,2]}`, true},
		{`"{\"a\": 1}"`, `{"a":1}`, true},
		{`"  {\"b\":\"x y\"}  "`, `{"b":"x y"}`, true},
		{`[1,2]`, ``, false},
		{`42`, ``, false},
		{`true`, ``, false},
		{`"x"`, ``, false},
		{`"[1]"`, ``, false},
		{`"null"`, ``, false},
		{`"{\"a\":"`, ``, false},
	}
	for _, c := range cases {
		got, err := callArguments(3, json.RawMessage(c.in))
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("callArguments(%s) = %q, %v; want %q ok=%v", c.in, got, err, c.want, c.ok)
		}
		if err != nil && err.Error() != "tool_calls[3].arguments must be a JSON object, or a string holding one" {
			t.Errorf("callArguments(%s) error %q", c.in, err)
		}
	}
}

// The written-out schema stays in step with brainReplyIn and toolCallIn, and
// arguments is an object (listed first) or a string.
func TestBrainReplySchemaMatchesInput(t *testing.T) {
	type node struct {
		Type                 any             `json:"type"`
		Properties           map[string]node `json:"properties"`
		Items                *node           `json:"items"`
		Required             []string        `json:"required"`
		AdditionalProperties any             `json:"additionalProperties"`
	}
	var schema node
	if err := json.Unmarshal(brainReplySchema, &schema); err != nil {
		t.Fatal(err)
	}
	fieldsOf := func(rt reflect.Type) (fields, required []string) {
		for i := range rt.NumField() {
			name, opts, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
			fields = append(fields, name)
			if !strings.Contains(opts, "omitempty") {
				required = append(required, name)
			}
		}
		slices.Sort(fields)
		return fields, required
	}
	check := func(what string, n node, rt reflect.Type) {
		fields, required := fieldsOf(rt)
		if got := slices.Sorted(maps.Keys(n.Properties)); !slices.Equal(got, fields) {
			t.Errorf("%s properties %v, struct fields %v", what, got, fields)
		}
		if !slices.Equal(n.Required, required) {
			t.Errorf("%s required %v, want %v", what, n.Required, required)
		}
		if n.Type != "object" || n.AdditionalProperties != false {
			t.Errorf("%s must be an object without additional properties", what)
		}
	}
	check("brain_reply", schema, reflect.TypeFor[brainReplyIn]())
	items := schema.Properties["tool_calls"].Items
	if items == nil {
		t.Fatal("tool_calls has no items schema")
	}
	check("tool call", *items, reflect.TypeFor[toolCallIn]())
	args := items.Properties["arguments"]
	if fmt.Sprint(args.Type) != "[object string]" || args.AdditionalProperties != true {
		t.Errorf("arguments: type %v additionalProperties %v, want [object string] and true", args.Type, args.AdditionalProperties)
	}
}

// A guard over every tool a client sees: no input schema may describe a
// byte array (what inference makes of []byte and json.RawMessage), and every
// type must be a standard JSON Schema type. Optional tools are switched on.
func TestToolInputSchemasAreWellFormed(t *testing.T) {
	rig := newRigCfg(t, nil, func(c *config.Config) {
		c.Review.SQLEnabled = true
		c.Artex.TranscriptsDir = t.TempDir()
	})
	a := rig.connect(t, "tok-codex")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	schemas, err := a.ToolSchemas(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"brain_reply", "artex_task_create", "artex_sql", "artex_transcript"} {
		if _, ok := schemas[name]; !ok {
			t.Errorf("tools/list lacks %s", name)
		}
	}
	for name, raw := range schemas {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Errorf("%s: input schema is not JSON: %v", name, err)
			continue
		}
		for _, problem := range schemaProblems("", v) {
			t.Errorf("%s: %s", name, problem)
		}
	}
}

var jsonSchemaTypes = []string{"null", "boolean", "object", "array", "number", "string", "integer"}

// schemaProblems walks a JSON schema and reports byte-array shapes and
// non-standard types, by JSON pointer.
func schemaProblems(at string, v any) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	var out []string
	types := typeList(m["type"])
	for _, ty := range types {
		if !slices.Contains(jsonSchemaTypes, ty) {
			out = append(out, fmt.Sprintf("%s: type %q is not a JSON Schema type", orRoot(at), ty))
		}
	}
	if m["type"] != nil && len(types) == 0 {
		out = append(out, fmt.Sprintf("%s: type is neither a string nor a list of strings", orRoot(at)))
	}
	if slices.Contains(types, "array") {
		if it, ok := m["items"].(map[string]any); ok && slices.Contains(typeList(it["type"]), "integer") &&
			it["minimum"] == float64(0) && it["maximum"] == float64(255) {
			out = append(out, fmt.Sprintf("%s: a byte array (integer items 0..255), what inference makes of []byte or json.RawMessage", orRoot(at)))
		}
	}
	for _, key := range []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"} {
		if sub, ok := m[key].(map[string]any); ok {
			for k, s := range sub {
				out = append(out, schemaProblems(at+"/"+key+"/"+k, s)...)
			}
		}
	}
	for _, key := range []string{"items", "additionalProperties", "not", "if", "then", "else", "contains", "propertyNames", "unevaluatedItems", "unevaluatedProperties"} {
		out = append(out, schemaProblems(at+"/"+key, m[key])...)
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
		if list, ok := m[key].([]any); ok {
			for i, s := range list {
				out = append(out, schemaProblems(fmt.Sprintf("%s/%s/%d", at, key, i), s)...)
			}
		}
	}
	return out
}

func typeList(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func orRoot(at string) string {
	if at == "" {
		return "/"
	}
	return at
}

// The guard itself catches what inference produced for brain_reply before
// the fix, and passes the fixed schema.
func TestSchemaProblemsCatchesByteArrays(t *testing.T) {
	var before, after any
	_ = json.Unmarshal([]byte(`{"type":"object","properties":{"tool_calls":{"type":["null","array"],"items":{"type":"object","properties":{
		"arguments":{"type":["null","array"],"items":{"type":"integer","minimum":0,"maximum":255}}}}},"x":{"type":"str"}}}`), &before)
	if p := schemaProblems("", before); len(p) != 2 {
		t.Errorf("the pre-fix schema gives %d problems, want 2: %v", len(p), p)
	}
	_ = json.Unmarshal(brainReplySchema, &after)
	if p := schemaProblems("", after); len(p) != 0 {
		t.Errorf("the brain_reply schema has problems: %v", p)
	}
}
