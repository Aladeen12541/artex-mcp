package validate

import (
	"strings"
	"testing"

	"artex-mcp/internal/oai"
)

func tools() []oai.Tool {
	return []oai.Tool{
		{Type: "function", Function: oai.ToolFunc{
			Name:        "Bash",
			Description: "run a command",
			Parameters: map[string]any{
				"type":                 "object",
				"required":             []any{"cmd"},
				"properties":           map[string]any{"cmd": map[string]any{"type": "string"}},
				"additionalProperties": false,
			},
		}},
		{Type: "function", Function: oai.ToolFunc{
			Name:       "NoSchema",
			Parameters: nil,
		}},
	}
}

func TestCheck(t *testing.T) {
	v := New()
	ts := tools()

	t.Run("valid", func(t *testing.T) {
		if err := v.Check(ts, []Call{{Name: "Bash", Arguments: `{"cmd":"ls"}`}}, false); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("unknown tool", func(t *testing.T) {
		err := v.Check(ts, []Call{{Name: "Nope", Arguments: `{}`}}, false)
		if err == nil || !strings.Contains(err.Error(), "not offered") {
			t.Fatalf("want not-offered error, got %v", err)
		}
		if !strings.Contains(err.Error(), "Bash") {
			t.Errorf("error should list offered tools: %v", err)
		}
	})
	t.Run("arguments not JSON", func(t *testing.T) {
		err := v.Check(ts, []Call{{Name: "Bash", Arguments: `not json`}}, false)
		if err == nil || !strings.Contains(err.Error(), "not valid JSON") {
			t.Fatalf("want JSON error, got %v", err)
		}
	})
	t.Run("arguments not object", func(t *testing.T) {
		err := v.Check(ts, []Call{{Name: "Bash", Arguments: `[1,2]`}}, false)
		if err == nil || !strings.Contains(err.Error(), "must be a JSON object") {
			t.Fatalf("want object error, got %v", err)
		}
	})
	t.Run("schema violation", func(t *testing.T) {
		err := v.Check(ts, []Call{{Name: "Bash", Arguments: `{"wrong":1}`}}, false)
		if err == nil || !strings.Contains(err.Error(), "schema") {
			t.Fatalf("want schema error, got %v", err)
		}
	})
	t.Run("force skips schema only", func(t *testing.T) {
		// force bypasses the schema check...
		if err := v.Check(ts, []Call{{Name: "Bash", Arguments: `{"wrong":1}`}}, true); err != nil {
			t.Fatalf("force should skip schema check: %v", err)
		}
		// ...but still enforces name and JSON-object.
		if err := v.Check(ts, []Call{{Name: "Nope", Arguments: `{}`}}, true); err == nil {
			t.Error("force must not skip the name check")
		}
		if err := v.Check(ts, []Call{{Name: "Bash", Arguments: `5`}}, true); err == nil {
			t.Error("force must not skip the JSON-object check")
		}
	})
	t.Run("no schema tool accepts any object", func(t *testing.T) {
		if err := v.Check(ts, []Call{{Name: "NoSchema", Arguments: `{"anything":true}`}}, false); err != nil {
			t.Fatalf("no-schema tool should accept any object: %v", err)
		}
	})
	t.Run("per-call index in error", func(t *testing.T) {
		err := v.Check(ts, []Call{
			{Name: "Bash", Arguments: `{"cmd":"ok"}`},
			{Name: "Bash", Arguments: `{"bad":1}`},
		}, false)
		if err == nil || !strings.Contains(err.Error(), "tool_calls[1]") {
			t.Fatalf("want tool_calls[1] in error, got %v", err)
		}
	})
}

func TestSchemaCache(t *testing.T) {
	v := New()
	ts := tools()
	for i := 0; i < 5; i++ {
		if err := v.Check(ts, []Call{{Name: "Bash", Arguments: `{"cmd":"ls"}`}}, false); err != nil {
			t.Fatal(err)
		}
	}
	if len(v.cache) != 1 {
		t.Errorf("schema cache size = %d, want 1", len(v.cache))
	}
}
