package venue

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "gitlab.com/himalaya/lukla-go"
	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

type makerCancelBatchClient struct {
	*heldCancelClient
	mu      sync.Mutex
	batches [][]gateway.CancelRequest
	notify  chan int
	reply   func([]gateway.CancelRequest) []error
	singles atomic.Int64
}

func (c *makerCancelBatchClient) CancelQuote(context.Context, gateway.CancelRequest) error {
	c.singles.Add(1)
	return errors.New("maker must use BatchCancel")
}

func (c *makerCancelBatchClient) CancelQuoteBatch(ctx context.Context, requests []gateway.CancelRequest) []error {
	requests = append([]gateway.CancelRequest(nil), requests...)
	c.mu.Lock()
	c.batches = append(c.batches, requests)
	c.mu.Unlock()
	c.active.Add(1)
	defer c.active.Add(-1)
	c.notify <- len(requests)
	select {
	case <-ctx.Done():
		results := make([]error, len(requests))
		for i := range results {
			results[i] = domain.ErrOutcomeUnknown
		}
		return results
	case <-c.release:
	}
	if c.reply != nil {
		return c.reply(requests)
	}
	return make([]error, len(requests))
}

func makerCancelBatchSetup(count int) (*Runtime, *common.VenueProfilePolicy, []*common.VenueOrder, *makerCancelBatchClient) {
	client := &makerCancelBatchClient{
		heldCancelClient: &heldCancelClient{release: make(chan struct{})},
		notify:           make(chan int, count+1),
	}
	runtime := &Runtime{
		cfg: &venueconfig.RuntimeConfig{
			InstanceID: 1,
			Template:   domain.StrategyTemplateMarketMaker,
		},
		client:      &atomic.Pointer[gatewaySession]{},
		quoteBudget: newQuoteSendBudget(1),
		mailbox:     newQuoteMailbox(),
	}
	runtime.client.Store(&gatewaySession{Client: client})
	profile := &common.VenueProfilePolicy{
		UserId:               1,
		FundId:               2,
		Symbol:               "BTCUSDT",
		MaximumOrderNotional: "100",
	}
	orders := make([]*common.VenueOrder, count)
	for i := range orders {
		orders[i] = &common.VenueOrder{OrderId: strconv.Itoa(i + 1)}
	}
	return runtime, profile, orders, client
}

func TestMakerBatchCancelCoversSelectedOrdersIn64ItemCalls(t *testing.T) {
	for _, count := range []int{1, 40, 64, 65, 130} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			runtime, profile, orders, client := makerCancelBatchSetup(count)
			close(client.release)
			result := &pb.QuoteResult{}
			if err := runtime.cancelOrders(t.Context(), domain.LeaseToken{}, profile, orders, result); err != nil {
				t.Fatal(err)
			}
			if int(result.Cancelled) != count || client.singles.Load() != 0 || len(client.batches) != (count+sdk.MaxBatchCancelOrders-1)/sdk.MaxBatchCancelOrders {
				t.Fatalf("cancelled=%d singles=%d batch calls=%d", result.Cancelled, client.singles.Load(), len(client.batches))
			}
			seen := 0
			for _, batch := range client.batches {
				if len(batch) > sdk.MaxBatchCancelOrders {
					t.Fatal("upstream batch limit exceeded")
				}
				for _, request := range batch {
					seen++
					if request.OrderID != uint64(seen) || request.Scope.UserID != profile.UserId || request.Scope.FundID != profile.FundId || request.Scope.Symbol != profile.Symbol {
						t.Fatal("selected order identity, scope or priority changed")
					}
				}
			}
			stats := runtime.sendStats.operations[quoteOperationCancel]
			if stats.calls != len(client.batches) || stats.orders != count {
				t.Fatalf("call/order statistics lost batch units: %+v", stats)
			}
			if active, queued := budgetState(runtime.quoteBudget); active != 0 || queued != 0 {
				t.Fatal("batch permits leaked")
			}
		})
	}
}

