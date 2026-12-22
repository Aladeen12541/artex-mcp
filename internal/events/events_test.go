package events

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fakeSource is a controllable events.Source.
type fakeSource struct {
	name     string
	tip      int64
	task     TaskState
	intents  []IntentState
	items    []Activity
	snapErr  error
	sinceErr error
}

func (f *fakeSource) Name() string { return f.name }

func (f *fakeSource) Snapshot(_ context.Context, _ int64) (int64, TaskState, []IntentState, error) {
	if f.snapErr != nil {
		return 0, TaskState{}, nil, f.snapErr
	}
	return f.tip, f.task, f.intents, nil
}

func (f *fakeSource) Since(_ context.Context, _ int64, after int64, limit int) ([]Activity, bool, error) {
	if f.sinceErr != nil {
		return nil, false, f.sinceErr
	}
	var out []Activity
	for _, a := range f.items {
		if a.ID > after {
			out = append(out, a)
		}
	}
	more := false
	if len(out) > limit {
		out, more = out[:limit], true
	}
	return out, more, nil
}

func newTestEngine() *Engine {
	return New(Options{
		Key: []byte("0123456789abcdef0123456789abcdef"),
		Now: func() time.Time { return time.Unix(1_700_000_000, 0).UTC() },
	})
}

func TestBaselineNoCursor(t *testing.T) {
	e := newTestEngine()
	src := &fakeSource{name: "ARTEX API", tip: 5, task: TaskState{Status: "running"}, intents: []IntentState{{ID: 1, State: "active"}}}
	res, err := e.Poll(context.Background(), src, "pA", 42, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusBaseline {
		t.Fatalf("status = %q, want baseline", res.Status)
	}
	if res.Cursor == "" || !res.IntentsChanged || res.Task.Status != "running" {
		t.Fatalf("bad baseline result: %+v", res)
	}
	// The cursor must decode back to this principal/task positioned at the tip.
	cur, ok := e.decode(res.Cursor)
	if !ok || cur.P != "pA" || cur.T != 42 || cur.Seq != 5 {
		t.Fatalf("decoded cursor = %+v ok=%t", cur, ok)
	}
}

func TestBaselineThenNoChange(t *testing.T) {
	e := newTestEngine()
	src := &fakeSource{name: "s", tip: 5, intents: []IntentState{{ID: 1, State: "active"}}}
	base, _ := e.Poll(context.Background(), src, "pA", 42, "", 0)
	res, err := e.Poll(context.Background(), src, "pA", 42, base.Cursor, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusOK || len(res.Activities) != 0 || res.IntentsChanged {
		t.Fatalf("want ok/no-change, got %+v", res)
	}
	if res.Note == "" {
		t.Fatal("expected a no-activity note")
	}
}

func TestNewActivityAdvancesCursor(t *testing.T) {
	e := newTestEngine()
	src := &fakeSource{name: "s", tip: 0}
	base, _ := e.Poll(context.Background(), src, "pA", 42, "", 0)
	// New rows commit.
	src.items = []Activity{{ID: 1, Kind: "tool"}, {ID: 2, Kind: "tool"}}
	src.tip = 2
	res, err := e.Poll(context.Background(), src, "pA", 42, base.Cursor, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusOK || len(res.Activities) != 2 {
		t.Fatalf("want 2 activities, got %+v", res)
	}
	cur, _ := e.decode(res.Cursor)
	if cur.Seq != 2 {
		t.Fatalf("cursor seq = %d, want 2", cur.Seq)
	}
}

func TestIntentChangeDetected(t *testing.T) {
	e := newTestEngine()
	src := &fakeSource{name: "s", tip: 0, intents: []IntentState{{ID: 1, State: "active"}}}
	base, _ := e.Poll(context.Background(), src, "pA", 42, "", 0)
	src.intents = []IntentState{{ID: 1, State: "done"}}
	res, err := e.Poll(context.Background(), src, "pA", 42, base.Cursor, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusOK || !res.IntentsChanged || len(res.Intents) != 1 || res.Intents[0].State != "done" {
		t.Fatalf("want intent change, got %+v", res)
	}
}

func TestTamperedCursorResyncs(t *testing.T) {
	e := newTestEngine()
	src := &fakeSource{name: "s", tip: 3}
	base, _ := e.Poll(context.Background(), src, "pA", 42, "", 0)
	bad := base.Cursor[:len(base.Cursor)-2] + "xy"
	res, err := e.Poll(context.Background(), src, "pA", 42, bad, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusResync {
		t.Fatalf("status = %q, want resync", res.Status)
	}
}

func TestForeignPrincipalAndTaskResync(t *testing.T) {
	e := newTestEngine()
	src := &fakeSource{name: "s", tip: 3}
	base, _ := e.Poll(context.Background(), src, "pA", 42, "", 0)
	if res, _ := e.Poll(context.Background(), src, "pB", 42, base.Cursor, 0); res.Status != StatusResync {
		t.Fatalf("foreign principal: status = %q, want resync", res.Status)
	}
	if res, _ := e.Poll(context.Background(), src, "pA", 99, base.Cursor, 0); res.Status != StatusResync {
		t.Fatalf("foreign task: status = %q, want resync", res.Status)
	}
}

func TestStaleOnSinceError(t *testing.T) {
	e := newTestEngine()
	src := &fakeSource{name: "s", tip: 3}
	base, _ := e.Poll(context.Background(), src, "pA", 42, "", 0)
	src.sinceErr = errors.New("boom")
	res, err := e.Poll(context.Background(), src, "pA", 42, base.Cursor, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusStale {
		t.Fatalf("status = %q, want stale", res.Status)
	}
	if res.Cursor != base.Cursor {
		t.Fatal("stale poll must not advance the cursor")
	}
}

func TestStaleBaselineOnSnapshotError(t *testing.T) {
	e := newTestEngine()
	src := &fakeSource{name: "s", snapErr: errors.New("down")}
	res, err := e.Poll(context.Background(), src, "pA", 42, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusStale || res.Cursor != "" {
		t.Fatalf("want stale baseline with no cursor, got %+v", res)
	}
}

func TestWaitClampAndNegative(t *testing.T) {
	e := New(Options{Key: []byte("k"), MaxWait: 2 * time.Second, Now: func() time.Time { return time.Unix(1, 0) }})
	if e.maxWait != 2*time.Second {
		t.Fatalf("maxWait = %v", e.maxWait)
	}
	src := &fakeSource{name: "s"}
	// Negative wait is treated as 0 and returns immediately with a baseline.
	if res, err := e.Poll(context.Background(), src, "p", 1, "", -5*time.Second); err != nil || res.Status != StatusBaseline {
		t.Fatalf("negative wait: %+v err=%v", res, err)
	}
}

func TestDigestStableOrderIndependent(t *testing.T) {
	a := digest([]IntentState{{ID: 1, State: "x"}, {ID: 2, State: "y"}}, 2)
	b := digest([]IntentState{{ID: 2, State: "y"}, {ID: 1, State: "x"}}, 0)
	if a != b {
		t.Fatal("digest must be order-independent, and a full sample needs no count")
	}
	if digest(nil, 0) != "0" {
		t.Fatal("empty digest must be 0")
	}
	if digest([]IntentState{{ID: 2, State: "y"}}, 3) == digest([]IntentState{{ID: 2, State: "y"}}, 4) {
		t.Fatal("a sample's digest must cover the intent count")
	}
}

// A poll whose state snapshot fails is stale, never "ok": the cursor stays
// where it was, so the activity read in that poll comes again with the next.
func TestStaleWhenSnapshotFailsAfterBaseline(t *testing.T) {
	cases := []struct {
		name  string
		items []Activity
	}{
		{"with new activity", []Activity{{ID: 8, Kind: "tool"}, {ID: 9, Kind: "tool"}}},
		{"without new activity", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEngine()
			src := &fakeSource{name: "s", tip: 7, task: TaskState{Status: "running", GoalsTotal: 3}}
			base, _ := e.Poll(context.Background(), src, "pA", 3, "", 0)
			src.items, src.snapErr = tc.items, errors.New("snapshot unavailable")
			res, err := e.Poll(context.Background(), src, "pA", 3, base.Cursor, 0)
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != StatusStale || res.Cursor != base.Cursor || len(res.Activities) != 0 ||
				!strings.Contains(res.Note, "not an empty interval") {
				t.Fatalf("snapshot failure gave %+v", res)
			}
			src.snapErr = nil
			next, err := e.Poll(context.Background(), src, "pA", 3, res.Cursor, 0)
			if err != nil || next.Status != StatusOK || len(next.Activities) != len(tc.items) {
				t.Fatalf("the poll after the outage lost activity: %+v, %v", next, err)
			}
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		e := newTestEngine()
		src := &fakeSource{name: "s", tip: 7}
		base, _ := e.Poll(context.Background(), src, "pA", 3, "", 0)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		src.snapErr = context.Canceled
		if _, err := e.Poll(ctx, src, "pA", 3, base.Cursor, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("poll on a cancelled context = %v", err)
		}
		if _, err := e.Poll(ctx, src, "pA", 3, "", 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("baseline on a cancelled context = %v", err)
		}
	})
}

// When the source samples only some of a task's intents, the result says so
// instead of passing a change among the others off as no change.
func TestPartialIntentSampleIsStated(t *testing.T) {
	e := newTestEngine()
	src := &fakeSource{name: "s", tip: 1, task: TaskState{Status: "running", Intents: 3},
		intents: []IntentState{{ID: 3, State: "active"}, {ID: 2, State: "done"}}}
	base, _ := e.Poll(context.Background(), src, "pA", 3, "", 0)
	if !strings.Contains(base.Note, "intent states cover the newest 2 of 3 intents") {
		t.Errorf("baseline note %q", base.Note)
	}
	res, _ := e.Poll(context.Background(), src, "pA", 3, base.Cursor, 0)
	if res.Status != StatusOK || !strings.Contains(res.Note, "no new activity or state change in this interval") ||
		!strings.Contains(res.Note, "newest 2 of 3 intents") {
		t.Errorf("no-change note %q", res.Note)
	}
	// An intent leaving the task outside the sample still counts as a change.
	src.task.Intents = 2
	if res, _ = e.Poll(context.Background(), src, "pA", 3, res.Cursor, 0); !res.IntentsChanged {
		t.Errorf("a change in the intent count was not reported: %+v", res)
	}
}

// A truncated result resumes after the last row it keeps: the next poll
// starts with the first row held back. Only the engine that made a result
// can truncate it.
func TestTruncateResumesAfterTheLastRowKept(t *testing.T) {
	rows := []Activity{{ID: 5}, {ID: 6}, {ID: 9}, {ID: 12}}
	for _, tc := range []struct {
		keep      int
		wantFirst int64
	}{{0, 5}, {1, 6}, {3, 12}} {
		e := newTestEngine()
		src := &fakeSource{name: "s", tip: 4}
		base, _ := e.Poll(context.Background(), src, "pA", 3, "", 0)
		src.items = rows
		full, _ := e.Poll(context.Background(), src, "pA", 3, base.Cursor, 0)
		cut, err := e.Truncate(full, tc.keep)
		if err != nil || len(cut.Activities) != tc.keep || !cut.More || !strings.Contains(cut.Note, "held back") {
			t.Fatalf("keep %d: %+v, %v", tc.keep, cut, err)
		}
		next, _ := e.Poll(context.Background(), src, "pA", 3, cut.Cursor, 0)
		if len(next.Activities) == 0 || next.Activities[0].ID != tc.wantFirst {
			t.Errorf("keep %d: the next poll starts with %+v, want #%d", tc.keep, next.Activities, tc.wantFirst)
		}
		if same, err := e.Truncate(full, len(rows)); err != nil || same.Cursor != full.Cursor {
			t.Errorf("keeping every row changed the result: %v", err)
		}
		if _, err := New(Options{Key: []byte("other")}).Truncate(full, 1); err == nil {
			t.Error("another engine truncated the result")
		}
	}
}
