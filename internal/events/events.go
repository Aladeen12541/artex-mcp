// Package events implements artex_events (implementation plan §6.11): a
// long-poll over a task's committed activity rows and sampled intent/task
// state, behind an opaque, tamper-proof cursor.
//
// A cursor is bound to the principal, the task and a per-process key. It
// carries the last activity id observed and a digest of the intent states, so
// the engine can resume replay by id and notice (sampled) state changes. A
// cursor that fails its HMAC, or names another principal or task, is rejected
// with a resync result rather than trusted. The two delivery guarantees are
// reported separately and a failed poll is never presented as an empty
// interval (plan §6.11).
package events

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Status values a Result can carry.
const (
	// StatusOK: the cursor was valid; Activities and/or an intent change follow.
	StatusOK = "ok"
	// StatusBaseline: no cursor was given; the result is the current snapshot
	// and a cursor to poll from (not a replay of history).
	StatusBaseline = "baseline"
	// StatusResync: the cursor was missing its baseline, tampered with, or named
	// another principal or task; a fresh snapshot and cursor are returned and
	// some intervening events may have been missed.
	StatusResync = "resync"
	// StatusStale: the source could not be read this poll. The cursor is
	// unchanged; this is explicitly not an empty interval.
	StatusStale = "stale"
)

// Activity is one committed activity row (metadata only).
type Activity struct {
	ID        int64
	IntentID  int64
	Worker    string
	Kind      string
	Tool      string
	IsError   bool
	Summary   string
	CreatedAt time.Time
}

// IntentState is one intent's sampled state.
type IntentState struct {
	ID    int64
	State string
}

// TaskState is a task's sampled live state.
type TaskState struct {
	Status     string
	Paused     bool
	Queued     bool
	GoalsMet   int
	GoalsTotal int
	Findings   int
	InFlight   int
	// Intents is how many intents the task has. A Source may sample the
	// states of only some of them (the newest); results then say so.
	Intents int
}

// Source reads activity and sampled state for a task. Implementations wrap the
// ARTEX API or the read-only database (plan §6.11).
type Source interface {
	// Name identifies the source for the observation note, e.g. "ARTEX API".
	Name() string
	// Snapshot returns the newest activity id (the tip) and the current task and
	// intent states, for a baseline, a resync, and per-poll state sampling.
	// intents may be a sample when task.Intents is larger.
	Snapshot(ctx context.Context, taskID int64) (tip int64, task TaskState, intents []IntentState, err error)
	// Since returns activity rows with id greater than after, oldest first, at
	// most limit; more is true when the window was capped (more rows remain).
	Since(ctx context.Context, taskID, after int64, limit int) (items []Activity, more bool, err error)
}

// Result is one artex_events answer.
type Result struct {
	Status     string
	ObservedAt time.Time
	Source     string
	Activities []Activity
	More       bool // the activity window was capped; poll again to continue
	// IntentsChanged is true when the sampled intent digest moved since the
	// cursor; Intents then carries the current snapshot (baseline/resync too).
	IntentsChanged bool
	Intents        []IntentState
	Task           TaskState
	Cursor         string
	// Note records the delivery semantics or why a poll was stale.
	Note string
}

// Options tunes an Engine. The zero value is usable.
type Options struct {
	Key           []byte           // HMAC key; a random 32-byte key is generated when nil
	PollInterval  time.Duration    // re-poll cadence; default 1s
	MaxWait       time.Duration    // cap on wait; default 40s
	ActivityLimit int              // rows per poll; default 200
	Now           func() time.Time // default time.Now
}

// Engine signs cursors and polls a Source. It holds no per-task state.
type Engine struct {
	key     []byte
	poll    time.Duration
	maxWait time.Duration
	limit   int
	now     func() time.Time
}

// New builds an Engine. A nil Key means a fresh random per-process key, so
// cursors never survive a restart (callers then resync).
func New(o Options) *Engine {
	key := o.Key
	if len(key) == 0 {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
	}
	e := &Engine{key: key, poll: o.PollInterval, maxWait: o.MaxWait, limit: o.ActivityLimit, now: o.Now}
	if e.poll <= 0 {
		e.poll = time.Second
	}
	if e.maxWait <= 0 {
		e.maxWait = 40 * time.Second
	}
	if e.limit <= 0 {
		e.limit = 200
	}
	if e.now == nil {
		e.now = time.Now
	}
	return e
}

