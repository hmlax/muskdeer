package venue

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// Observation preparation and SDK waves use separate FIFO budgets. Preparation
// ends before waiting for the first SDK wave, and never holds send capacity.
// An SDK wave reserves its whole width in FIFO order; a nested sender that
// already holds a permit borrows spare capacity only without waiting peers.
type quoteSendBudget struct {
	mu      sync.Mutex
	limit   int
	active  int
	waiting []*quoteSendWaiter
}

type quoteSendWaiter struct {
	ctx     context.Context
	ready   chan struct{}
	weight  int
	granted bool // guarded by quoteSendBudget.mu
}

type quoteSendPermit struct {
	budget   *quoteSendBudget
	weight   int
	waited   time.Duration
	released atomic.Bool
}

type quoteSendPermitKey struct{}
type quoteTurnPermitKey struct{}

func quoteBudgetContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func newQuoteSendBudget(limit int) *quoteSendBudget {
	return &quoteSendBudget{limit: limit}
}

func (b *quoteSendBudget) acquire(ctx context.Context) (*quoteSendPermit, error) {
	return b.acquireN(ctx, 1)
}

// acquireN reserves weight permits at once, in FIFO order with every other
// owner. The weight is capped at the budget limit so a wave can always run.
func (b *quoteSendBudget) acquireN(ctx context.Context, weight int) (*quoteSendPermit, error) {
	started := time.Now()
	b.mu.Lock()
	weight = max(1, min(weight, b.limit))
	if err := quoteBudgetContextError(ctx); err != nil {
		b.mu.Unlock()
		return nil, err
	}
	if b.active+weight <= b.limit && len(b.waiting) == 0 {
		b.active += weight
		b.mu.Unlock()
		return &quoteSendPermit{budget: b, weight: weight}, nil
	}
	waiter := &quoteSendWaiter{
		ctx:    ctx,
		ready:  make(chan struct{}),
		weight: weight,
	}
	b.waiting = append(b.waiting, waiter)
	b.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-waiter.ready:
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := quoteBudgetContextError(ctx); err != nil {
		if waiter.granted {
			b.give(weight)
		} else {
			for i, candidate := range b.waiting {
				if candidate == waiter {
					copy(b.waiting[i:], b.waiting[i+1:])
					b.waiting[len(b.waiting)-1] = nil
					b.waiting = b.waiting[:len(b.waiting)-1]
					break
				}
			}
			// A heavier head leaving can let lighter owners behind it fit.
			b.give(0)
		}
		return nil, err
	}
	return &quoteSendPermit{
		budget: b,
		weight: weight,
		waited: time.Since(started),
	}, nil
}

// give is called with mu held. Only this owner closes waiter.ready, exactly once.
// Owners are served strictly in FIFO order: the head waits until its whole
// weight fits, and nobody behind it may take the capacity meanwhile.
func (b *quoteSendBudget) give(count int) {
	b.active -= count
	for len(b.waiting) > 0 {
		waiter := b.waiting[0]
		live := quoteBudgetContextError(waiter.ctx) == nil
		if live && b.active+waiter.weight > b.limit {
			return
		}
		b.waiting[0] = nil
		b.waiting = b.waiting[1:]
		if live {
			waiter.granted = true
			b.active += waiter.weight
		}
		close(waiter.ready)
	}
}

func (p *quoteSendPermit) release() {
	if !p.released.CompareAndSwap(false, true) {
		return
	}
	p.budget.mu.Lock()
	p.budget.give(p.weight)
	p.budget.mu.Unlock()
}

func (p *quoteSendPermit) borrow(wanted int) int {
	b := p.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if p.released.Load() || len(b.waiting) > 0 {
		return 0
	}
	count := min(wanted, b.limit-b.active)
	b.active += count
	return count
}

func withQuoteSendPermit(ctx context.Context, permit *quoteSendPermit) context.Context {
	return context.WithValue(ctx, quoteSendPermitKey{}, permit)
}

func quoteSendPermitFrom(ctx context.Context) *quoteSendPermit {
	permit, _ := ctx.Value(quoteSendPermitKey{}).(*quoteSendPermit)
	return permit
}

func quoteTurnPermitFrom(ctx context.Context) *quoteSendPermit {
	permit, _ := ctx.Value(quoteTurnPermitKey{}).(*quoteSendPermit)
	return permit
}

