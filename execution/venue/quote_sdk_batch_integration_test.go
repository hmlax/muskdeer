//go:build integration

package venue

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	model "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

type makerBatchClient struct {
	*blockedQuoteClient
	mu      sync.Mutex
	batches [][]gateway.QuoteRequest
	started chan []gateway.QuoteRequest
	reply   func([]gateway.QuoteRequest) []gateway.QuoteOutcome
	singles atomic.Int64
}

func (c *makerBatchClient) SubmitQuote(context.Context, gateway.QuoteRequest) (*gateway.SubmitResult, error) {
	c.singles.Add(1)
	return nil, errors.New("maker must use batch SDK")
}

func (c *makerBatchClient) SubmitQuoteBatch(ctx context.Context, requests []gateway.QuoteRequest) []gateway.QuoteOutcome {
	requests = append([]gateway.QuoteRequest(nil), requests...)
	c.mu.Lock()
	c.batches = append(c.batches, requests)
	c.mu.Unlock()
	c.active.Add(int64(len(requests)))
	defer c.active.Add(-int64(len(requests)))
	c.started <- requests
	select {
	case <-c.release:
	case <-ctx.Done():
	}
	if c.reply != nil {
		return c.reply(requests)
	}
	results := make([]gateway.QuoteOutcome, len(requests))
	for i, request := range requests {
		if ctx.Err() != nil {
			results[i].Err = domain.ErrOutcomeUnknown
			continue
		}
		results[i].Result = &gateway.SubmitResult{
			OrderID:  uint64(c.calls.Add(1)),
			ClientID: request.ClientID,
		}
	}
	return results
}

func makerBatchSetup(t *testing.T, count int) (*Runtime, *quoteCycle, *makerBatchClient) {
	t.Helper()
	runtime, cycle, single, _ := batchQuoteSetup(t.Context(), t, count)
	runtime.quoteBudget = newQuoteSendBudget(maximumConcurrentQuoteSends)
	client := &makerBatchClient{
		blockedQuoteClient: single,
		started:            make(chan []gateway.QuoteRequest, count+1),
	}
	runtime.client.Store(&gatewaySession{Client: client})
	return runtime, cycle, client
}

func TestMakerSDKBatchGroupsDirectionsAndPreservesPriceOrder(t *testing.T) {
	runtime, cycle, client := makerBatchSetup(t, 16)
	close(client.release)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := runtime.fillQuoteDepth(ctx, cycle); err != nil {
		t.Fatal(err)
	}
	// One wave carries the whole two-sided ladder: one BatchPlace call per side.
	if cycle.result.Placed != 16 || client.singles.Load() != 0 || len(client.batches) != 2 {
		t.Fatalf("placed=%d single calls=%d batch calls=%d", cycle.result.Placed, client.singles.Load(), len(client.batches))
	}
	seen := make(map[string]bool)
	for _, batch := range client.batches {
		if len(batch) != 8 {
			t.Fatalf("unexpected SDK batch size %d", len(batch))
		}
		previous := batch[0].Price
		for _, request := range batch {
			if seen[request.ClientID] || request.Scope != batch[0].Scope || request.Side != batch[0].Side || request.Leverage != batch[0].Leverage ||
				request.Side == domain.SideBuy && request.Price.GreaterThan(previous) || request.Side == domain.SideSell && request.Price.LessThan(previous) {
				t.Fatalf("identity, batch scope or near-to-far order changed: %+v", request)
			}
			seen[request.ClientID] = true
			previous = request.Price
		}
	}
	if len(seen) != 16 || runtime.quoteBudget.active != 0 {
		t.Fatalf("identities=%d reserved=%d", len(seen), runtime.quoteBudget.active)
	}
	// QUOTE_SEND_STATS counts each call and one pool wait for the one wave.
	place := runtime.sendStats.operations[quoteOperationPlace]
	if place == nil || place.calls != 2 || place.orders != 16 || place.outcomes["ok"] != 2 || len(place.pool.values) != 1 {
		t.Fatalf("send stats = %+v", place)
	}
}

