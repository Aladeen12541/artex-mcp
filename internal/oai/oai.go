// Package oai holds the OpenAI Chat Completions wire types the model port
// exchanges with Norma (ARTEX's LLM client), a lenient request decoder that
// keeps the raw bytes for passthrough, and the SSE / JSON response writers that
// satisfy Norma's parser byte-for-byte (see norma/llm/openai.go, accumulate.go,
// sse.go). The writers are in stream.go.
package oai

import (
	"encoding/json"
	"strings"
)

// Request is a decoded /v1/chat/completions request. Decoding is lenient:
// unknown fields are ignored but the raw bytes are retained so the upstream
// passthrough can forward the body unchanged (only rewriting model).
type Request struct {
	raw      []byte
	Model    string
	Messages []Message
	Tools    []Tool
	Stream   bool
}

// Raw returns the exact bytes the request was decoded from.
func (r *Request) Raw() []byte { return r.raw }

// DecodeRequest parses b leniently and keeps a copy of the raw bytes.
func DecodeRequest(b []byte) (*Request, error) {
	var w struct {
		Model    string    `json:"model"`
		Messages []Message `json:"messages"`
		Tools    []Tool    `json:"tools"`
		Stream   bool      `json:"stream"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return nil, err
	}
	return &Request{
		raw:      append([]byte(nil), b...),
		Model:    w.Model,
		Messages: w.Messages,
		Tools:    w.Tools,
		Stream:   w.Stream,
	}, nil
}

// Message is one chat message. Content is kept raw because ARTEX normally sends
// a string but an OpenAI-compatible merge may send an array of parts; use
// ContentText to flatten either shape.
type Message struct {
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content,omitempty"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID       string          `json:"tool_call_id,omitempty"`
}

// ContentText flattens Content to a string: a JSON string verbatim, an array of
// {type,text} parts concatenated, anything else its raw JSON.
func (m Message) ContentText() string {
	if len(m.Content) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(m.Content, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(m.Content, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return string(m.Content)
}

// ToolCall is an assistant tool call (request side) or a streamed tool-call
// chunk (response side). Index matches Norma's oaToolCall index.
type ToolCall struct {
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Index    int          `json:"index,omitempty"`
	Function ToolCallFunc `json:"function"`
}

// ToolCallFunc is the function name and raw JSON-string arguments of a tool call.
type ToolCallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool is a function tool as ARTEX offers it in a request.
type Tool struct {
	Type     string   `json:"type"`
	Function ToolFunc `json:"function"`
}

// ToolFunc is the name, description and JSON-schema parameters of a tool.
type ToolFunc struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// Usage is OpenAI token accounting. Norma reads prompt_tokens,
// completion_tokens and prompt_tokens_details.cached_tokens.
type Usage struct {
	PromptTokens        int                  `json:"prompt_tokens"`
	CompletionTokens    int                  `json:"completion_tokens"`
	TotalTokens         int                  `json:"total_tokens,omitempty"`
	PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
}

// PromptTokensDetails carries the cached-prompt-token count.
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// EstimateTokens approximates a token count as ceil(bytes / 3.5) = ceil(2n/7),
// the estimator plan §6.7 specifies for agent turns.
func EstimateTokens(bytes int) int {
	if bytes <= 0 {
		return 0
	}
	return (2*bytes + 6) / 7
}

// ParseUsage extracts a usage object from a streamed usage frame's data or from
// a non-streaming completion body. ok is false when no usage object is present.
func ParseUsage(data []byte) (Usage, bool) {
	var f struct {
		Usage *Usage `json:"usage"`
	}
	if err := json.Unmarshal(data, &f); err != nil || f.Usage == nil {
		return Usage{}, false
	}
	return *f.Usage, true
}
