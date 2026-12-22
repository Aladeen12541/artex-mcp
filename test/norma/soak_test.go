package norma

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/core"
	"artex-mcp/internal/oai"
	"artex-mcp/internal/session"
	"artex-mcp/test/fakes"
)

// TestSoak drives the broker directly with many concurrent sessions, each
// running many turns with random cancels, retries, lease expiries and releases.
// It verifies there are no goroutine leaks (goleak) once the broker is closed,
// and must be -race clean.
func TestSoak(t *testing.T) {
	if testing.Short() {
		t.Skip("soak is skipped in -short mode")
	}
	defer goleak.VerifyNone(t)

	const (
		sessions = 50
		turns    = 200
	)

	acc := fakes.NewAccess()
	p := core.Principal{ID: "p_cc", Label: "claude-code"}
	acc.AddPrincipal(p, "tok")
	for e := int64(0); e < sessions; e++ {
		acc.Grant(p.ID, 1000+e, core.GrantSession, core.GrantReview)
	}

	lease := 15 * time.Millisecond
	b := broker.New(acc, fakes.NewResolver(), fakes.NewRouteStore(), fakes.NewRecorder(), broker.Options{
		LeaseTTL:        lease,
		MaxWait:         40 * time.Millisecond,
		OrphanGrace:     8 * time.Millisecond,
		AttachWindow:    time.Second,
		AttachTimeout:   40 * time.Millisecond,
		HeaderDeadline:  60 * time.Millisecond,
		EndedGrace:      5 * time.Millisecond,
		JanitorInterval: 3 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	var completed atomic.Int64

	// Background readers exercise Status and Next concurrently.
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func(seed int64) {
			defer readers.Done()
			rng := rand.New(rand.NewSource(seed))
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = b.Status(p)
				_, _ = b.Next(ctx, p, broker.Filter{}, time.Duration(rng.Intn(3))*time.Millisecond)
			}
		}(int64(i) + 1)
	}

	// Session workers.
	var sess sync.WaitGroup
	for si := int64(0); si < sessions; si++ {
		sess.Add(1)
		go func(idx int64) {
			defer sess.Done()
			runSoakSession(ctx, b, p, idx, turns, lease, &completed)
		}(si)
	}
	sess.Wait()

	close(stop)
	readers.Wait()

	b.Close()
	t.Logf("soak completed %d turns across %d sessions", completed.Load(), sessions)
}

// runSoakSession runs one session for up to `turns` turns, holding the lease
// across turns like a real agent, with random disruptions.
func runSoakSession(ctx context.Context, b *broker.Broker, p core.Principal, idx int64, turns int, lease time.Duration, completed *atomic.Int64) {
	rng := rand.New(rand.NewSource(1000 + idx))
	exp := 1000 + idx
	sessID := fmt.Sprintf("exp%d-worker-i1", exp)
	parsed := session.Parse(sessID)
	taskID := exp

	leaseHeld := false
	var leaseID string

	for turn := 0; turn < turns && ctx.Err() == nil; turn++ {
		mpCtx, mpCancel := context.WithCancel(ctx)
		pend := b.Register(broker.RegisterReq{
			Session:  parsed,
			TaskID:   taskID,
			Route:    "agent:claude-code",
			OnAbsent: core.AbsentWait,
			Request:  soakReq(turn),
			ReqHash:  fmt.Sprintf("h-%d-%d", idx, turn),
		})

		mpDone := make(chan struct{})
		go func() {
			defer close(mpDone)
			if pend.AwaitClaim(mpCtx) != broker.DispStream {
				return
			}
			select {
			case <-pend.Signals():
			case <-mpCtx.Done():
				pend.Orphan()
			}
		}()

		if !leaseHeld {
			if id, ok := claimByID(ctx, b, p, sessID); ok {
				leaseID, leaseHeld = id, true
			}
		}

		if leaseHeld {
			switch n := rng.Intn(100); {
			case n < 3: // orphan: ARTEX disconnects mid-turn
				mpCancel()
				_, _ = b.Reply(ctx, p, sessID, leaseID, soakReply(turn), 10*time.Millisecond)
			case n < 70: // normal reply, lease persists
				if _, err := b.Reply(ctx, p, sessID, leaseID, soakReply(turn), 15*time.Millisecond); err != nil {
					leaseHeld = false
				}
			case n < 82: // release back to the queue
				_ = b.Release(ctx, p, sessID, leaseID, "queue")
				leaseHeld = false
			case n < 92: // hand the turn to upstream
				_ = b.Release(ctx, p, sessID, leaseID, "upstream")
				leaseHeld = false
			default: // let the lease expire
				time.Sleep(lease + 5*time.Millisecond)
				leaseHeld = false
			}
		}

		mpCancel()
		<-mpDone
		completed.Add(1)
	}

	// Drop any held lease at the end so the session goes idle.
	if leaseHeld {
		_ = b.Release(ctx, p, sessID, leaseID, "queue")
	}
}

// claimByID claims a session by id with a few bounded retries (the turn may be
// momentarily non-pending while the model port commits).
func claimByID(ctx context.Context, b *broker.Broker, p core.Principal, sessID string) (string, bool) {
	for i := 0; i < 20 && ctx.Err() == nil; i++ {
		id, _, _, err := b.Claim(ctx, p, sessID)
		if err == nil {
			return id, true
		}
		time.Sleep(time.Millisecond)
	}
	return "", false
}

func soakReq(turn int) *oai.Request {
	body := fmt.Sprintf(`{"model":"agent:claude-code","tools":[{"type":"function","function":{"name":"Bash","parameters":{"type":"object"}}}],"messages":[{"role":"system","content":"s"},{"role":"user","content":"turn %d"}]}`, turn)
	req, err := oai.DecodeRequest([]byte(body))
	if err != nil {
		panic(err)
	}
	return req
}

func soakReply(turn int) broker.Reply {
	if turn%2 == 0 {
		return broker.Reply{Text: fmt.Sprintf("reply %d", turn)}
	}
	return broker.Reply{ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: `{}`}}}
}