func TestMakerSDKBatchPartialFailureJoinsOtherDirectionWithoutRetry(t *testing.T) {
	runtime, cycle, client := makerBatchSetup(t, 16)
	client.reply = func(requests []gateway.QuoteRequest) []gateway.QuoteOutcome {
		results := make([]gateway.QuoteOutcome, len(requests))
		for i, request := range requests {
			results[i].Result = &gateway.SubmitResult{
				OrderID:  uint64(i + 1),
				ClientID: request.ClientID,
			}
		}
		if requests[0].Side == domain.SideBuy {
			results[0].Err = domain.ErrOutcomeUnknown
		}
		return results
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runtime.fillQuoteDepth(ctx, cycle) }()
	total := 0
	for range 2 {
		select {
		case requests := <-client.started:
			total += len(requests)
		case <-ctx.Done():
			t.Fatal("both directions were not dispatched concurrently")
		}
	}
	// Sixteen orders in two directional BatchPlace calls hold one slot per call.
	if total != 16 || runtime.quoteBudget.active != 2 {
		t.Fatalf("wave orders=%d reserved=%d, want 16 orders on 2 call slots", total, runtime.quoteBudget.active)
	}
	select {
	case err := <-done:
		t.Fatalf("writer returned before both batch owners joined: %v", err)
	default:
	}
	close(client.release)
	if err := <-done; !errors.Is(err, domain.ErrOutcomeUnknown) || cycle.result.Placed != 15 || len(client.batches) != 2 || client.singles.Load() != 0 || client.active.Load() != 0 || runtime.quoteBudget.active != 0 {
		t.Fatalf("err=%v placed=%d batches=%d singles=%d active=%d permits=%d", err, cycle.result.Placed, len(client.batches), client.singles.Load(), client.active.Load(), runtime.quoteBudget.active)
	}
}

