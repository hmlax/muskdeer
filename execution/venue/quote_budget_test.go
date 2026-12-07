package venue

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
)

func waitQuoteOwners(t *testing.T, budget *quoteSendBudget, count int) {
	t.Helper()
	until := time.Now().Add(time.Second)
	for time.Now().Before(until) {
		budget.mu.Lock()
		got := len(budget.waiting)
		budget.mu.Unlock()
		if got == count {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("quote owner did not reach the capacity wait")
}

func TestQuoteBudgetFairOwnersCannotBeBypassedByExtraWaveSends(t *testing.T) {
	budget := newQuoteSendBudget(2)
	first, err := budget.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	second, err := budget.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer second.release()
	third := make(chan *quoteSendPermit, 1)
	go func() {
		permit, err := budget.acquire(t.Context())
		if err != nil {
			third <- nil
			return
		}
		third <- permit
	}()
	waitQuoteOwners(t, budget, 1)
	ctx, cancel := context.WithCancel(t.Context())
	fourth := make(chan error, 1)
	go func() { _, err := budget.acquire(ctx); fourth <- err }()
	waitQuoteOwners(t, budget, 2)
	if extra := first.borrow(3); extra != 0 {
		t.Fatalf("wave bypassed queued owners with %d extra permits", extra)
	}
	cancel()
	if err := <-fourth; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	first.release()
	first.release() // Release remains idempotent during cancellation cleanup.
	permit := <-third
	if permit == nil {
		t.Fatal("oldest live owner did not receive the released permit")
	}
	permit.release()
	second.release()
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if budget.active != 0 || len(budget.waiting) != 0 {
		t.Fatalf("admission leaked capacity: active=%d waiting=%d", budget.active, len(budget.waiting))
	}
}

func TestQuoteMailboxSelectsLatestIntentAndStartsDeadlineAfterOwnerAdmission(t *testing.T) {
	budget := newQuoteSendBudget(1)
	busy, err := budget.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer busy.release()
	mailbox := newQuoteMailbox()
	mailbox.offer(mailboxTestPlan(1))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stop := errors.New("observed latest intent")
	done := make(chan error, 1)
	go func() {
		done <- mailbox.runAdmitted(ctx, func() time.Duration { return time.Second }, func(ctx context.Context) (context.Context, func(), error) {
			permit, err := budget.acquire(ctx)
			if err != nil {
				return ctx, nil, err
			}
			return withQuoteSendPermit(ctx, permit), permit.release, nil
		}, func(work context.Context, plan *pb.QuotePlan) error {
			if plan.GetBook().GetSequence() != 100 {
				return errors.New("selected stale intent before admission")
			}
			deadline, ok := work.Deadline()
			if !ok || time.Until(deadline) < 900*time.Millisecond {
				return errors.New("capacity wait consumed the fresh operation deadline")
			}
			if quoteSendPermitFrom(work) == nil {
				return errors.New("worker lost its reserved SDK capacity")
			}
			return stop
		})
	}()
	waitQuoteOwners(t, budget, 1)
	for n := int64(2); n <= 100; n++ {
		mailbox.offer(mailboxTestPlan(n))
	}
	time.Sleep(110 * time.Millisecond) // A deadline created before admission would now have <900ms.
	busy.release()
	if err := <-done; !errors.Is(err, stop) {
		t.Fatal(err)
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if budget.active != 0 || len(budget.waiting) != 0 {
		t.Fatal("completed mailbox retained its admission")
	}
}

func TestFairQuoteOwnersKeepGlobalSDKBoundAndJoinEveryWave(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	budget := newQuoteSendBudget(2)
	client := &heldCancelClient{
		started: make(chan uint64, 60),
		release: make(chan struct{}),
	}
	done := make(chan error, 20)
	var owners sync.WaitGroup
	for fund := range 20 {
		owners.Add(1)
		go func() {
			defer owners.Done()
			permit, err := budget.acquire(ctx)
			if err != nil {
				done <- err
				return
			}
			defer permit.release()
			work := withQuoteSendPermit(ctx, permit)
			runtime := &Runtime{
				cfg: &venueconfig.RuntimeConfig{
					InstanceID: int64(fund + 1),
					Template:   domain.StrategyTemplateMarketMaker,
				},
				client:      &atomic.Pointer[gatewaySession]{},
				quoteBudget: budget,
			}
			runtime.client.Store(&gatewaySession{Client: client})
			var orders []*common.VenueOrder
			for number := range 3 {
				orders = append(orders, &common.VenueOrder{OrderId: strconv.Itoa(fund*3 + number + 1)})
			}
			result := &pb.QuoteResult{}
			err = runtime.cancelOrders(work, domain.LeaseToken{}, &common.VenueProfilePolicy{}, orders, result)
			if err == nil && result.Cancelled != 3 {
				err = errors.New("fund did not complete its distinct cancellation wave")
			}
			done <- err
		}()
	}
	for range 2 {
		select {
		case <-client.started:
		case <-ctx.Done():
			t.Fatal("reserved owners failed to start SDK work")
		}
	}
	if client.active.Load() != 2 || client.maximum.Load() > 2 {
		t.Fatal("global send capacity was not respected")
	}
	close(client.release)
	for range 20 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	owners.Wait()
	if client.active.Load() != 0 || client.calls.Load() != 60 || client.maximum.Load() > 2 {
		t.Fatalf("SDK sends active=%d calls=%d max=%d", client.active.Load(), client.calls.Load(), client.maximum.Load())
	}
}

func TestReservedQuoteWaveStopsUnsentSiblingsAfterAmbiguousFailure(t *testing.T) {
	budget := newQuoteSendBudget(1)
	permit, err := budget.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer permit.release()
	failure := errors.New("ambiguous SDK cancellation")
	client := &heldCancelClient{
		started: make(chan uint64, 3),
		release: make(chan struct{}),
		failure: failure,
	}
	runtime := &Runtime{
		cfg: &venueconfig.RuntimeConfig{
			InstanceID: 1,
			Template:   domain.StrategyTemplateMarketMaker,
		},
		client:      &atomic.Pointer[gatewaySession]{},
		quoteBudget: budget,
	}
	runtime.client.Store(&gatewaySession{Client: client})
	orders := []*common.VenueOrder{{OrderId: "1"}, {OrderId: "2"}, {OrderId: "3"}}
	result := &pb.QuoteResult{}
	err = runtime.cancelOrders(withQuoteSendPermit(t.Context(), permit), domain.LeaseToken{}, &common.VenueProfilePolicy{}, orders, result)
	if !errors.Is(err, failure) || client.calls.Load() != 1 || client.active.Load() != 0 || result.Cancelled != 0 {
		t.Fatalf("ambiguous wave err=%v calls=%d active=%d success=%d", err, client.calls.Load(), client.active.Load(), result.Cancelled)
	}
}

func TestQuoteTurnDoesNotStrandSDKCapacityDuringObservations(t *testing.T) {
	runtime := &Runtime{
		cfg:         &venueconfig.RuntimeConfig{OperationTimeout: time.Second},
		quoteTurns:  newQuoteSendBudget(1),
		quoteBudget: newQuoteSendBudget(4),
	}
	work, releaseTurn, err := runtime.admitMakerTurn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer releaseTurn()
	if quoteTurnPermitFrom(work) == nil || quoteSendPermitFrom(work) != nil || runtime.quoteBudget.active != 0 {
		t.Fatal("account observation stranded SDK send capacity")
	}
	send, width, releaseWave, err := runtime.reserveQuoteWave(work, 4, quoteOperationPlace, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if width != 4 || quoteSendPermitFrom(send) == nil || runtime.quoteBudget.active != 4 {
		t.Fatal("idle SDK capacity was unavailable to a ready wave")
	}
	if err := send.Err(); err != nil {
		t.Fatalf("admission context cancellation leaked into SDK parent: %v", err)
	}
	releaseWave()
	if runtime.quoteBudget.active != 0 || runtime.quoteTurns.active != 0 {
		t.Fatal("SDK or preparation capacity was retained during post-wave observation")
	}
}

func TestQuoteSDKWaitDoesNotHoldObservationAdmission(t *testing.T) {
	runtime := &Runtime{
		cfg:         &venueconfig.RuntimeConfig{OperationTimeout: time.Second},
		quoteTurns:  newQuoteSendBudget(1),
		quoteBudget: newQuoteSendBudget(1),
	}
	occupied, err := runtime.quoteBudget.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.release()
	ctx, cancel := context.WithCancel(t.Context())
	work, releaseTurn, err := runtime.admitMakerTurn(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer releaseTurn()
	done := make(chan error, 1)
	go func() {
		_, _, release, err := runtime.reserveQuoteWave(work, 1, quoteOperationPlace, time.Now().Add(time.Second))
		if release != nil {
			release()
		}
		done <- err
	}()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("blocked SDK wave result=%v", err)
		}
	}()
	waitQuoteOwners(t, runtime.quoteBudget, 1)
	next, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	_, releaseNext, err := runtime.admitMakerTurn(next)
	if err != nil {
		t.Fatalf("an SDK wait blocked the next fund's fresh observation: %v", err)
	}
	releaseNext()
}

func TestQuoteWaveReturnsCapacityToWaitingPeerAfterJoinedSubBatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	client := &heldCancelClient{
		started: make(chan uint64, 4),
		release: make(chan struct{}),
	}
	runtime := &Runtime{
		cfg: &venueconfig.RuntimeConfig{
			InstanceID: 1,
			Template:   domain.StrategyTemplateMarketMaker,
		},
		client:      &atomic.Pointer[gatewaySession]{},
		quoteBudget: newQuoteSendBudget(1),
	}
	runtime.client.Store(&gatewaySession{Client: client})
	done := make(chan error, 2)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	workers.Go(func() {
		done <- runtime.cancelQuoteWave(ctx, domain.LeaseToken{}, &common.VenueProfilePolicy{},
			[]*common.VenueOrder{{OrderId: "1"}, {OrderId: "2"}, {OrderId: "3"}}, &pb.QuoteResult{})
	})
	select {
	case id := <-client.started:
		if id != 1 {
			t.Fatal("unexpected first SDK request")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	workers.Go(func() {
		done <- runtime.cancelQuoteWave(ctx, domain.LeaseToken{}, &common.VenueProfilePolicy{},
			[]*common.VenueOrder{{OrderId: "99"}}, &pb.QuoteResult{})
	})
	waitQuoteOwners(t, runtime.quoteBudget, 1)
	close(client.release)
	select {
	case id := <-client.started:
		if id != 99 {
			t.Fatalf("completed SDK sub-batch retained capacity ahead of waiting peer: next=%d", id)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	workers.Wait()
	if client.calls.Load() != 4 || client.maximum.Load() != 1 || client.active.Load() != 0 || runtime.quoteBudget.active != 0 {
		t.Fatal("fair SDK batches leaked capacity, duplicated requests or exceeded the bound")
	}
}

type delayedQuoteDeadline struct {
	context.Context
	deadline time.Time
}

func (c delayedQuoteDeadline) Deadline() (time.Time, bool) { return c.deadline, true }

func TestQuoteBudgetRejectsExpiredDeadlineBeforeTimerDelivery(t *testing.T) {
	budget := newQuoteSendBudget(1)
	ctx := delayedQuoteDeadline{
		Context:  t.Context(),
		deadline: time.Now().Add(-time.Millisecond),
	}
	permit, err := budget.acquire(ctx)
	if permit != nil || !errors.Is(err, context.DeadlineExceeded) || budget.active != 0 {
		t.Fatalf("late timer admitted an expired request: permit=%v error=%v", permit, err)
	}
}

func TestQuoteWaveWaitCannotUseExpiredObservation(t *testing.T) {
	runtime := &Runtime{quoteBudget: newQuoteSendBudget(1)}
	occupied, err := runtime.quoteBudget.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.release()
	_, _, release, err := runtime.reserveQuoteWave(t.Context(), 4, quoteOperationPlace, time.Now().Add(30*time.Millisecond))
	if !errors.Is(err, context.DeadlineExceeded) || release != nil || runtime.quoteBudget.active != 1 {
		t.Fatalf("expired wave err=%v capacity=%d", err, runtime.quoteBudget.active)
	}
}

func TestQuoteBudgetCancelledOwnerNeverConsumesReleasedCapacity(t *testing.T) {
	for range 100 {
		budget := newQuoteSendBudget(1)
		first, err := budget.acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			permit, err := budget.acquire(ctx)
			if permit != nil {
				permit.release()
			}
			done <- err
		}()
		waitQuoteOwners(t, budget, 1)
		cancel()
		first.release()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter result=%v", err)
		}
		budget.mu.Lock()
		active, queued := budget.active, len(budget.waiting)
		budget.mu.Unlock()
		if active != 0 || queued != 0 {
			t.Fatalf("cancel/grant race leaked capacity: %d/%d", active, queued)
		}
	}
}
