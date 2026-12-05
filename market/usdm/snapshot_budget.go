package usdm

import (
	"context"
	"sync"
	"time"
)

// One pending call per symbol is owned by its REST worker. Admission is FIFO,
// including across WS reconnects; cancelled waiters reserve no future IP weight.
// The process still starts at most eight snapshot admissions per second.
type snapshotBudget struct {
	mu      sync.Mutex
	next    time.Time
	blocked time.Time
	changed chan struct{}
	waiting []*snapshotWaiter
}

type snapshotWaiter struct{ ready chan struct{} }

func newSnapshotBudget() *snapshotBudget {
	return &snapshotBudget{changed: make(chan struct{})}
}

func (b *snapshotBudget) Wait(ctx context.Context) error {
	waiter := &snapshotWaiter{ready: make(chan struct{})}
	b.mu.Lock()
	b.waiting = append(b.waiting, waiter)
	if len(b.waiting) == 1 {
		close(waiter.ready)
	}
	b.mu.Unlock()
	defer b.leave(waiter)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-waiter.ready:
	}
	for {
		b.mu.Lock()
		if err := ctx.Err(); err != nil {
			b.mu.Unlock()
			return err
		}
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			b.mu.Unlock()
			return context.DeadlineExceeded
		}
		until := b.next
		if b.blocked.After(until) {
			until = b.blocked
		}
		if !time.Now().Before(until) {
			b.next = time.Now().Add(time.Second / 8)
			b.mu.Unlock()
			return nil
		}
		changed := b.changed
		b.mu.Unlock()
		timer := time.NewTimer(time.Until(until))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (b *snapshotBudget) leave(waiter *snapshotWaiter) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, pending := range b.waiting {
		if pending != waiter {
			continue
		}
		copy(b.waiting[i:], b.waiting[i+1:])
		b.waiting[len(b.waiting)-1] = nil
		b.waiting = b.waiting[:len(b.waiting)-1]
		if i == 0 && len(b.waiting) > 0 {
			close(b.waiting[0].ready)
		}
		return
	}
}

func (b *snapshotBudget) backoff(until time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if until.After(b.blocked) {
		b.blocked = until
		close(b.changed)
		b.changed = make(chan struct{})
	}
}