func TestMakerSDKBatchCancellationAndMalformedReceiptsNeverFallback(t *testing.T) {
	for _, scenario := range []string{"cancel", "missing", "identity", "rejected"} {
		t.Run(scenario, func(t *testing.T) {
			runtime, cycle, client := makerBatchSetup(t, 1)
			if scenario != "cancel" {
				close(client.release)
				client.reply = func(_ []gateway.QuoteRequest) []gateway.QuoteOutcome {
					if scenario == "missing" {
						return nil
					}
					if scenario == "rejected" {
						return []gateway.QuoteOutcome{{Err: gateway.ErrQuoteRejected}}
					}
					return []gateway.QuoteOutcome{{Result: &gateway.SubmitResult{
						OrderID:  100,
						ClientID: "foreign-identity",
					}}}
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- runtime.fillQuoteDepth(ctx, cycle) }()
			select {
			case <-client.started:
			case <-ctx.Done():
				t.Fatal("batch was not dispatched")
			}
			if scenario == "cancel" {
				cancel()
			}
			err := <-done
			if err == nil || cycle.result.Placed != 0 || client.singles.Load() != 0 || len(client.batches) != 1 || runtime.quoteBudget.active != 0 {
				t.Fatalf("err=%v placed=%d singles=%d batches=%d reserved=%d", err, cycle.result.Placed, client.singles.Load(), len(client.batches), runtime.quoteBudget.active)
			}
			if scenario == "rejected" && safeReason(err) != reasonQuoteRejected || scenario != "rejected" && !errors.Is(err, domain.ErrOutcomeUnknown) {
				t.Fatalf("incorrect receipt classification: %v", err)
			}
		})
	}
}

func TestMakerSingleReplacementAlsoUsesBatchSDK(t *testing.T) {
	runtime, cycle, client := makerBatchSetup(t, 1)
	close(client.release)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := runtime.submitDirectQuote(ctx, cycle, cycle.targets[0]); err != nil {
		t.Fatal(err)
	}
	if client.singles.Load() != 0 || len(client.batches) != 1 || len(client.batches[0]) != 1 || !client.batches[0][0].Quantity.Equal(decimal.RequireFromString("0.1")) {
		t.Fatalf("single replacement bypassed batch SDK: singles=%d batches=%v", client.singles.Load(), client.batches)
	}
}

func TestMakerSDKBatchChecksCurrentConfigBetweenWaves(t *testing.T) {
	for _, stopBefore := range []bool{true, false} {
		t.Run(strconv.FormatBool(stopBefore), func(t *testing.T) {
			// One more wave than a single BatchPlace wave can carry.
			runtime, cycle, client := makerBatchSetup(t, maximumQuoteBatchWave+8)
			close(client.release)
			stop := func() {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				var row model.StrategyInstance
				if err := runtime.db.WithContext(ctx).Model(&row).Where("id = ?", runtime.cfg.InstanceID).First(&row).Error; err != nil {
					t.Error(err)
					return
				}
				if _, err := instanceconfig.ManageConfigured(ctx, runtime.db, instanceconfig.ManagementWrite{
					Operation:              instanceconfig.ManagementStop,
					Subject:                "batch-test",
					RequestID:              "batch-test-stop-instance",
					ID:                     row.Id,
					ExpectedRevision:       row.Revision,
					ExpectedControlVersion: row.RequestedConfigVersion,
				}); err != nil {
					t.Error(err)
				}
			}
			if stopBefore {
				stop()
			}
			var once sync.Once
			client.reply = func(requests []gateway.QuoteRequest) []gateway.QuoteOutcome {
				once.Do(stop)
				results := make([]gateway.QuoteOutcome, len(requests))
				for i, request := range requests {
					results[i].Result = &gateway.SubmitResult{
						OrderID:  uint64(i + 1),
						ClientID: request.ClientID,
					}
				}
				return results
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			err := runtime.fillQuoteDepth(ctx, cycle)
			want := uint32(maximumQuoteBatchWave)
			if stopBefore {
				want = 0
			}
			if !errors.Is(err, native.ErrInvalid) || cycle.result.Placed != want || client.singles.Load() != 0 || runtime.quoteBudget.active != 0 {
				t.Fatalf("stopBefore=%t err=%v placed=%d wanted=%d singles=%d permits=%d", stopBefore, err, cycle.result.Placed, want, client.singles.Load(), runtime.quoteBudget.active)
			}
		})
	}
}

func TestMakerSDKBatchOptionalRefreshStillCountsEachOrder(t *testing.T) {
	runtime, cycle, client := makerBatchSetup(t, 8)
	runtime.quoteRefreshSlots = make(chan struct{}, maximumOptionalQuoteSends)
	cycle.bridgeSlots = 1
	for i, target := range cycle.targets {
		cycle.snapshot.Orders = append(cycle.snapshot.Orders, &common.VenueOrder{
			OrderId:          strconv.Itoa(i + 1),
			ClientId:         native.InstanceClientPrefix(cycle.profile) + strconv.Itoa(i),
			Side:             target.Side,
			Price:            target.Price,
			Quantity:         target.Quantity,
			ExecutedQuantity: "0",
			Status:           native.StatusOpen,
		})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var requests []gateway.QuoteRequest
	for _, target := range cycle.targets {
		request, err := runtime.prepareDirectQuote(ctx, cycle, target)
		if err != nil {
			t.Fatal(err)
		}
		requests = append(requests, request)
	}
	done := make(chan error, 1)
	go func() { done <- runtime.sendQuoteWave(ctx, cycle, requests) }()
	total := 0
	for total < maximumOptionalQuoteSends {
		select {
		case requests := <-client.started:
			total += len(requests)
		case <-ctx.Done():
			t.Fatal("optional batch did not start")
		}
	}
	if total != maximumOptionalQuoteSends || len(runtime.quoteRefreshSlots) != maximumOptionalQuoteSends {
		t.Fatalf("optional orders=%d slots=%d", total, len(runtime.quoteRefreshSlots))
	}
	close(client.release)
	if err := <-done; err != nil || cycle.result.Placed != maximumOptionalQuoteSends || !cycle.retained.pending || len(runtime.quoteRefreshSlots) != 0 || runtime.quoteBudget.active != 0 {
		t.Fatalf("err=%v placed=%d pending=%t refresh slots=%d permits=%d", err, cycle.result.Placed, cycle.retained.pending, len(runtime.quoteRefreshSlots), runtime.quoteBudget.active)
	}
}