// cursor is the decoded cursor payload (plan §6.11).
type cursor struct {
	P    string `json:"p"`    // principal id
	T    int64  `json:"t"`    // task id
	Seq  int64  `json:"seq"`  // last activity id observed
	IDig string `json:"idig"` // intent-state digest
	Ver  int    `json:"ver"`  // cursor format version
}

const cursorVer = 1

// Poll runs one artex_events call for principalID on taskID. On a valid cursor
// it long-polls up to wait for new activity or a sampled state change.
func (e *Engine) Poll(ctx context.Context, src Source, principalID string, taskID int64, rawCursor string, wait time.Duration) (Result, error) {
	if wait < 0 {
		wait = 0
	}
	if wait > e.maxWait {
		wait = e.maxWait
	}

	cur, ok := e.decode(rawCursor)
	// A present cursor that fails verification, or names another principal or
	// task, forces a resync rather than being trusted.
	if rawCursor != "" && (!ok || cur.P != principalID || cur.T != taskID) {
		return e.baseline(ctx, src, principalID, taskID, StatusResync,
			"cursor was invalid for this principal/task; resynchronised — events between the old position and now may have been missed")
	}
	if rawCursor == "" {
		return e.baseline(ctx, src, principalID, taskID, StatusBaseline,
			"baseline: no prior cursor; polling starts from here, so earlier activity is not replayed")
	}
	return e.watch(ctx, src, principalID, taskID, cur, wait)
}

// baseline returns the current snapshot and a cursor positioned at the tip.
func (e *Engine) baseline(ctx context.Context, src Source, principalID string, taskID int64, status, note string) (Result, error) {
	tip, task, intents, err := src.Snapshot(ctx, taskID)
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return Result{Status: StatusStale, ObservedAt: e.now().UTC(), Source: src.Name(),
			Note: "source unavailable; no baseline could be taken (this is not an empty interval)"}, nil
	}
	dig := digest(intents, task.Intents)
	return Result{
		Status:         status,
		ObservedAt:     e.now().UTC(),
		Source:         src.Name(),
		IntentsChanged: true,
		Intents:        intents,
		Task:           task,
		Cursor:         e.encode(cursor{P: principalID, T: taskID, Seq: tip, IDig: dig, Ver: cursorVer}),
		Note:           joinNotes(note, sampleNote(task, intents)),
	}, nil
}

// sampleNote says when the intent states cover only some of the task's
// intents: a change among the others is not seen.
func sampleNote(task TaskState, intents []IntentState) string {
	if task.Intents <= len(intents) {
		return ""
	}
	return fmt.Sprintf("intent states cover the newest %d of %d intents; changes to older intents are not reported", len(intents), task.Intents)
}

func joinNotes(notes ...string) string {
	var out []string
	for _, n := range notes {
		if n != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, "; ")
}

