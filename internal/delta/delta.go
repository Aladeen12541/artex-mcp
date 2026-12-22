// Package delta turns the growing message list ARTEX re-sends each turn into the
// small, plain-text view an agent needs: it hashes messages canonically, keeps a
// per-session chain of what has already been shown, recognises the echo of the
// agent's own previous reply, detects compaction/rewrite, and tracks separate
// system-prompt and tool-list changes (plan §6.4). View rendering and paging are
// in view.go.
package delta

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"artex-mcp/internal/oai"
)

// IndexedMessage is a message together with its absolute index in the request's
// Messages slice, so brain_read can page an individual message.
type IndexedMessage struct {
	Index int
	Msg   oai.Message
}

// Answer summarises the agent's previous reply so its echo can be recognised in
// the next request: by the call_ ids it carried, or (text-only) by position.
type Answer struct {
	ToolCallIDs []string
	TextOnly    bool
}

// Delta is the change between what the chain had shown and the current request.
type Delta struct {
	Rewritten     bool              // prefix mismatch: ARTEX compacted/rewrote history
	SystemChanged bool              // leading system prompt changed
	SystemDiff    string            // short description of the system change
	ToolsChanged  bool              // offered tool set changed
	ToolsAdded    []string          // tool names added
	ToolsRemoved  []string          // tool names removed
	NewMessages   []IndexedMessage  // messages to show this turn (echo already dropped)
	EchoDropped   bool              // the agent's own reply was recognised and dropped
	OlderCount    int               // messages already shown before NewMessages
	ToolNames     map[string]string // tool_call_id → tool name, for rendering tool results
}

// Chain records, per session, the canonical hashes of the messages already
// shown and the last system/tool state. The zero value is a fresh chain.
type Chain struct {
	hashes     []string
	systemHash string
	systemText string
	toolNames  []string
	started    bool
}

// Next computes the delta for req against the chain, advancing the chain to the
// current request. lastAnswer may be nil (first turn / no prior reply).
func (c *Chain) Next(req *oai.Request, lastAnswer *Answer) *Delta {
	sysText, msgs := SplitSystem(req)
	d := &Delta{ToolNames: toolNameByID(req)}

	// System prompt (hashed separately).
	sysHash := hashString(sysText)
	if c.started && sysHash != c.systemHash {
		d.SystemChanged = true
		d.SystemDiff = systemDiff(c.systemText, sysText)
	}
	c.systemHash = sysHash
	c.systemText = sysText

	// Tool list (hashed separately: names only).
	names := toolNames(req)
	if c.started {
		added, removed := diffNames(c.toolNames, names)
		if len(added) > 0 || len(removed) > 0 {
			d.ToolsChanged = true
			d.ToolsAdded = added
			d.ToolsRemoved = removed
		}
	}
	c.toolNames = names

	// Message chain.
	newHashes := make([]string, len(msgs))
	for i, m := range msgs {
		newHashes[i] = hashMessage(m.Msg)
	}

	if prefixMatch(c.hashes, newHashes) {
		remainder := msgs[len(c.hashes):]
		d.OlderCount = len(c.hashes)
		if len(remainder) > 0 && isEcho(remainder[0].Msg, lastAnswer) {
			d.EchoDropped = true
			remainder = remainder[1:]
		}
		d.NewMessages = remainder
	} else {
		d.Rewritten = true
		d.NewMessages = msgs
		d.OlderCount = 0
	}

	c.hashes = newHashes
	c.started = true
	return d
}

// SplitSystem separates the leading system message's text from the rest.
func SplitSystem(req *oai.Request) (system string, msgs []IndexedMessage) {
	for i, m := range req.Messages {
		if i == 0 && m.Role == "system" {
			system = m.ContentText()
			continue
		}
		msgs = append(msgs, IndexedMessage{Index: i, Msg: m})
	}
	return system, msgs
}

func prefixMatch(prefix, full []string) bool {
	if len(full) < len(prefix) {
		return false
	}
	for i := range prefix {
		if prefix[i] != full[i] {
			return false
		}
	}
	return true
}

// isEcho reports whether m is the echo of the agent's own previous reply.
func isEcho(m oai.Message, a *Answer) bool {
	if a == nil || m.Role != "assistant" {
		return false
	}
	if len(a.ToolCallIDs) > 0 {
		if len(m.ToolCalls) == 0 {
			return false
		}
		ours := make(map[string]bool, len(a.ToolCallIDs))
		for _, id := range a.ToolCallIDs {
			ours[id] = true
		}
		for _, tc := range m.ToolCalls {
			if !ours[tc.ID] {
				return false
			}
		}
		return true
	}
	// Text-only reply: the assistant message in this position is the echo.
	return len(m.ToolCalls) == 0
}

// hashMessage is the canonical message hash: role, content text, tool_call_id,
// and each tool call as (id, name, normalized-JSON args). reasoning_content is
// excluded (compaction may replace it), so an echoed rationale never breaks the
// chain.
func hashMessage(m oai.Message) string {
	h := sha256.New()
	io.WriteString(h, m.Role)
	h.Write([]byte{0})
	io.WriteString(h, m.ContentText())
	h.Write([]byte{0})
	io.WriteString(h, m.ToolCallID)
	h.Write([]byte{0})
	for _, tc := range m.ToolCalls {
		io.WriteString(h, tc.ID)
		h.Write([]byte{1})
		io.WriteString(h, tc.Function.Name)
		h.Write([]byte{1})
		io.WriteString(h, normalizeJSON(tc.Function.Arguments))
		h.Write([]byte{2})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// normalizeJSON re-serialises valid JSON with sorted object keys so semantically
// equal arguments hash equal; invalid JSON is returned trimmed, unchanged.
func normalizeJSON(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return s
	}
	return string(b)
}

func toolNames(req *oai.Request) []string {
	names := make([]string, 0, len(req.Tools))
	for _, t := range req.Tools {
		names = append(names, t.Function.Name)
	}
	sort.Strings(names)
	return names
}

func toolNameByID(req *oai.Request) map[string]string {
	m := map[string]string{}
	for _, msg := range req.Messages {
		if msg.Role != "assistant" {
			continue
		}
		for _, tc := range msg.ToolCalls {
			if tc.ID != "" {
				m[tc.ID] = tc.Function.Name
			}
		}
	}
	return m
}

func diffNames(old, cur []string) (added, removed []string) {
	oldSet := make(map[string]bool, len(old))
	for _, n := range old {
		oldSet[n] = true
	}
	curSet := make(map[string]bool, len(cur))
	for _, n := range cur {
		curSet[n] = true
	}
	for _, n := range cur {
		if !oldSet[n] {
			added = append(added, n)
		}
	}
	for _, n := range old {
		if !curSet[n] {
			removed = append(removed, n)
		}
	}
	return added, removed
}

func systemDiff(oldS, newS string) string {
	if oldS == newS {
		return "metadata changed (same text)"
	}
	ol := strings.Split(oldS, "\n")
	nl := strings.Split(newS, "\n")
	n := len(ol)
	if len(nl) < n {
		n = len(nl)
	}
	first := -1
	for i := 0; i < n; i++ {
		if ol[i] != nl[i] {
			first = i
			break
		}
	}
	if first < 0 {
		first = n
	}
	return fmt.Sprintf("first change at line %d; was %d lines/%d chars, now %d lines/%d chars",
		first+1, len(ol), len(oldS), len(nl), len(newS))
}
