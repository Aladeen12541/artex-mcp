package status

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// The database check is live: a ping bounded by its timeout, its answer kept
// for the TTL and then renewed, so an outage after startup shows within the
// TTL, and a database that hangs does not hold the page past the timeout.
func TestDBProbeIsLiveAndBounded(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	var mu sync.Mutex
	pings, fail, hang := 0, false, false
	p := &DBProbe{
		Timeout: 20 * time.Millisecond,
		Now:     func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		Ping: func(ctx context.Context) error {
			mu.Lock()
			pings++
			f, h := fail, hang
			mu.Unlock()
			if h {
				<-ctx.Done()
				return ctx.Err()
			}
			if f {
				return errors.New("dial tcp 10.0.0.5:5432: connect: connection refused (user=artex_brain_ro)")
			}
			return nil
		},
	}
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	set := func(f, h bool) { mu.Lock(); fail, hang = f, h; mu.Unlock() }
	check := func(ctx context.Context, wantOK bool, wantNote string, wantPings int) DBCheck {
		t.Helper()
		c := p.Check(ctx)
		mu.Lock()
		n := pings
		mu.Unlock()
		if c.OK != wantOK || !strings.Contains(c.Note, wantNote) || n != wantPings {
			t.Fatalf("check = %+v after %d ping(s); want ok=%v note %q after %d", c, n, wantOK, wantNote, wantPings)
		}
		if strings.Contains(c.Note, "10.0.0.5") || strings.Contains(c.Note, "artex_brain_ro") {
			t.Fatalf("the note repeats the driver's error: %q", c.Note)
		}
		return c
	}
	ctx := context.Background()
	first := check(ctx, true, "answered a ping", 1)
	if !first.At.Equal(now) {
		t.Fatalf("checked at %v, want %v", first.At, now)
	}
	set(true, false)
	advance(DBCheckTTL - time.Second)
	check(ctx, true, "answered a ping", 1) // still fresh: no ping
	advance(time.Second)
	check(ctx, false, "the ping failed", 2) // stale: pinged again, and down
	advance(DBCheckTTL)
	set(false, true)
	start := time.Now()
	check(ctx, false, "no answer within 20ms", 3)
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("a hung database held the check for %v", waited)
	}
	// A caller that goes away mid-check does not record an outage.
	set(false, false)
	advance(DBCheckTTL)
	gone, cancel := context.WithCancel(ctx)
	cancel()
	check(gone, true, "answered a ping", 4)
}

func TestDBProbeBounds(t *testing.T) {
	p := &DBProbe{Timeout: time.Hour}
	if p.timeout() != DBPingTimeout || (&DBProbe{}).timeout() != DBPingTimeout {
		t.Fatal("the ping timeout must not exceed DBPingTimeout")
	}
	if DBPingTimeout > time.Second || DBCheckTTL > 15*time.Second {
		t.Fatal("the bounds must be at most 1s and 15s")
	}
}

// The page and the JSON say when the database was last checked.
func TestHealthShowsWhenTheDatabaseWasChecked(t *testing.T) {
	v := sampleView()
	v.Health.DBCheckedAt = time.Date(2026, 12, 21, 10, 0, 5, 0, time.UTC)
	var h, j bytes.Buffer
	if err := WriteHTML(&h, v); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(&j, v); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.String(), "checked 2026-12-21T10:00:05Z") || !strings.Contains(j.String(), `"db_checked_at": "2026-12-21T10:00:05Z"`) {
		t.Errorf("no check time:\n%s\n%s", h.String(), j.String())
	}
}
