package oai

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// newID returns a chatcmpl-<hex> id for a completion.
func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "chatcmpl-" + hex.EncodeToString(b[:])
}

// chunk is one streamed chat.completion.chunk object.
type chunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []chunkChoice `json:"choices"`
	Usage   *Usage        `json:"usage,omitempty"`
}

type chunkChoice struct {
	Index        int        `json:"index"`
	Delta        chunkDelta `json:"delta"`
	FinishReason *string    `json:"finish_reason"`
}

type chunkDelta struct {
	Role             string        `json:"role,omitempty"`
	Content          string        `json:"content,omitempty"`
	ReasoningContent string        `json:"reasoning_content,omitempty"`
	ToolCalls        []outToolCall `json:"tool_calls,omitempty"`
}

type outToolCall struct {
	Index    int     `json:"index"`
	ID       string  `json:"id"`
	Type     string  `json:"type"`
	Function outFunc `json:"function"`
}

type outFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// StreamWriter emits the streaming response in the exact order Norma requires:
// reasoning deltas, content deltas, one whole chunk per tool call (distinct
// index), a finish chunk, a usage chunk, then data: [DONE].
type StreamWriter struct {
	w        io.Writer
	flush    func()
	model    string
	id       string
	created  int64
	roleSent bool
}

// NewStreamWriter builds a StreamWriter over w, flushing after every frame when
// w is an http.Flusher.
func NewStreamWriter(w io.Writer, model string) *StreamWriter {
	s := &StreamWriter{w: w, model: model, id: newID(), created: time.Now().Unix()}
	if f, ok := w.(http.Flusher); ok {
		s.flush = f.Flush
	}
	return s
}

func (s *StreamWriter) emit(c chunk) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", b); err != nil {
		return err
	}
	if s.flush != nil {
		s.flush()
	}
	return nil
}

func (s *StreamWriter) base(d chunkDelta) chunk {
	return chunk{
		ID:      s.id,
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []chunkChoice{{Index: 0, Delta: d}},
	}
}

func (s *StreamWriter) withRole(d *chunkDelta) {
	if !s.roleSent {
		d.Role = "assistant"
		s.roleSent = true
	}
}

// Reasoning emits a reasoning_content delta (the agent's rationale), which ARTEX
// shows as a thinking row.
func (s *StreamWriter) Reasoning(text string) error {
	if text == "" {
		return nil
	}
	d := chunkDelta{ReasoningContent: text}
	s.withRole(&d)
	return s.emit(s.base(d))
}

// Content emits a content delta.
func (s *StreamWriter) Content(text string) error {
	if text == "" {
		return nil
	}
	d := chunkDelta{Content: text}
	s.withRole(&d)
	return s.emit(s.base(d))
}

// ToolCall emits one whole tool call as a single chunk. Call it once per tool
// call, in order, with distinct indices 0..n-1.
func (s *StreamWriter) ToolCall(index int, id, name, arguments string) error {
	d := chunkDelta{ToolCalls: []outToolCall{{
		Index:    index,
		ID:       id,
		Type:     "function",
		Function: outFunc{Name: name, Arguments: arguments},
	}}}
	s.withRole(&d)
	return s.emit(s.base(d))
}

// Finish emits the finish_reason chunk. reason is an OpenAI finish reason
// ("tool_calls" or "stop").
func (s *StreamWriter) Finish(reason string) error {
	c := s.base(chunkDelta{})
	c.Choices[0].FinishReason = &reason
	return s.emit(c)
}

// UsageChunk emits the usage frame {"choices":[],"usage":{…}}.
func (s *StreamWriter) UsageChunk(u Usage) error {
	return s.emit(chunk{
		ID:      s.id,
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []chunkChoice{},
		Usage:   &u,
	})
}

// Done writes the terminal data: [DONE] line.
func (s *StreamWriter) Done() error {
	if _, err := io.WriteString(s.w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	if s.flush != nil {
		s.flush()
	}
	return nil
}

// KeepAlive writes an SSE comment line, which Norma's scanner ignores.
func (s *StreamWriter) KeepAlive() error {
	if _, err := io.WriteString(s.w, ": keep-alive\n\n"); err != nil {
		return err
	}
	if s.flush != nil {
		s.flush()
	}
	return nil
}

// CompletionMessage is the assistant message of a non-streaming completion.
type CompletionMessage struct {
	Role             string        `json:"role"`
	Content          string        `json:"content"`
	ReasoningContent string        `json:"reasoning_content,omitempty"`
	ToolCalls        []outToolCall `json:"tool_calls,omitempty"`
}

type completionResp struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []completionChoice `json:"choices"`
	Usage   *Usage             `json:"usage,omitempty"`
}

type completionChoice struct {
	Index        int               `json:"index"`
	Message      CompletionMessage `json:"message"`
	FinishReason string            `json:"finish_reason"`
}

// ReplyToolCall is one tool call to render, with its assigned id.
type ReplyToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// WriteCompletion writes a complete non-streaming JSON completion body.
func WriteCompletion(w io.Writer, model, text, reasoning string, calls []ReplyToolCall, finish string, u Usage) error {
	msg := CompletionMessage{Role: "assistant", Content: text, ReasoningContent: reasoning}
	for i, c := range calls {
		msg.ToolCalls = append(msg.ToolCalls, outToolCall{
			Index:    i,
			ID:       c.ID,
			Type:     "function",
			Function: outFunc{Name: c.Name, Arguments: c.Arguments},
		})
	}
	resp := completionResp{
		ID:      newID(),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []completionChoice{{Index: 0, Message: msg, FinishReason: finish}},
		Usage:   &u,
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// WriteJSONKeepAlive writes a single space, a valid no-op prefix for a JSON body
// that Norma's json.Unmarshal tolerates before the object.
func WriteJSONKeepAlive(w io.Writer) error {
	_, err := io.WriteString(w, " ")
	if err == nil {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	return err
}

// CopyUsageFromSSE reads an SSE stream from src, writes every frame unchanged to
// dst (flushing via flush when non-nil), and returns the usage object from the
// usage frame if present. It never logs bodies.
func CopyUsageFromSSE(dst io.Writer, flush func(), src io.Reader) (Usage, bool, error) {
	br := bufio.NewReaderSize(src, 64*1024)
	var usage Usage
	var haveUsage bool
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			if _, werr := io.WriteString(dst, line); werr != nil {
				return usage, haveUsage, werr
			}
			if flush != nil {
				flush()
			}
			if data, ok := sseData(line); ok {
				if u, ok := ParseUsage(data); ok {
					usage = u
					haveUsage = true
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return usage, haveUsage, nil
			}
			return usage, haveUsage, err
		}
	}
}

// sseData returns the JSON payload of a `data:` SSE line (without the prefix),
// or ok=false for comments, blank lines and [DONE].
func sseData(line string) (data []byte, ok bool) {
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "data:") {
		return nil, false
	}
	d := strings.TrimSpace(line[len("data:"):])
	if d == "" || d == "[DONE]" {
		return nil, false
	}
	return []byte(d), true
}
