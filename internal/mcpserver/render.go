package mcpserver

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// text returns a successful one-TextContent result, capped to the view limit.
// Out is any, so the SDK adds no structured content or output schema.
func (s *Server) text(str string) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: s.cap(str)}},
	}, nil, nil
}

// textf is text with formatting.
func (s *Server) textf(format string, args ...any) (*mcp.CallToolResult, any, error) {
	return s.text(fmt.Sprintf(format, args...))
}

// fail returns a tool-level error (the SDK sets IsError and packs the message).
// User mistakes become tool errors naming the next step (plan decision 2).
func fail(err error) (*mcp.CallToolResult, any, error) {
	return nil, nil, err
}

func errf(format string, args ...any) error { return fmt.Errorf(format, args...) }

// cap trims a result to the configured character budget at a line boundary
// and marks the cut so the agent knows to narrow its query.
//
// A paged result ends with paging lines (isPaging) that continue after its
// last row. Paged tools fit their rows first (fitRows), so those lines name
// the last row delivered and the cap leaves the result alone. A paged result
// that is still too long keeps its paging lines whole, and its longest lines
// are shortened so that every row stays: the paging lines would skip a row
// the cap dropped. Only when short lines do not fit either are lines left
// out, and the notice says so.
func (s *Server) cap(str string) string {
	limit := s.viewCap()
	if len(str) <= limit {
		return str
	}
	lines := strings.Split(str, "\n")
	k := len(lines)
	for k > 0 && isPaging(lines[k-1]) {
		k--
	}
	if k == len(lines) || k == 0 {
		notice := fmt.Sprintf("… (output capped at %d characters; narrow the query)", limit)
		cut := prefix(str, limit-len(notice)-1)
		if i := strings.LastIndexByte(cut, '\n'); i > len(cut)/2 {
			cut = cut[:i]
		}
		return cut + "\n" + notice
	}
	body, paging := lines[:k], strings.Join(lines[k:], "\n")
	notice := fmt.Sprintf("… (output capped at %d characters: long lines were shortened, and every row is shown)", limit)
	if short, ok := shorten(body, limit-len(notice)-len(paging)-2); ok {
		return strings.Join(append(short, notice, paging), "\n")
	}
	notice = "… (output capped at %d characters: %d line(s) were left out here, and the paging lines below continue after them; narrow the query)"
	budget := limit - len(fmt.Sprintf(notice, limit, len(body))) - len(paging) - 2
	kept, size := 0, 0
	for kept < len(body) && size+len(body[kept])+1 <= budget+1 { // +1: the last line needs no newline
		size += len(body[kept]) + 1
		kept++
	}
	return strings.Join(append(body[:kept:kept], fmt.Sprintf(notice, limit, len(body)-kept), paging), "\n")
}

// isPaging reports whether line says how to continue a paged result: the
// cursor of artex_events, or a "more:" line with the next pointer or the
// count of rows not shown.
func isPaging(line string) bool {
	return strings.HasPrefix(line, "cursor: ") || strings.HasPrefix(line, "more: ")
}

// fitRows renders a paged result within limit characters, the rule for every
// tool that pages or counts rows: render(n) is the result with n of its total
// rows, and its paging lines continue after the last row it delivers, so a
// row held back is never skipped. fitRows returns the rendering with the
// most rows that fits, or render(0) when none does (the cap then shortens it).
func fitRows(limit, total int, render func(n int) string) string {
	out := render(total)
	if len(out) <= limit || total == 0 {
		return out
	}
	lo, hi := 0, total-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if len(render(mid)) <= limit {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return render(lo)
}

// fitList renders one page of a list that has no paging: the rows that fit
// the view limit, a head that counts them against the total, and a more line
// that counts the rows not shown and says how to narrow the list.
func fitList(limit int, rows []string, total int, head, more string) string {
	total = max(total, len(rows))
	return fitRows(limit, len(rows), func(n int) string {
		var l lines
		l.add("%d of %d %s", n, total, head)
		for _, r := range rows[:n] {
			l.add("%s", r)
		}
		if total > n {
			l.add("more: %d %s", total-n, more)
		}
		return l.String()
	})
}

// minLine is the shortest a line is cut to when the cap shortens lines.
const minLine = 40

// shorten clips the lines longer than one width, the widest at which all of
// them fit budget characters with their newlines, ending each clipped line
// with "…". It reports false when clipping to minLine does not fit.
func shorten(lines []string, budget int) ([]string, bool) {
	size := func(w int) int {
		n := len(lines) - 1
		for _, l := range lines {
			n += min(len(l), w)
		}
		return n
	}
	if size(minLine) > budget {
		return nil, false
	}
	lo, hi := minLine, minLine
	for _, l := range lines {
		hi = max(hi, len(l))
	}
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if size(mid) <= budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		if len(l) > lo {
			l = prefix(l, lo-len("…")) + "…"
		}
		out[i] = l
	}
	return out, true
}

// prefix returns the longest prefix of str of at most n bytes that does not
// split a character.
func prefix(str string, n int) string {
	if n >= len(str) {
		return str
	}
	n = max(n, 0)
	for n > 0 && !utf8.RuneStart(str[n]) {
		n--
	}
	return str[:n]
}

// prettyJSON renders raw JSON indented; on failure it returns the raw text.
func prettyJSON(raw []byte) string {
	var buf strings.Builder
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return string(raw)
	}
	return strings.TrimRight(buf.String(), "\n")
}

// line writes "key: value" style sections compactly.
type lines struct{ b strings.Builder }

func (l *lines) add(format string, args ...any) {
	fmt.Fprintf(&l.b, format, args...)
	l.b.WriteByte('\n')
}

func (l *lines) String() string { return strings.TrimRight(l.b.String(), "\n") }
