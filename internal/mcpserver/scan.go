package mcpserver

import (
	"context"
	"fmt"

	"artex-mcp/internal/artexdb"
)

// Paged reads of the read-only database (plan §6.8). ActivitySince and the
// graph lists page by id; Edges has no cursor, so a node's edges are read per
// relation.
const (
	activityPage = 1000  // rows per ActivitySince call (the database's maximum)
	activityCap  = 20000 // hard cap on activity rows one tool call reads
	graphPage    = 1000  // nodes per Facts, Intents or FindingNodes call (the database's maximum)
	graphCap     = 20000 // hard cap on the nodes of one kind one tool call reads
	edgePage     = 1000  // the database's maximum per Edges call
)

// edgeRels is ARTEX's closed set of edge relations (CHECK ck_edge_rel).
var edgeRels = []string{"spawns", "derived_from", "yields", "proves", "covers"}

// activityReader, graphReader and edgeReader are the parts of *artexdb.DB the
// scans use.
type activityReader interface {
	ActivitySince(ctx context.Context, taskID, afterID int64, limit int) ([]artexdb.Activity, error)
}

type graphReader interface {
	Goals(ctx context.Context, taskID int64) ([]artexdb.Goal, error)
	Facts(ctx context.Context, taskID, before int64, limit int) ([]artexdb.Fact, error)
	FindingNodes(ctx context.Context, taskID, before int64, limit int) ([]artexdb.FindingNode, error)
	Intents(ctx context.Context, taskID int64, states []string, before int64, limit int) ([]artexdb.Intent, error)
}

type edgeReader interface {
	Edges(ctx context.Context, taskID int64, rels []string, limit int) ([]artexdb.Edge, error)
}

// activityScan is a task's activity read oldest first, up to activityCap rows.
type activityScan struct {
	rows            []artexdb.Activity // the rows keep retained
	scanned         int                // rows read
	firstID, lastID int64
	complete        bool // every row of the task was read
}

// scanActivity pages through a task's activity, oldest first, until it ends or
// activityCap rows are read. keep decides which rows to retain (nil keeps all)
// and may trim a row it keeps.
func scanActivity(ctx context.Context, r activityReader, task int64, keep func(*artexdb.Activity) bool) (activityScan, error) {
	var sc activityScan
	var after int64
	for sc.scanned < activityCap {
		want := min(activityPage, activityCap-sc.scanned)
		page, err := r.ActivitySince(ctx, task, after, want)
		if err != nil {
			return sc, err
		}
		for i := range page {
			a := page[i]
			if sc.scanned == 0 {
				sc.firstID = a.ID
			}
			sc.scanned++
			sc.lastID = a.ID
			if keep == nil || keep(&a) {
				sc.rows = append(sc.rows, a)
			}
		}
		if len(page) < want {
			sc.complete = true
			return sc, nil
		}
		after = page[len(page)-1].ID
	}
	// The cap is reached: one probe row tells whether anything was left.
	more, err := r.ActivitySince(ctx, task, after, 1)
	if err != nil {
		return sc, err
	}
	sc.complete = len(more) == 0
	return sc, nil
}

// coverage states how much of the activity a scan read.
func (sc activityScan) coverage() string {
	if sc.complete {
		return fmt.Sprintf("scanned %d activity rows (complete)", sc.scanned)
	}
	return fmt.Sprintf("scanned %d activity rows (partial: cap reached; rows after #%d not read)", sc.scanned, sc.lastID)
}

// window names the rows a scan covers, for checks computed over them.
func (sc activityScan) window() string {
	switch {
	case sc.scanned == 0:
		return "window: no activity rows yet"
	case sc.complete:
		return fmt.Sprintf("window: all %d activity rows, #%d..#%d", sc.scanned, sc.firstID, sc.lastID)
	default:
		return fmt.Sprintf("window: the first %d activity rows, #%d..#%d; later rows not read", sc.scanned, sc.firstID, sc.lastID)
	}
}

// scanNodes pages through one list of graph nodes, newest first, until it ends
// or graphCap nodes are read. read returns the nodes before an id (0 starts at
// the newest). The note is empty when every node was read, and otherwise says
// which were not.
func scanNodes[T any](what string, id func(T) int64, read func(before int64, limit int) ([]T, error)) (nodes []T, note string, err error) {
	var before int64
	for len(nodes) < graphCap {
		want := min(graphPage, graphCap-len(nodes))
		page, err := read(before, want)
		if err != nil {
			return nil, "", err
		}
		nodes = append(nodes, page...)
		if len(page) < want {
			return nodes, "", nil
		}
		before = id(page[len(page)-1])
	}
	// The cap is reached: one probe node tells whether anything was left.
	more, err := read(before, 1)
	if err != nil {
		return nil, "", err
	}
	if len(more) > 0 {
		note = fmt.Sprintf("partial: the newest %d %s; those before #%d not read", len(nodes), what, before)
	}
	return nodes, note, nil
}

// edgeScan is the edges touching one node.
type edgeScan struct {
	edges    []artexdb.Edge
	scanned  int  // edges read
	complete bool // no read hit the page limit
}

// scanNodeEdges reads a task's edges and keeps those touching node: one read
// when the task has fewer than edgePage edges, else one read per relation.
func scanNodeEdges(ctx context.Context, r edgeReader, task, node int64) (edgeScan, error) {
	var sc edgeScan
	all, err := r.Edges(ctx, task, nil, edgePage)
	if err != nil {
		return sc, err
	}
	pages := [][]artexdb.Edge{all}
	sc.complete = len(all) < edgePage
	if !sc.complete {
		pages, sc.complete = nil, true
		for _, rel := range edgeRels {
			page, err := r.Edges(ctx, task, []string{rel}, edgePage)
			if err != nil {
				return sc, err
			}
			if len(page) >= edgePage {
				sc.complete = false
			}
			pages = append(pages, page)
		}
	}
	for _, page := range pages {
		sc.scanned += len(page)
		for _, e := range page {
			if e.SrcID == node || e.DstID == node {
				sc.edges = append(sc.edges, e)
			}
		}
	}
	return sc, nil
}

func (sc edgeScan) coverage() string {
	if sc.complete {
		return fmt.Sprintf("scanned %d edges (complete)", sc.scanned)
	}
	return fmt.Sprintf("scanned %d edges (partial: cap reached)", sc.scanned)
}
