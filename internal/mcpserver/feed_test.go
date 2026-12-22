package mcpserver

import (
	"errors"
	"strings"
	"testing"

	"artex-mcp/internal/artexdb"
)

// artex_activity without a session lists the whole task: planner, workers and
// main agent. ARTEX's own default is the main agent's chat, which is empty for
// most tasks, so a finished task looked as if nothing had happened in it.
func TestTaskFeedHoldsEverySession(t *testing.T) {
	rows := activityRows(50, func(a *artexdb.Activity) {
		if a.ID > 30 {
			a.Worker, a.NodeID = "work#1", 274
		} else {
			a.Worker = "planner"
		}
	})
	var got []int64
	for before := int64(0); ; {
		page, err := taskFeed(t.Context(), rows, 1, before, 20)
		if err != nil || len(page.Items) == 0 || len(page.Items) > 20 {
			t.Fatalf("before %d: %+v, %v", before, page, err)
		}
		for i := len(page.Items) - 1; i >= 0; i-- { // a page is oldest first
			got = append(got, page.Items[i].Seq)
		}
		if !page.HasMore {
			break
		}
		before = page.EarliestCursor
	}
	wantEach(t, got, 50, 1)
	page, _ := taskFeed(t.Context(), rows, 1, 32, 2)
	if a, b := page.Items[0], page.Items[1]; feedWho(a) != "[planner] " || feedWho(b) != "[work#1 intent 274] " {
		t.Errorf("rows say %q and %q", feedWho(a), feedWho(b))
	}
}

// Without the database, or when it does not answer, ARTEX's API lists one
// session at a time; the result says which one it is and how to get the others.
func TestTaskFeedWithoutDatabaseSaysWhatItShows(t *testing.T) {
	rig := newRig(t)
	rig.artex.serveLists(fakeLists{History: 3})
	res, err := rig.connect(t, "tok-codex").Call(t.Context(), "artex_activity", map[string]any{"task": 1})
	if err != nil || res.IsError || !strings.Contains(res.Text, "main agent's session only") || !strings.Contains(res.Text, "session=plan") {
		t.Errorf("artex_activity: %v %+v", err, res)
	}
	res, err = rig.connect(t, "tok-codex").Call(t.Context(), "artex_activity", map[string]any{"task": 1, "session": "main"})
	if err != nil || res.IsError || strings.Contains(res.Text, "session only") {
		t.Errorf("artex_activity session=main: %v %+v", err, res)
	}
	if _, err := taskFeed(t.Context(), &fixtureActivity{err: errors.New("down")}, 1, 0, 20); err == nil {
		t.Error("a database error was dropped")
	}
}
