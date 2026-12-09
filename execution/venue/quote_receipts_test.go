package venue

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"

	"github.com/hmlax/muskdeer/deer/logging"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// receiptRoundClient counts account reads and records cancellations. Its read
// returns what the venue would show after this round's placements.
type receiptRoundClient struct {
	gateway.Client
	reads     atomic.Int64
	observed  *common.VenueSnapshot
	mu        sync.Mutex
	cancelled []uint64
	// The market-only read (see quote_view_test.go) answers market, or
	// marketErr, and counts its calls in markets.
	markets   atomic.Int64
	market    *common.VenueMarket
	marketErr error
}

func (c *receiptRoundClient) Read(context.Context, gateway.Scope) (*gateway.Observation, error) {
	c.reads.Add(1)
	return &gateway.Observation{Snapshot: proto.CloneOf(c.observed)}, nil
}

func (c *receiptRoundClient) SubmitQuote(context.Context, gateway.QuoteRequest) (*gateway.SubmitResult, error) {
	return nil, errors.New("retirement must not place orders")
}

func (c *receiptRoundClient) CancelQuote(_ context.Context, request gateway.CancelRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancelled = append(c.cancelled, request.OrderID)
	return nil
}

func (c *receiptRoundClient) cancellations() []uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Sorted(slices.Values(c.cancelled))
}

type receiptRound struct {
	runtime *Runtime
	client  *receiptRoundClient
	cycle   *quoteCycle
	wanted  map[string]*SubmitRequest
	before  *common.VenueSnapshot
}

func receiptOrder(profile *common.VenueProfilePolicy, id, client string, side domain.Side, price string) *common.VenueOrder {
	return &common.VenueOrder{
		OrderId:          id,
		ClientId:         native.InstanceClientPrefix(profile) + client,
		Side:             string(side),
		Price:            price,
		Quantity:         "0.1",
		ExecutedQuantity: "0",
		Status:           native.StatusOpen,
	}
}

