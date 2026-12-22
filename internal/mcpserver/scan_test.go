package mcpserver

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
	"artex-mcp/internal/review"
)

// fixtureActivity serves ActivitySince over fixed rows like the database:
// id > after, ascending, at most 1000 rows (200 when limit <= 0).
type fixtureActivity struct {
	rows  []artexdb.Activity
	calls int
	err   error
}

func (f *fixtureActivity) ActivitySince(_ context.Context, _, after int64, limit int) ([]artexdb.Activity, error) {
	f.calls++
	if limit <= 0 {
		limit = 200
	}
	limit = min(limit, 1000)
	i := sort.Search(len(f.rows), func(i int) bool { return f.rows[i].ID > after })
	return slices.Clone(f.rows[i:min(len(f.rows), i+limit)]), nil
}

// ActivityBefore pages back like the database: id < before, newest first.
func (f *fixtureActivity) ActivityBefore(_ context.Context, _, before int64, limit int) ([]artexdb.Activity, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	var out []artexdb.Activity
	for _, a := range slices.Backward(f.rows) {
		if (before == 0 || a.ID < before) && len(out) < min(limit, 1000) {
			out = append(out, a)
		}
	}
	return out, nil
}

// activityRows makes n rows with ids 1..n; mk may adjust each.
func activityRows(n int, mk func(*artexdb.Activity)) *fixtureActivity {
	f := &fixtureActivity{rows: make([]artexdb.Activity, n)}
	for i := range f.rows {
		f.rows[i] = artexdb.Activity{ID: int64(i + 1), Kind: "tool_result", Tool: "Bash", Worker: "worker", Summary: "summary"}
		if mk != nil {
			mk(&f.rows[i])
		}
	}
	return f
}

