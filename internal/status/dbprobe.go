package status

import (
	"context"
	"errors"
	"sync"
	"time"
)

// The bounds of the live database check: a ping waits at most DBPingTimeout,
// and its answer is reused for DBCheckTTL.
const (
	DBPingTimeout = time.Second
	DBCheckTTL    = 15 * time.Second
)

// DBProbe checks the read-only database while artex-mcp runs, for the status
// page and brain_status. A check pings at most once per DBCheckTTL, and a
// ping waits at most the timeout, so a page view never waits long and the
// database is not pinged on every view. The zero value needs only Ping.
type DBProbe struct {
	Ping    func(context.Context) error
	Timeout time.Duration    // at most (and by default) DBPingTimeout
	Now     func() time.Time // default time.Now

	mu   sync.Mutex
	last DBCheck
}

// DBCheck is one ping's answer. Note never repeats the driver's error, which
// can name hosts and roles.
type DBCheck struct {
	OK   bool
	Note string
	At   time.Time
}

// Check returns the last answer while it is fresh, and pings otherwise.
// Concurrent callers share one ping. A caller that goes away does not cut the
// ping short, so a closed page cannot record an outage.
func (p *DBProbe) Check(ctx context.Context) DBCheck {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if !p.last.At.IsZero() && now.Sub(p.last.At) < DBCheckTTL {
		return p.last
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.timeout())
	defer cancel()
	c := DBCheck{OK: true, Note: "answered a ping", At: now}
	switch err := p.Ping(pctx); {
	case errors.Is(err, context.DeadlineExceeded) || err != nil && pctx.Err() != nil:
		c.OK, c.Note = false, "no answer within "+p.timeout().String()
	case err != nil:
		c.OK, c.Note = false, "the ping failed: check that the database is up and that the read-only DSN still works"
	}
	p.last = c
	return c
}

func (p *DBProbe) timeout() time.Duration {
	if p.Timeout <= 0 || p.Timeout > DBPingTimeout {
		return DBPingTimeout
	}
	return p.Timeout
}

func (p *DBProbe) now() time.Time {
	if p.Now == nil {
		return time.Now()
	}
	return p.Now()
}
