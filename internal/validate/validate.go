// Package validate checks an agent's brain_reply tool calls against the tools
// ARTEX offered in that same request (plan §6.5): the name must be offered, the
// arguments must be a JSON object, and the arguments must satisfy the tool's
// JSON-schema parameters. Schemas are compiled once per schema hash and cached.
// force skips only the schema check.
package validate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"artex-mcp/internal/oai"
)

// Call is one tool call to validate.
type Call struct {
	Name      string
	Arguments string
}

// Validator validates tool calls and caches compiled schemas.
type Validator struct {
	mu    sync.Mutex
	cache map[string]*jsonschema.Schema // schema hash → compiled schema
}

// New returns a Validator with an empty cache.
func New() *Validator {
	return &Validator{cache: make(map[string]*jsonschema.Schema)}
}

// Check validates every call against tools. It returns the first failure as a
// precise, per-call error and nil when all calls pass. force skips the schema
// check (step 3) only; the name and JSON-object checks always run.
func (v *Validator) Check(tools []oai.Tool, calls []Call, force bool) error {
	byName := make(map[string]oai.Tool, len(tools))
	for _, t := range tools {
		byName[t.Function.Name] = t
	}
	for i, c := range calls {
		t, ok := byName[c.Name]
		if !ok {
			return fmt.Errorf("tool_calls[%d] %q was not offered this turn; offered: %s",
				i, c.Name, offeredNames(tools))
		}
		var inst any
		dec := json.NewDecoder(bytes.NewReader([]byte(c.Arguments)))
		dec.UseNumber()
		if err := dec.Decode(&inst); err != nil {
			return fmt.Errorf("tool_calls[%d] %q: arguments are not valid JSON: %v", i, c.Name, err)
		}
		if _, ok := inst.(map[string]any); !ok {
			return fmt.Errorf("tool_calls[%d] %q: arguments must be a JSON object", i, c.Name)
		}
		if force {
			continue
		}
		sch, err := v.schemaFor(t.Function.Parameters)
		if err != nil {
			return fmt.Errorf("tool_calls[%d] %q: cannot compile tool schema: %v", i, c.Name, err)
		}
		if sch == nil {
			continue // tool declares no parameters schema
		}
		if err := sch.Validate(inst); err != nil {
			return fmt.Errorf("tool_calls[%d] %q: %s", i, c.Name, schemaMsg(err))
		}
	}
	return nil
}

// schemaFor compiles (and caches) the JSON schema for a tool's parameters.
// A nil or empty parameters map returns (nil, nil): no schema to validate.
func (v *Validator) schemaFor(params map[string]any) (*jsonschema.Schema, error) {
	if len(params) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	key := hex.EncodeToString(sum[:])

	v.mu.Lock()
	defer v.mu.Unlock()
	if sch, ok := v.cache[key]; ok {
		return sch, nil
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	const url = "mem://schema.json"
	if err := c.AddResource(url, doc); err != nil {
		return nil, err
	}
	sch, err := c.Compile(url)
	if err != nil {
		return nil, err
	}
	v.cache[key] = sch
	return sch, nil
}

func offeredNames(tools []oai.Tool) string {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Function.Name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "(none)"
	}
	return strings.Join(names, ", ")
}

// schemaMsg condenses a jsonschema validation error (whose Error() is multi-line
// and includes the schema URL and every failing keyword with instance paths) to
// a single concise line.
func schemaMsg(err error) string {
	msg := err.Error()
	// Drop the leading "jsonschema validation failed with 'mem://schema.json#…'"
	// banner line; keep the specific keyword failures that follow.
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[i+1:]
	}
	msg = strings.ReplaceAll(msg, "\n", "; ")
	msg = strings.Join(strings.Fields(msg), " ")
	const max = 300
	if len(msg) > max {
		msg = msg[:max] + "…"
	}
	if msg == "" {
		msg = err.Error()
	}
	return "arguments do not match schema: " + msg
}