// Preparation bounds initial observations, not the subsequent target work or
// financial writer. The turn cleanup may safely call release again.
func releaseQuotePreparation(ctx context.Context) {
	if permit := quoteTurnPermitFrom(ctx); permit != nil {
		permit.release()
	}
}

func quoteWaveSize(ctx context.Context, wanted int) (int, func()) {
	permit := quoteSendPermitFrom(ctx)
	if permit == nil || wanted == 0 {
		return wanted, func() {}
	}
	extra := permit.borrow(wanted - 1)
	var once sync.Once
	return 1 + extra, func() {
		once.Do(func() {
			permit.budget.mu.Lock()
			permit.budget.give(extra)
			permit.budget.mu.Unlock()
		})
	}
}

func (r *Runtime) reserveQuoteSend(ctx context.Context) (context.Context, func(), error) {
	releaseQuotePreparation(ctx)
	if r.quoteBudget == nil {
		return ctx, func() {}, nil
	}
	if permit := quoteSendPermitFrom(ctx); permit != nil {
		if permit.budget != r.quoteBudget || permit.released.Load() {
			return ctx, nil, ErrInvalidConfig
		}
		return ctx, func() {}, nil
	}
	permit, err := r.quoteBudget.acquire(ctx)
	if err != nil {
		return ctx, nil, err
	}
	return withQuoteSendPermit(ctx, permit), permit.release, nil
}

func (r *Runtime) reserveQuoteWave(ctx context.Context, wanted int, operation string, until time.Time) (context.Context, int, func(), error) {
	if wanted > 0 {
		if permit := quoteTurnPermitFrom(ctx); permit != nil {
			// The latest target and initial observations are ready. Do not
			// block another fund's preparation during SDK waits or execution.
			permit.release()
		}
	}
	if r.quoteBudget == nil || quoteSendPermitFrom(ctx) != nil || wanted == 0 {
		width, release := quoteWaveSize(ctx, wanted)
		return ctx, width, release, nil
	}
	work, permit, err := r.acquireQuoteWave(ctx, wanted, operation, until)
	if err != nil {
		return ctx, 0, nil, err
	}
	return work, permit.weight, permit.release, nil
}

// reserveQuoteBatchWave reserves one slot per BatchPlace call: each call is
// one in-flight upstream request however many orders it carries. The wave is
// the longest prefix of at most maximumQuoteBatchWave orders whose calls fit the
// process bound. Without the shared budget, or inside an already reserved
// permit, it falls back to the per-order wave.
func (r *Runtime) reserveQuoteBatchWave(ctx context.Context, requests []gateway.QuoteRequest, operation string, until time.Time) (context.Context, int, func(), error) {
	wanted := min(maximumQuoteBatchWave, len(requests))
	if r.quoteBudget == nil || quoteSendPermitFrom(ctx) != nil || wanted == 0 {
		return r.reserveQuoteWave(ctx, min(maximumQuoteWave, wanted), operation, until)
	}
	width, calls := quoteBatchPrefix(requests, wanted, r.quoteBudget.limit)
	work, permit, err := r.acquireQuoteWave(ctx, calls, operation, until)
	if err != nil {
		return ctx, 0, nil, err
	}
	return work, width, permit.release, nil
}

// acquireQuoteWave reserves weight slots at once in FIFO order, waiting no
// later than until.
func (r *Runtime) acquireQuoteWave(ctx context.Context, weight int, operation string, until time.Time) (context.Context, *quoteSendPermit, error) {
	queue := ctx
	if !until.IsZero() {
		var cancel context.CancelFunc
		queue, cancel = context.WithDeadline(ctx, until)
		defer cancel()
	}
	finish := r.traceQuoteAdmissionStage(queue, "execution.quote.wave.admission", operation)
	releaseQuotePreparation(queue)
	// Reserve the whole wave at once. Taking one permit and borrowing the
	// rest only while nobody queued left most dw waves with a single order.
	permit, err := r.quoteBudget.acquireN(queue, weight)
	finish(err)
	if err != nil {
		return ctx, nil, err
	}
	// Acquisition used its shorter queue deadline. The SDK call keeps the
	// original parent and rechecks its unchanged source/account send window.
	return withQuoteSendPermit(ctx, permit), permit, nil
}
