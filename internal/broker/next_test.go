package broker_test

import (
	"fmt"
	"testing"
	"time"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/session"
)

// brain_next lists the 10 claimable sessions that have waited longest,
// longest first, whatever order the broker holds them in; equal waits go by
// session id.
func TestNextListsLongestWaitingFirst(t *testing.T) {
	b, clk, p := clockedBroker(t, time.Minute)
	if _, err := b.Next(t.Context(), p, broker.Filter{}, 0); err != nil { // attach
		t.Fatal(err)
	}
	const n = 30
	for i := 1; i <= n; i++ {
		sess := fmt.Sprintf("exp12-worker-i%d", i)
		r := mustReq(msg("user", sess))
		b.Register(broker.RegisterReq{
			Session: session.Parse(sess), TaskID: 12, Route: "agent:claude-code",
			OnAbsent: "wait", Request: r, ReqHash: bodyHash(r.Raw()),
		})
		if i != 1 { // i1 and i2 arrive in the same second
			clk.Add(time.Second)
		}
	}
	sums, err := b.Next(t.Context(), p, broker.Filter{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"exp12-worker-i1", "exp12-worker-i2"}
	for i := 3; i <= 10; i++ {
		want = append(want, fmt.Sprintf("exp12-worker-i%d", i))
	}
	var got []string
	for _, s := range sums {
		got = append(got, s.Session)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("brain_next listed\n got %v\nwant %v", got, want)
	}
	if sums[0].WaitingSecs != n-1 || sums[0].WaitingSecs != sums[1].WaitingSecs || sums[9].WaitingSecs != n-9 {
		t.Errorf("waiting seconds %d, %d … %d; want %d, %d … %d", sums[0].WaitingSecs, sums[1].WaitingSecs, sums[9].WaitingSecs, n-1, n-1, n-9)
	}
}