// newReceiptRound builds a round that placed a one-level ladder (buy 99, sell
// 101) over a stale one (buy 97, sell 103) and is about to retire.
func newReceiptRound(t *testing.T, receipt func(placement int, result *gateway.SubmitResult)) *receiptRound {
	t.Helper()
	logger, err := logging.New(t.Context(), nil, logging.Identity{Service: "execution", Instance: "quote-receipts-test"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := logger.Close(); err != nil {
			t.Error(err)
		}
	})
	profile := &common.VenueProfilePolicy{
		UserId:               1,
		FundId:               1,
		Symbol:               "BTCUSDT",
		StrategyInstanceId:   1,
		MaximumOrderNotional: "100",
		Leverage:             10,
		PriceTick:            "1",
		QuantityStep:         "0.1",
	}
	now := time.Now()
	before := &common.VenueSnapshot{
		Scope:        &common.VenueScope{UserId: 1, FundId: 1, Symbol: "BTCUSDT"},
		Market:       &common.VenueMarket{PriceTick: "1", QuantityStep: "0.1", MaximumLeverage: 20, MarkPrice: "100", WorstFeeRate: "0.001"},
		Available:    "100",
		StartedAtMs:  now.UnixMilli(),
		ObservedAtMs: now.UnixMilli(),
		ValidUntilMs: now.Add(2 * time.Second).UnixMilli(),
		Orders: []*common.VenueOrder{
			receiptOrder(profile, "1", "old-bid", domain.SideBuy, "97"),
			receiptOrder(profile, "2", "old-ask", domain.SideSell, "103"),
		},
	}
	plan := mailboxTestPlan(10)
	plan.Targets = []*common.VenueTarget{
		{Side: string(domain.SideBuy), Price: "99", Quantity: "0.1"},
		{Side: string(domain.SideSell), Price: "101", Quantity: "0.1"},
	}
	wanted := map[string]*SubmitRequest{
		"BUY/99":   {Side: domain.SideBuy, Price: decimal.NewFromInt(99), Quantity: decimal.RequireFromString("0.1")},
		"SELL/101": {Side: domain.SideSell, Price: decimal.NewFromInt(101), Quantity: decimal.RequireFromString("0.1")},
	}
	observed := proto.CloneOf(before)
	observed.StartedAtMs, observed.ValidUntilMs = now.Add(500*time.Millisecond).UnixMilli(), now.Add(2500*time.Millisecond).UnixMilli()
	observed.Orders = append(observed.Orders,
		receiptOrder(profile, "11", "new-bid", domain.SideBuy, "99"),
		receiptOrder(profile, "12", "new-ask", domain.SideSell, "101"))
	client := &receiptRoundClient{observed: observed}
	runtime := &Runtime{
		cfg:     &venueconfig.RuntimeConfig{InstanceID: 1, Template: domain.StrategyTemplateMarketMaker},
		logger:  logger,
		mailbox: newQuoteMailbox(),
		client:  &atomic.Pointer[gatewaySession]{},
	}
	runtime.client.Store(&gatewaySession{Client: client})
	cycle := &quoteCycle{
		profile:         profile,
		plan:            plan,
		fullReplacement: true,
		targets:         plan.Targets,
		snapshot:        proto.CloneOf(before),
		retained:        &quoteRetention{orders: make(map[string]bool), targets: make(map[string]bool)},
		result:          &pb.QuoteResult{State: native.StateRecovering, Placed: 2},
		authority:       LiveAuthority{Book: plan.Book},
	}
	for i, placed := range []struct {
		id     uint64
		client string
		side   domain.Side
		price  int64
	}{{11, "new-bid", domain.SideBuy, 99}, {12, "new-ask", domain.SideSell, 101}} {
		request := gateway.QuoteRequest{
			Scope:    gateway.Scope{UserID: 1, FundID: 1, Symbol: "BTCUSDT"},
			ClientID: native.InstanceClientPrefix(profile) + placed.client,
			Side:     placed.side,
			Price:    decimal.NewFromInt(placed.price),
			Quantity: decimal.RequireFromString("0.1"),
			Leverage: 10,
		}
		result := &gateway.SubmitResult{OrderID: placed.id, ClientID: request.ClientID, Status: native.StatusOpen}
		if receipt != nil {
			receipt(i, result)
		}
		cycle.placed = append(cycle.placed, quotePlacement{request: request, receipt: result})
		cycle.admitted = append(cycle.admitted, plan.Targets[i])
	}
	return &receiptRound{runtime: runtime, client: client, cycle: cycle, wanted: wanted, before: before}
}

// Receipts that show every placement resting unchanged stand in for the
// account re-read: retirement counts them toward the depth floor and cancels
// the stale ladder at once, on the round's own observation window.
func TestMakerRetiresOnRestingReceiptsWithoutRereadingTheAccount(t *testing.T) {
	round := newReceiptRound(t, nil)
	if _, err := round.runtime.finishQuoteDepth(t.Context(), round.cycle, round.wanted); err != nil {
		t.Fatal(err)
	}
	cycle := round.cycle
	if reads := round.client.reads.Load(); reads != 0 || cycle.reread {
		t.Fatalf("account reads=%d reread=%t, want resting receipts to replace the re-read", reads, cycle.reread)
	}
	if got := round.client.cancellations(); !slices.Equal(got, []uint64{1, 2}) || cycle.result.Cancelled != 2 {
		t.Fatalf("cancelled=%v (%d), want both stale orders once the new ladder rests", got, cycle.result.Cancelled)
	}
	if !cycle.retained.targets["BUY/99"] || !cycle.retained.targets["SELL/101"] || cycle.retained.pending {
		t.Fatalf("retained=%v pending=%t, want the resting receipts to fill both targets", cycle.retained.targets, cycle.retained.pending)
	}
	if len(cycle.admitted) != 0 || len(cycle.placed) != 0 {
		t.Fatalf("admitted=%d placed=%d, want the receipts folded into the round's view once", len(cycle.admitted), len(cycle.placed))
	}
	view := cycle.snapshot
	if view.StartedAtMs != round.before.StartedAtMs || view.ValidUntilMs != round.before.ValidUntilMs {
		t.Fatalf("view window %d..%d, want the round's own observation %d..%d", view.StartedAtMs, view.ValidUntilMs, round.before.StartedAtMs, round.before.ValidUntilMs)
	}
	// 20 notional at 10x: margin 2 plus 20 x 0.001 worst fee.
	if view.Available != "97.98" {
		t.Fatalf("available=%s, want 100 less the resting placements' margin 2.02", view.Available)
	}
	ids := make([]string, 0, len(view.Orders))
	for _, order := range view.Orders {
		ids = append(ids, order.OrderId)
	}
	if !slices.Equal(ids, []string{"1", "2", "11", "12"}) || len(round.before.Orders) != 2 {
		t.Fatalf("view orders=%v, want the observation plus both receipts", ids)
	}
}

