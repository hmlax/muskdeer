//go:build integration

package venue

import (
	"context"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"

	"github.com/hmlax/muskdeer/deer/logging"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// slideClient rests every placement and confirms every cancellation, keeping
// the venue's own orders per side so a test can see the deepest the book got.
type slideClient struct {
	*makerBatchClient
	mu      sync.Mutex
	live    map[string]domain.Side
	deepest map[domain.Side]int
	log     []string
	placed  func(call int)
	calls   int
}

func (c *slideClient) note(entry string) {
	c.log = append(c.log, entry)
	counts := make(map[domain.Side]int)
	for _, side := range c.live {
		counts[side]++
	}
	for side, count := range counts {
		c.deepest[side] = max(c.deepest[side], count)
	}
}

func (c *slideClient) SubmitQuoteBatch(_ context.Context, requests []gateway.QuoteRequest) []gateway.QuoteOutcome {
	c.mu.Lock()
	c.calls++
	call := c.calls
	results := make([]gateway.QuoteOutcome, len(requests))
	prices := make([]string, 0, len(requests))
	for i, request := range requests {
		id := uint64(c.blockedQuoteClient.calls.Add(1)) + 1000
		c.live[strconv.FormatUint(id, 10)] = request.Side
		prices = append(prices, request.Price.String())
		results[i].Result = &gateway.SubmitResult{OrderID: id, ClientID: request.ClientID, Status: native.StatusOpen}
	}
	c.note("place " + string(requests[0].Side) + " " + slices.Min(prices) + ".." + slices.Max(prices) + " " + strconv.Itoa(len(requests)))
	c.batches = append(c.batches, append([]gateway.QuoteRequest(nil), requests...))
	c.mu.Unlock()
	if c.placed != nil {
		c.placed(call)
	}
	return results
}

func (c *slideClient) CancelQuoteBatch(_ context.Context, requests []gateway.CancelRequest) []error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, request := range requests {
		delete(c.live, strconv.FormatUint(request.OrderID, 10))
	}
	c.note("cancel " + strconv.Itoa(len(requests)))
	return make([]error, len(requests))
}

// slideSetup rests an old 20-level ladder per side (bids 95 to 96.9, asks 103
// to 104.9) under a target that moved inside it (bids 99 down to 97.1, asks
// 101 up to 102.9).
func slideSetup(t *testing.T) (*Runtime, *quoteCycle, map[string]*SubmitRequest, *slideClient) {
	t.Helper()
	runtime, cycle, single, setup := batchQuoteSetup(t.Context(), t, 0)
	single.Client = setup.client
	close(single.release)
	runtime.quoteBudget = newQuoteSendBudget(maximumConcurrentQuoteSends)
	logger, err := logging.New(t.Context(), nil, logging.Identity{Service: "execution", Instance: "slice-test"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := logger.Close(); err != nil {
			t.Error(err)
		}
	})
	runtime.logger = logger
	if runtime.mailbox == nil {
		runtime.mailbox = newQuoteMailbox()
	}
	client := &slideClient{
		makerBatchClient: &makerBatchClient{blockedQuoteClient: single, started: make(chan []gateway.QuoteRequest, 64)},
		live:             make(map[string]domain.Side),
		deepest:          make(map[domain.Side]int),
	}
	runtime.client.Store(&gatewaySession{Client: client})
	cycle.fullReplacement = true
	cycle.snapshot = proto.CloneOf(cycle.snapshot)
	cycle.snapshot.ValidUntilMs = time.Now().Add(native.SnapshotAge).UnixMilli()
	plan := &pb.QuotePlan{Book: proto.CloneOf(cycle.authority.Book)}
	plan.Book.Sequence = 10
	plan.Book.Bids = []*common.VenueLevel{{Price: "99"}, {Price: "97.1"}}
	plan.Book.Asks = []*common.VenueLevel{{Price: "101"}, {Price: "102.9"}}
	wanted := make(map[string]*SubmitRequest)
	tenth := func(level int) decimal.Decimal { return decimal.NewFromInt(int64(level)).Shift(-1) }
	for level := range 20 {
		for _, side := range []domain.Side{domain.SideBuy, domain.SideSell} {
			price, old := decimal.NewFromInt(99).Sub(tenth(level)), decimal.NewFromInt(95).Add(tenth(level))
			if side == domain.SideSell {
				price, old = decimal.NewFromInt(101).Add(tenth(level)), decimal.NewFromInt(103).Add(tenth(level))
			}
			target := &common.VenueTarget{Side: string(side), Price: price.String(), Quantity: "0.1"}
			plan.Targets = append(plan.Targets, target)
			wanted[string(side)+"/"+price.String()] = &SubmitRequest{Side: side, Price: price, Quantity: decimal.RequireFromString("0.1")}
			id := strconv.Itoa(len(cycle.snapshot.Orders) + 1)
			cycle.snapshot.Orders = append(cycle.snapshot.Orders, &common.VenueOrder{
				OrderId:          id,
				ClientId:         native.InstanceClientPrefix(cycle.profile) + "old" + id,
				Side:             string(side),
				Price:            old.String(),
				Quantity:         "0.1",
				ExecutedQuantity: "0",
				Status:           native.StatusOpen,
			})
			client.live[id] = side
		}
	}
	cycle.plan, cycle.authority.Book = plan, plan.Book
	cycle.targets = quoteMaintenanceOrder(plan.Targets, cycle.snapshot)
	budget, err := runtime.store.Budget(t.Context(), setup.budget.AccountId)
	if err != nil {
		t.Fatal(err)
	}
	cycle.budget = budget
	retained, err := retainMakerQuotes(cycle.profile, cycle.snapshot, wanted, quoteSizeRefreshesPerSide)
	if err != nil {
		t.Fatal(err)
	}
	cycle.retained = retained
	return runtime, cycle, wanted, client
}

