package throttle

import (
	"context"
	"testing"
	"time"
)

// An oversized request charges its full size: after a 4 MiB chunk passes a
// 100 B/s bucket, the next byte waits for the debt, not one second.
func TestOversizedRequestChargesFullSize(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	b := NewBucket(100)
	b.now = clock.now
	b.last = clock.now()
	b.tokens = b.capacity
	if _, ok := b.reserve(4 << 20); !ok {
		t.Fatal("oversized request from a full bucket must pass")
	}
	d, ok := b.reserve(1)
	if ok {
		t.Fatal("next request must wait for the oversized debt")
	}
	if d < time.Hour {
		t.Fatalf("wait after 4 MiB at 100 B/s = %v, want hours", d)
	}
}

func TestWaitCancelledContext(t *testing.T) {
	b := NewBucket(0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.Wait(ctx, 10); err == nil {
		t.Fatal("cancelled context must fail even when unlimited")
	}
}