// Anything short of a resting, unexecuted receipt for every placement keeps
// the original re-read, as does an observation too old to carry retirement
// and a same-round refill.
func TestMakerRereadsWhenReceiptsCannotStandInForTheAccount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		receipt func(int, *gateway.SubmitResult)
		round   func(*receiptRound)
	}{
		{name: "partially filled", receipt: func(i int, r *gateway.SubmitResult) {
			if i == 0 {
				r.Status, r.Executed = native.StatusPartial, true
			}
		}},
		{name: "executed", receipt: func(i int, r *gateway.SubmitResult) { r.Executed = i == 1 }},
		{name: "filled", receipt: func(i int, r *gateway.SubmitResult) {
			if i == 1 {
				r.Status, r.Executed = native.StatusFilled, true
			}
		}},
		{name: "no status", receipt: func(i int, r *gateway.SubmitResult) {
			if i == 0 {
				r.Status = ""
			}
		}},
		{name: "foreign client", receipt: func(i int, r *gateway.SubmitResult) {
			if i == 0 {
				r.ClientID += "x"
			}
		}},
		{name: "missing receipt", round: func(r *receiptRound) { r.cycle.placed = r.cycle.placed[:1] }},
		{name: "known order", receipt: func(i int, r *gateway.SubmitResult) {
			if i == 0 {
				r.OrderID = 1
			}
		}},
		{name: "short window", round: func(r *receiptRound) {
			r.cycle.snapshot.ValidUntilMs = time.Now().Add(receiptViewMinimumValidity - 200*time.Millisecond).UnixMilli()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			round := newReceiptRound(t, tc.receipt)
			if tc.round != nil {
				tc.round(round)
			}
			if _, err := round.runtime.finishQuoteDepth(t.Context(), round.cycle, round.wanted); err != nil {
				t.Fatal(err)
			}
			if reads := round.client.reads.Load(); reads != 1 || !round.cycle.reread {
				t.Fatalf("account reads=%d reread=%t, want the original re-read", reads, round.cycle.reread)
			}
			if round.cycle.snapshot.ValidUntilMs != round.client.observed.ValidUntilMs {
				t.Fatal("retirement did not use the re-read observation")
			}
			if got := round.client.cancellations(); !slices.Equal(got, []uint64{1, 2}) {
				t.Fatalf("cancelled=%v, want the stale ladder retired against the re-read", got)
			}
		})
	}
}

// The view never lends margin: resting placements take theirs from the
// observed balance, which stays at zero rather than going negative.
func TestReceiptViewTakesPlacedMarginFromAvailable(t *testing.T) {
	round := newReceiptRound(t, nil)
	round.cycle.snapshot.Available = "1"
	view, ok := placedQuoteSnapshot(round.cycle)
	if !ok || view.Available != "0" {
		t.Fatalf("view ok=%t available=%v, want 0 once 2.02 margin exceeds the 1 observed", ok, view.GetAvailable())
	}
	if round.cycle.snapshot.Available != "1" || len(round.cycle.snapshot.Orders) != 2 {
		t.Fatal("building the view mutated the round's observation")
	}
}
