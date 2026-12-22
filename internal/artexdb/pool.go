package artexdb

import (
	"context"
	"errors"
	"sync"
	"time"
)

// errPoolClosed is returned by acquire after close.
var errPoolClosed = errors.New("artexdb: closed")

// pooledConn is what the pool needs from a connection (*pgx.Conn has it).
type pooledConn interface {
	Close(ctx context.Context) error
	IsClosed() bool
}

// pool is a small connection pool. pgx's own pool (pgxpool) needs modules
// that are not in this module's go.sum, so artexdb keeps its few connections
// itself: at most max open, idle ones reused for up to maxIdle.
type pool[C pooledConn] struct {
	dial    func(context.Context) (C, error)
	max     int
	maxIdle time.Duration
	now     func() time.Time

	mu     sync.Mutex
	idle   []idleConn[C]
	open   int
	wake   chan struct{} // closed when a connection is released or a slot frees
	closed bool
}

type idleConn[C pooledConn] struct {
	c     C
	since time.Time
}

func newPool[C pooledConn](dial func(context.Context) (C, error), max int, maxIdle time.Duration, now func() time.Time) *pool[C] {
	return &pool[C]{dial: dial, max: max, maxIdle: maxIdle, now: now, wake: make(chan struct{})}
}

// acquire returns an idle connection or dials a new one, waiting for a free
// slot until ctx is done.
func (p *pool[C]) acquire(ctx context.Context) (C, error) {
	var zero C
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return zero, errPoolClosed
		}
		var stale []C
		kept := p.idle[:0]
		for _, ic := range p.idle {
			if ic.c.IsClosed() || p.now().Sub(ic.since) > p.maxIdle {
				stale = append(stale, ic.c)
				p.open--
				continue
			}
			kept = append(kept, ic)
		}
		clear(p.idle[len(kept):])
		p.idle = kept
		if len(stale) > 0 {
			p.signalLocked()
		}
		if n := len(p.idle); n > 0 {
			c := p.idle[n-1].c // the most recently used
			p.idle = p.idle[:n-1]
			p.mu.Unlock()
			closeAll(stale)
			return c, nil
		}
		if p.open < p.max {
			p.open++
			p.mu.Unlock()
			closeAll(stale)
			c, err := p.dial(ctx)
			if err != nil {
				p.mu.Lock()
				p.open--
				p.signalLocked()
				p.mu.Unlock()
				return zero, err
			}
			return c, nil
		}
		wake := p.wake
		p.mu.Unlock()
		closeAll(stale)
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-wake:
		}
	}
}

// release returns a connection to the pool, or closes it when it must not
// be reused (a failed protocol exchange, a closed pool).
func (p *pool[C]) release(c C, reuse bool) {
	p.mu.Lock()
	if reuse && !p.closed && !c.IsClosed() {
		p.idle = append(p.idle, idleConn[C]{c: c, since: p.now()})
		p.signalLocked()
		p.mu.Unlock()
		return
	}
	p.open--
	p.signalLocked()
	p.mu.Unlock()
	closeAll([]C{c})
}

// close closes idle connections; busy ones are closed on release.
func (p *pool[C]) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	idle := p.idle
	p.idle = nil
	p.open -= len(idle)
	p.signalLocked()
	p.mu.Unlock()
	for _, ic := range idle {
		closeAll([]C{ic.c})
	}
}

func (p *pool[C]) signalLocked() {
	close(p.wake)
	p.wake = make(chan struct{})
}

func closeAll[C pooledConn](cs []C) {
	for _, c := range cs {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = c.Close(ctx)
		cancel()
	}
}