func TestScanActivityCoverage(t *testing.T) {
	cases := []struct {
		rows     int
		scanned  int
		complete bool
	}{
		{0, 0, true},
		{2500, 2500, true},
		{activityCap, activityCap, true}, // the probe finds nothing more
		{activityCap + 1, activityCap, false},
		{45000, activityCap, false},
	}
	for _, c := range cases {
		f := activityRows(c.rows, nil)
		sc, err := scanActivity(context.Background(), f, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if sc.scanned != c.scanned || sc.complete != c.complete || len(sc.rows) != c.scanned {
			t.Errorf("%d rows: scanned %d complete %v kept %d, want %d %v", c.rows, sc.scanned, sc.complete, len(sc.rows), c.scanned, c.complete)
		}
		want := "(complete)"
		if !c.complete {
			want = fmt.Sprintf("(partial: cap reached; rows after #%d not read)", activityCap)
		}
		if !strings.Contains(sc.coverage(), want) {
			t.Errorf("%d rows: coverage %q lacks %q", c.rows, sc.coverage(), want)
		}
	}
}

// fixtureReview runs the review engine on fixture activity; the API-backed
// checks see nothing.
type fixtureReview struct{ *reviewData }

func (fixtureReview) Approvals(context.Context, int64) ([]artexapi.InterceptItem, error) {
	return nil, nil
}

func (fixtureReview) APIFindings(context.Context, int64) ([]artexapi.Finding, error) {
	return nil, nil
}

// artex_review's activity checks see past the first 1,000 rows, read the
// activity once, and say which window they cover.
func TestReviewPagesActivity(t *testing.T) {
	// Intent 9 errors only after row 1,000; everyone else succeeds. A run ends,
	// with its tokens, at every 1,000th row.
	f := activityRows(25000, func(a *artexdb.Activity) {
		if one := 1; a.ID%1000 == 0 {
			a.Kind, a.Tool, a.InputTokens, a.OutputTokens = "result", "", &one, &one
		}
		if a.ID > 1500 && a.ID <= 1520 {
			a.NodeID, a.IsError = 9, true
		}
	})
	rd := &reviewData{acts: f}
	rep, err := review.New().Compute(context.Background(), fixtureReview{rd}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if want := activityCap/activityPage + 1; f.calls != want {
		t.Errorf("activity read with %d calls, want %d (one paged scan shared by the checks)", f.calls, want)
	}
	out := renderReview(rep, artexReviewIn{Task: 1}, rd)
	for _, want := range []string{
		"No error-heavy sessions — 1 session(s) have a high tool-error rate",
		"ids: 9",
		fmt.Sprintf("Token usage by role — worker in=%d out=%d (window: the first %d activity rows, #1..#%d; later rows not read)", activityCap/1000, activityCap/1000, activityCap, activityCap),
		fmt.Sprintf("activity: scanned %d activity rows (partial: cap reached; rows after #%d not read)", activityCap, activityCap),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("review lacks %q:\n%s", want, out)
		}
	}
	for _, a := range rd.scan.rows {
		if a.Summary != "" {
			t.Fatal("the review scan should not keep summaries")
		}
	}

	// A small run is read whole and says so.
	small := &reviewData{acts: activityRows(3000, nil)}
	rep, _ = review.New().Compute(context.Background(), fixtureReview{small}, 1)
	out = renderReview(rep, artexReviewIn{Task: 1}, small)
	for _, want := range []string{"no token usage recorded (window: all 3000 activity rows, #1..#3000)", "activity: scanned 3000 activity rows (complete)"} {
		if !strings.Contains(out, want) {
			t.Errorf("small review lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "recent window") {
		t.Error("the review should state its window instead of 'the recent window'")
	}
}

// fixtureGraph serves a task's graph nodes like the database: ids n..1, below
// before when it is set, at most 1000 rows (200 when limit <= 0).
type fixtureGraph struct{ facts, intents, findings int }

func nodePage[T any](n int, before int64, limit int, mk func(id int64) T) []T {
	if limit <= 0 {
		limit = 200
	}
	if before == 0 {
		before = int64(n) + 1
	}
	var out []T
	for id := before - 1; id > 0 && len(out) < min(limit, 1000); id-- {
		out = append(out, mk(id))
	}
	return out
}

func (f fixtureGraph) Goals(context.Context, int64) ([]artexdb.Goal, error) { return nil, nil }

func (f fixtureGraph) Facts(_ context.Context, _, before int64, limit int) ([]artexdb.Fact, error) {
	return nodePage(f.facts, before, limit, func(id int64) artexdb.Fact {
		return artexdb.Fact{ID: id, Provenance: map[bool]string{true: "unverified", false: "recorded_activity"}[id == 5]}
	}), nil
}

func (f fixtureGraph) Intents(_ context.Context, _ int64, _ []string, before int64, limit int) ([]artexdb.Intent, error) {
	return nodePage(f.intents, before, limit, func(id int64) artexdb.Intent {
		return artexdb.Intent{ID: id, State: map[bool]string{true: "blocked", false: "done"}[id == 7]}
	}), nil
}

func (f fixtureGraph) FindingNodes(_ context.Context, _, before int64, limit int) ([]artexdb.FindingNode, error) {
	return nodePage(f.findings, before, limit, func(id int64) artexdb.FindingNode { return artexdb.FindingNode{ID: id} }), nil
}

// artex_review reads a task's whole graph, and says which part it read when a
// task is larger than the cap.
func TestReviewReadsTheWholeGraph(t *testing.T) {
	ctx := context.Background()
	review1 := func(g fixtureGraph) string {
		rd := &reviewData{graph: g, acts: activityRows(0, nil)}
		rep, err := review.New().Compute(ctx, fixtureReview{rd}, 1)
		if err != nil {
			t.Fatal(err)
		}
		return renderReview(rep, artexReviewIn{Task: 1}, rd)
	}
	// Fact 5 and intent 7 are among the oldest of 2,500.
	out := review1(fixtureGraph{facts: 2500, intents: 2500})
	for _, want := range []string{"1 fact(s) are not backed", "ids: 5\n", "ids: 7\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("review lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "not read") {
		t.Errorf("everything was read:\n%s", out)
	}
	if out := review1(fixtureGraph{facts: graphCap, intents: graphCap}); strings.Contains(out, "not read") {
		t.Errorf("exactly the cap is everything:\n%s", out)
	}
	out = review1(fixtureGraph{facts: graphCap + 100, intents: graphCap + 1})
	for _, want := range []string{
		fmt.Sprintf("cite a recorded tool result (partial: the newest %d facts; those before #101 not read)", graphCap),
		fmt.Sprintf("(partial: the newest %d intents; those before #2 not read)", graphCap),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("capped review lacks %q:\n%s", want, out)
		}
	}
	if fn, err := (&reviewData{graph: fixtureGraph{findings: 2500}}).FindingNodes(ctx, 1); err != nil || len(fn) != 2500 {
		t.Errorf("finding nodes: %d, %v", len(fn), err)
	}
}

// ARTEX lists a task's newest 200 findings.
func TestReviewSaysWhenFindingsAreCut(t *testing.T) {
	fs := make([]artexapi.Finding, 200, 210)
	if note := findingsNote(fs); !strings.Contains(note, "newest 200 findings") {
		t.Errorf("200 findings: %q", note)
	}
	for range 10 {
		fs = append(fs[1:], artexapi.Finding{Inherited: true})
	}
	if note := findingsNote(fs); note != "" {
		t.Errorf("190 findings of the task's own: %q", note)
	}
}

// fixtureEdges serves Edges like the database: optional relation filter,
// ordered by (src, dst, rel), at most 1000 rows.
type fixtureEdges struct {
	edges []artexdb.Edge
	calls int
}

func (f *fixtureEdges) Edges(_ context.Context, _ int64, rels []string, limit int) ([]artexdb.Edge, error) {
	f.calls++
	limit = min(max(limit, 1), 1000)
	var out []artexdb.Edge
	for _, e := range f.edges {
		if len(rels) == 0 || slices.Contains(rels, e.Rel) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.SrcID != b.SrcID {
			return a.SrcID < b.SrcID
		}
		if a.DstID != b.DstID {
			return a.DstID < b.DstID
		}
		return a.Rel < b.Rel
	})
	return out[:min(len(out), limit)], nil
}

func edgesOf(rel string, n int, base int64) []artexdb.Edge {
	out := make([]artexdb.Edge, n)
	for i := range out {
		out[i] = artexdb.Edge{SrcID: base + int64(i), DstID: base + int64(i) + 1, Rel: rel}
	}
	return out
}

func TestNodeEdgesCoverage(t *testing.T) {
	ctx := context.Background()
	// Small task: one read.
	small := &fixtureEdges{edges: append(edgesOf("spawns", 300, 1), artexdb.Edge{SrcID: 900000, DstID: 42, Rel: "proves"})}
	if got := nodeEdgesText(ctx, small, 1, 42); !strings.Contains(got, "900000 -proves-> 42") || !strings.Contains(got, "[scanned 301 edges (complete)]") || small.calls != 1 {
		t.Errorf("small task: %q after %d calls", got, small.calls)
	}

	// 2,500 edges: the node's edge sorts past the first 1,000; reading per
	// relation finds it and covers everything.
	var edges []artexdb.Edge
	edges = append(edges, edgesOf("spawns", 900, 1)...)
	edges = append(edges, edgesOf("yields", 900, 5000)...)
	edges = append(edges, edgesOf("proves", 699, 10000)...)
	edges = append(edges, artexdb.Edge{SrcID: 990000, DstID: 42, Rel: "covers"})
	big := &fixtureEdges{edges: edges}
	got := nodeEdgesText(ctx, big, 1, 42)
	if !strings.Contains(got, "990000 -covers-> 42") || !strings.Contains(got, "[scanned 2500 edges (complete)]") {
		t.Errorf("2,500 edges: %q", got)
	}

	// A relation with more than 1,000 edges cannot be read whole.
	huge := &fixtureEdges{edges: append(edgesOf("yields", 1200, 1), edgesOf("spawns", 10, 50000)...)}
	if got := nodeEdgesText(ctx, huge, 1, 42); !strings.Contains(got, "(partial: cap reached)") {
		t.Errorf("1,200 yields edges: %q", got)
	}
}

func TestNodeActivityCoverage(t *testing.T) {
	ctx := context.Background()
	// Node 7 acts at rows 3,000..3,099 (past the old 1,000-row window).
	f := activityRows(5000, func(a *artexdb.Activity) {
		if a.ID >= 3000 && a.ID < 3100 {
			a.NodeID = 7
		}
	})
	got := nodeActivityText(ctx, f, 1, 7)
	if !strings.Contains(got, "activity: 100 row(s) for this node, showing the last 40 [scanned 5000 activity rows (complete)]") ||
		!strings.Contains(got, "act #3099 ") || strings.Contains(got, "act #3059 ") {
		t.Errorf("node activity:\n%s", got)
	}
	capped := activityRows(30000, func(a *artexdb.Activity) { a.NodeID = 7 })
	if got := nodeActivityText(ctx, capped, 1, 7); !strings.Contains(got, "(partial: cap reached; rows after #20000 not read)") {
		t.Errorf("capped node activity: %s", strings.SplitN(got, "\n", 2)[0])
	}
}