// A moved ladder slides five levels per side at a time, nearest first: each
// slice rests, then as many old levels retire (farthest first), so a side
// never holds more than its levels plus one slice instead of doubling.
func TestMakerRoundSlidesAMovedLadderFiveLevelsAtATime(t *testing.T) {
	runtime, cycle, wanted, client := slideSetup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := runtime.maintainCurrentDepth(ctx, cycle, wanted, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.Placed != 40 || result.Cancelled != 40 || result.State != native.StateRunning || cycle.reread {
		t.Fatalf("placed=%d cancelled=%d state=%s reread=%t, want the whole ladder moved on receipts", result.Placed, result.Cancelled, result.State, cycle.reread)
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.deepest[domain.SideBuy] > 25 || client.deepest[domain.SideSell] > 25 {
		t.Fatalf("deepest side %v, want at most 20 levels plus one slice of 5", client.deepest)
	}
	var places, cancels int
	for _, entry := range client.log {
		switch {
		case strings.HasPrefix(entry, "place "):
			places++
			if !strings.HasSuffix(entry, " 5") {
				t.Fatalf("place call %q, want five orders per call", entry)
			}
		case entry == "cancel 10":
			cancels++
			if places != 2*cancels {
				t.Fatalf("log %v: a slice's retirement must follow that slice's placements", client.log)
			}
		default:
			t.Fatalf("unexpected call %q in %v", entry, client.log)
		}
	}
	if places != 8 || cancels != 4 {
		t.Fatalf("log %v, want four slices of two place calls, each followed by one cancel call", client.log)
	}
	first := map[domain.Side][]string{}
	for _, batch := range client.batches[:2] {
		for _, request := range batch {
			first[request.Side] = append(first[request.Side], request.Price.String())
		}
	}
	if !slices.Equal(first[domain.SideBuy], []string{"99", "98.9", "98.8", "98.7", "98.6"}) || !slices.Equal(first[domain.SideSell], []string{"101", "101.1", "101.2", "101.3", "101.4"}) {
		t.Fatalf("first slice %v, want the five nearest levels per side", first)
	}
}

// A newer accepted price stops slicing after the slice already sent; the
// round retires against the newer target and leaves the rest pending for the
// next round instead of sending the old target's farther levels.
func TestMakerSlicingStopsWhenANewerPriceArrives(t *testing.T) {
	runtime, cycle, wanted, client := slideSetup(t)
	next := proto.CloneOf(cycle.plan)
	next.Book.Sequence++
	next.Book.ValidUntilMs = time.Now().Add(native.BookAge).UnixMilli()
	next.Book.Bids = []*common.VenueLevel{{Price: "99.5"}, {Price: "97.6"}}
	next.Book.Asks = []*common.VenueLevel{{Price: "101.5"}, {Price: "103.4"}}
	for _, target := range next.Targets {
		price := decimal.RequireFromString(target.Price).Add(decimal.RequireFromString("0.5"))
		target.Price = price.String()
	}
	var once sync.Once
	client.placed = func(int) { once.Do(func() { runtime.mailbox.offer(next) }) }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Slice and retire only: the same-round refill from the newest target
	// reads the source over RPC, which this fixture does not provide.
	if err := runtime.slideQuoteDepth(ctx, cycle, wanted); err != nil {
		t.Fatal(err)
	}
	result, err := runtime.finishQuoteDepth(ctx, cycle, wanted)
	if err != nil {
		t.Fatal(err)
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if result.Cancelled == 0 || !slices.Equal(client.log[len(client.log)-1:], []string{"cancel " + strconv.Itoa(int(result.Cancelled))}) {
		t.Fatalf("log %v cancelled=%d, want the round to retire against the newer target after its one slice", client.log, result.Cancelled)
	}
	old := 0
	for _, batch := range client.batches {
		for _, request := range batch {
			if wanted[string(request.Side)+"/"+request.Price.String()] != nil {
				old++
			}
		}
	}
	if old != 2*quoteSliceLevels || result.State == native.StateRunning {
		t.Fatalf("placed %d orders of the older target (state %s, log %v), want only the slice already sent", old, result.State, client.log)
	}
}