// watch long-polls for activity beyond cur.Seq or an intent-state change.
func (e *Engine) watch(ctx context.Context, src Source, principalID string, taskID int64, cur cursor, wait time.Duration) (Result, error) {
	deadline := e.now().Add(wait)
	for {
		items, more, err := src.Since(ctx, taskID, cur.Seq, e.limit)
		if err != nil {
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			return Result{Status: StatusStale, ObservedAt: e.now().UTC(), Source: src.Name(), Cursor: e.encode(cur),
				Note: "source unavailable this poll; the cursor is unchanged (this is not an empty interval)"}, nil
		}
		_, task, intents, err := src.Snapshot(ctx, taskID)
		if err != nil {
			// The state cannot be told unchanged: the poll is stale, and the
			// activity just read comes again with the next poll.
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			return Result{Status: StatusStale, ObservedAt: e.now().UTC(), Source: src.Name(), Cursor: e.encode(cur),
				Note: "task and intent state could not be read this poll; the cursor is unchanged (this is not an empty interval)"}, nil
		}
		dig := digest(intents, task.Intents)
		changed := dig != cur.IDig
		if len(items) > 0 || changed {
			seq := cur.Seq
			if n := len(items); n > 0 {
				seq = items[n-1].ID
			}
			res := Result{
				Status:         StatusOK,
				ObservedAt:     e.now().UTC(),
				Source:         src.Name(),
				Activities:     items,
				More:           more,
				IntentsChanged: changed,
				Task:           task,
				Cursor:         e.encode(cursor{P: principalID, T: taskID, Seq: seq, IDig: dig, Ver: cursorVer}),
			}
			if changed {
				res.Intents = intents
				res.Note = "intent/task state is sampled: rapid changes between polls can collapse into one"
			}
			res.Note = joinNotes(res.Note, sampleNote(task, intents))
			return res, nil
		}
		now := e.now()
		if !now.Before(deadline) {
			return Result{Status: StatusOK, ObservedAt: now.UTC(), Source: src.Name(), Task: task,
				Cursor: e.encode(cursor{P: principalID, T: taskID, Seq: cur.Seq, IDig: dig, Ver: cursorVer}),
				Note:   joinNotes("no new activity or state change in this interval", sampleNote(task, intents))}, nil
		}
		d := e.poll
		if rem := deadline.Sub(now); rem < d {
			d = rem
		}
		if d <= 0 {
			d = time.Millisecond
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return Result{}, ctx.Err()
		case <-t.C:
		}
	}
}

// Truncate keeps the first n activity rows of r, for a caller that cannot
// deliver them all. r must come from this Engine: its cursor is re-signed to
// resume after the last row kept, so the rows held back come with the next
// poll instead of being skipped.
func (e *Engine) Truncate(r Result, n int) (Result, error) {
	n = max(n, 0)
	if n >= len(r.Activities) {
		return r, nil
	}
	c, ok := e.decode(r.Cursor)
	if !ok {
		return Result{}, errors.New("events: only the engine that made a result can truncate it")
	}
	held := len(r.Activities) - n
	c.Seq = r.Activities[0].ID - 1 // no row lies between the old position and the first
	if n > 0 {
		c.Seq = r.Activities[n-1].ID
	}
	r.Activities = r.Activities[:n:n]
	r.More = true
	r.Cursor = e.encode(c)
	r.Note = joinNotes(r.Note, fmt.Sprintf("%d more activity row(s) were held back to keep this answer small; the next poll brings them", held))
	return r, nil
}

// encode signs a cursor as base64url(json) "." base64url(hmac).
func (e *Engine) encode(c cursor) string {
	payload, _ := json.Marshal(c)
	mac := hmac.New(sha256.New, e.key)
	mac.Write(payload)
	enc := base64.RawURLEncoding
	return enc.EncodeToString(payload) + "." + enc.EncodeToString(mac.Sum(nil))
}

// decode verifies and parses a cursor; ok is false on any tampering.
func (e *Engine) decode(s string) (cursor, bool) {
	if s == "" {
		return cursor{}, false
	}
	dot := strings.IndexByte(s, '.')
	if dot <= 0 || dot == len(s)-1 {
		return cursor{}, false
	}
	enc := base64.RawURLEncoding
	payload, err := enc.DecodeString(s[:dot])
	if err != nil {
		return cursor{}, false
	}
	sig, err := enc.DecodeString(s[dot+1:])
	if err != nil {
		return cursor{}, false
	}
	mac := hmac.New(sha256.New, e.key)
	mac.Write(payload)
	if subtle.ConstantTimeCompare(sig, mac.Sum(nil)) != 1 {
		return cursor{}, false
	}
	var c cursor
	if err := json.Unmarshal(payload, &c); err != nil || c.Ver != cursorVer {
		return cursor{}, false
	}
	return c, true
}

// digest is a stable fingerprint of the intent states.
func digest(intents []IntentState, total int) string {
	if len(intents) == 0 && total <= 0 {
		return "0"
	}
	cp := append([]IntentState(nil), intents...)
	sort.Slice(cp, func(i, j int) bool { return cp[i].ID < cp[j].ID })
	h := sha256.New()
	for _, in := range cp {
		fmt.Fprintf(h, "%d:%s;", in.ID, in.State)
	}
	if total > len(intents) { // a sample: the count covers the rest
		fmt.Fprintf(h, "total:%d;", total)
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:12])
}