func TestMakerBatchCancelPartialOrLostReceiptMarksAttemptsWithoutReplay(t *testing.T) {
	for _, kind := range []string{"partial", "lost", "short", "not-dispatched"} {
		t.Run(kind, func(t *testing.T) {
			runtime, profile, orders, client := makerCancelBatchSetup(65)
			close(client.release)
			client.reply = func(requests []gateway.CancelRequest) []error {
				if kind == "short" {
					return nil
				}
				results := make([]error, len(requests))
				for i := range results {
					if kind == "not-dispatched" {
						results[i] = gateway.ErrNotDispatched
					} else if kind == "lost" || i == 1 {
						results[i] = domain.ErrOutcomeUnknown
					}
				}
				return results
			}
			result := &pb.QuoteResult{}
			err := runtime.cancelOrders(t.Context(), domain.LeaseToken{}, profile, orders, result)
			want := uint32(0)
			if kind == "partial" {
				want = 63
			}
			if err == nil || result.Cancelled != want || len(client.batches) != 1 || client.singles.Load() != 0 || client.active.Load() != 0 {
				t.Fatalf("err=%v confirmed=%d batches=%d", err, result.Cancelled, len(client.batches))
			}
			for i, order := range orders {
				_, marked := runtime.quoteCancellations.Load(order.OrderId)
				if marked != (i < 64 && kind != "not-dispatched") {
					t.Fatalf("%s order %s: pending mark=%t", kind, order.OrderId, marked)
				}
			}
		})
	}
}

func TestMakerBatchCancelHoldsOneCallPermitAndJoinsCancellation(t *testing.T) {
	runtime, profile, orders, client := makerCancelBatchSetup(64)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := &pb.QuoteResult{}
	done := make(chan error, 1)
	go func() { done <- runtime.cancelOrders(ctx, domain.LeaseToken{}, profile, orders, result) }()
	select {
	case width := <-client.notify:
		if width != 64 {
			t.Errorf("first batch width=%d", width)
		}
	case <-time.After(time.Second):
		cancel()
		t.Fatalf("batch never admitted: %v", <-done)
	}
	if active, _ := budgetState(runtime.quoteBudget); active != 1 {
		t.Errorf("64 cancellations occupied %d call permits", active)
	}
	cancel()
	if err := <-done; !errors.Is(err, domain.ErrOutcomeUnknown) || result.Cancelled != 0 || client.active.Load() != 0 {
		t.Fatalf("writer returned before cancellation joined: %v", err)
	}
	if active, queued := budgetState(runtime.quoteBudget); active != 0 || queued != 0 {
		t.Fatal("batch permit leaked on cancellation")
	}
}

func TestMakerBatchCancelRetirementRechecksNewestPriceBetweenCalls(t *testing.T) {
	runtime, profile, orders, client := makerCancelBatchSetup(65)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	plan := mailboxTestPlan(10)
	plan.Targets[0].Side = string(domain.SideBuy)
	cycle := &quoteCycle{
		profile:  profile,
		plan:     plan,
		retained: &quoteRetention{},
		snapshot: &common.VenueSnapshot{ValidUntilMs: time.Now().Add(time.Second).UnixMilli()},
		result:   &pb.QuoteResult{},
	}
	done := make(chan error, 1)
	go func() { done <- runtime.cancelQuoteRetirements(ctx, cycle, orders) }()
	select {
	case width := <-client.notify:
		if width != 64 {
			t.Errorf("retirement still split at %d", width)
		}
	case <-ctx.Done():
		t.Fatalf("no retirement batch: %v", <-done)
	}
	next := proto.CloneOf(plan)
	next.Book.Sequence++
	next.Targets[0].Price = "97"
	runtime.mailbox.offer(next)
	close(client.release)
	if err := <-done; err != nil || len(client.batches) != 1 || len(cycle.retired) != 64 || !cycle.retained.pending {
		t.Fatalf("stale retirement continued or confirmed IDs lost: %v retired=%d", err, len(cycle.retired))
	}
}

func TestMakerBatchCancelSingleAndQueuedDeadlineKeepTheSameContract(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(strconv.FormatBool(blocked), func(t *testing.T) {
			runtime, profile, orders, client := makerCancelBatchSetup(1)
			close(client.release)
			var held *quoteSendPermit
			if blocked {
				var err error
				held, err = runtime.quoteBudget.acquire(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer held.release()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			if !blocked {
				if err := runtime.cancelOne(ctx, domain.LeaseToken{}, profile, orders[0]); err != nil || len(client.batches) != 1 || client.singles.Load() != 0 {
					t.Fatalf("single cancellation fell back: %v", err)
				}
				return
			}
			result := &pb.QuoteResult{}
			err := runtime.cancelOrders(ctx, domain.LeaseToken{}, profile, orders, result)
			if !errors.Is(err, context.DeadlineExceeded) || len(client.batches) != 0 || result.Cancelled != 0 {
				t.Fatalf("queue wait extended deadline or dispatched: %v", err)
			}
		})
	}
}
