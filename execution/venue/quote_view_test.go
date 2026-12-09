package venue

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// ReadQuoteMarket lets the receipt round's client serve the market-only read
// that rounds carrying their account view make.
func (c *receiptRoundClient) ReadQuoteMarket(context.Context, gateway.Scope) (*common.VenueMarket, error) {
	c.markets.Add(1)
	if c.marketErr != nil {
		return nil, c.marketErr
	}
	return proto.CloneOf(c.market), nil
}

// viewOrderIDs lists a snapshot's order IDs in order.
func viewOrderIDs(snapshot *common.VenueSnapshot) []string {
	ids := make([]string, 0, len(snapshot.GetOrders()))
	for _, order := range snapshot.GetOrders() {
		ids = append(ids, order.OrderId)
	}
	return ids
}

// finishedViewRound is the receipt round run to its end as the direct maker
// runs it: it placed the new ladder (buy 99, sell 101), retired the stale one
// (orders 1 and 2) on resting receipts, and may keep its view.
func finishedViewRound(t *testing.T, receipt func(int, *gateway.SubmitResult)) *receiptRound {
	t.Helper()
	round := newReceiptRound(t, receipt)
	round.cycle.viewUntimed = true
	round.client.market = &common.VenueMarket{PriceTick: "1", QuantityStep: "0.1", MaximumLeverage: 20, MarkPrice: "101", WorstFeeRate: "0.001"}
	if _, err := round.runtime.finishQuoteDepth(t.Context(), round.cycle, round.wanted); err != nil {
		t.Fatal(err)
	}
	return round
}

// nextViewRound starts the following round on the same instance.
func nextViewRound(t *testing.T, round *receiptRound, profile *common.VenueProfilePolicy) quoteRoundView {
	t.Helper()
	view, err := round.runtime.quoteRoundSnapshot(t.Context(), profile, domain.LeaseToken{}, round.cycle.plan, round.cycle.authority.Book)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

// A round that ends cleanly keeps its view: the observation plus the resting
// receipts, less the acknowledged cancellations and the placements' margin.
// The next round starts from it with a market read only, no account read.
func TestMakerCarriesItsViewIntoTheNextRound(t *testing.T) {
	round := finishedViewRound(t, nil)
	round.runtime.keepQuoteView(round.cycle)
	held := round.runtime.quoteView.Load()
	if held == nil {
		t.Fatal("a clean round kept no view")
	}
	if ids := viewOrderIDs(held.snapshot); !slices.Equal(ids, []string{"11", "12"}) || held.snapshot.Available != "97.98" {
		t.Fatalf("kept orders=%v available=%s, want the new ladder and 100 less its 2.02 margin", ids, held.snapshot.Available)
	}
	pending := 0
	round.runtime.quoteCancellations.Range(func(any, any) bool { pending++; return true })
	if pending != 0 {
		t.Fatalf("%d cancellation marks left after acknowledged cancellations", pending)
	}

	round.runtime.lastObservation.Store(time.Now().Add(-10 * time.Second).UnixMilli())
	reads := round.client.reads.Load()
	view := nextViewRound(t, round, round.cycle.profile)
	if got := round.client.reads.Load() - reads; got != 0 || !view.carried {
		t.Fatalf("account reads=%d carried=%t, want the next round to start from the kept view", got, view.carried)
	}
	if markets := round.client.markets.Load(); markets != 1 || view.snapshot.GetMarket().GetMarkPrice() != "101" {
		t.Fatalf("market reads=%d mark=%s, want the market refreshed once", markets, view.snapshot.GetMarket().GetMarkPrice())
	}
	if ids := viewOrderIDs(view.snapshot); !slices.Equal(ids, []string{"11", "12"}) || view.snapshot.Available != "97.98" {
		t.Fatalf("round view orders=%v available=%s, want the kept view", ids, view.snapshot.Available)
	}
	if held.snapshot.GetMarket().GetMarkPrice() != "100" {
		t.Fatal("the round changed the kept view in place")
	}
	if round.runtime.quoteView.Load() != nil {
		t.Fatal("the round left its view in place; a failed round must leave none")
	}
	if !round.runtime.hasFreshObservation() {
		t.Fatal("a round on the kept view did not count as the writer observing")
	}
}

// Only a view kept by the round just before, under the same account policy,
// with no write by anyone else since and margin to spare, replaces the read.
func TestMakerReadsTheAccountWithoutAUsableView(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *receiptRound) *common.VenueProfilePolicy
	}{
		{name: "no view yet", setup: func(_ *testing.T, r *receiptRound) *common.VenueProfilePolicy {
			r.runtime.quoteView.Store(nil)
			return r.cycle.profile
		}},
		{name: "already taken", setup: func(t *testing.T, r *receiptRound) *common.VenueProfilePolicy {
			if view := nextViewRound(t, r, r.cycle.profile); !view.carried {
				t.Fatal("the first round after a clean one did not carry its view")
			}
			return r.cycle.profile
		}},
		{name: "written outside the round", setup: func(_ *testing.T, r *receiptRound) *common.VenueProfilePolicy {
			r.runtime.dropQuoteView()
			return r.cycle.profile
		}},
		{name: "policy changed", setup: func(_ *testing.T, r *receiptRound) *common.VenueProfilePolicy {
			profile := proto.CloneOf(r.cycle.profile)
			profile.MaximumOrderNotional = "200"
			return profile
		}},
		{name: "leverage changed", setup: func(_ *testing.T, r *receiptRound) *common.VenueProfilePolicy {
			profile := proto.CloneOf(r.cycle.profile)
			profile.Leverage = 5
			return profile
		}},
		{name: "thin balance", setup: func(_ *testing.T, r *receiptRound) *common.VenueProfilePolicy {
			// The ladder's 20 notional at 10x costs 2.02; twice that is 4.04.
			r.runtime.quoteView.Load().snapshot.Available = "4.03"
			return r.cycle.profile
		}},
		{name: "no market-only read", setup: func(_ *testing.T, r *receiptRound) *common.VenueProfilePolicy {
			r.runtime.client.Store(&gatewaySession{Client: struct{ gateway.Client }{r.client}})
			return r.cycle.profile
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			round := finishedViewRound(t, nil)
			round.runtime.keepQuoteView(round.cycle)
			profile := tc.setup(t, round)
			reads := round.client.reads.Load()
			view := nextViewRound(t, round, profile)
			if got := round.client.reads.Load() - reads; got != 1 || view.carried {
				t.Fatalf("account reads=%d carried=%t, want the round to read the account", got, view.carried)
			}
			if view.snapshot.GetStartedAtMs() != round.client.observed.StartedAtMs {
				t.Fatal("the round did not start from the account read")
			}
		})
	}
}

// A market read failure fails the round as a failed full read did; the view
// is gone, so protection and the next round read the account.
func TestMakerRoundOnAKeptViewFailsWithItsMarketRead(t *testing.T) {
	round := finishedViewRound(t, nil)
	round.runtime.keepQuoteView(round.cycle)
	round.client.marketErr = errors.New("market unavailable")
	if _, err := round.runtime.quoteRoundSnapshot(t.Context(), round.cycle.profile, domain.LeaseToken{}, round.cycle.plan, round.cycle.authority.Book); err == nil {
		t.Fatal("a failed market read started the round")
	}
	if round.runtime.quoteView.Load() != nil || round.client.reads.Load() != 0 {
		t.Fatal("a failed market read left the view or read the account in its place")
	}
	round.client.market.PriceTick = "2"
	round.client.marketErr = nil
	round.runtime.keepQuoteView(round.cycle)
	if _, err := round.runtime.quoteRoundSnapshot(t.Context(), round.cycle.profile, domain.LeaseToken{}, round.cycle.plan, round.cycle.authority.Book); !errors.Is(err, native.ErrInvalid) {
		t.Fatalf("market rules that no longer match the profile: %v", err)
	}
}

// Anything the receipts cannot account for leaves no view, so the next
// round reads the account.
func TestMakerKeepsNoViewAfterAnythingReceiptsCannotAccountFor(t *testing.T) {
	for _, tc := range []struct {
		name  string
		round func(*receiptRound)
	}{
		{name: "unrested placement", round: func(r *receiptRound) {
			r.cycle.result.Placed++
			r.cycle.placed = append(r.cycle.placed, quotePlacement{
				request: gateway.QuoteRequest{ClientID: native.InstanceClientPrefix(r.cycle.profile) + "refill", Side: domain.SideBuy, Leverage: 10},
				receipt: &gateway.SubmitResult{OrderID: 13, ClientID: native.InstanceClientPrefix(r.cycle.profile) + "refill", Status: native.StatusPartial, Executed: true},
			})
		}},
		{name: "placement without receipt", round: func(r *receiptRound) { r.cycle.result.Placed++ }},
		{name: "margin refused", round: func(r *receiptRound) { r.cycle.marginShort = true }},
		{name: "untracked cancellation", round: func(r *receiptRound) { r.cycle.result.Cancelled++ }},
		{name: "unconfirmed cancellation", round: func(r *receiptRound) {
			r.runtime.quoteCancellations.Store("12", &quoteCancellationMark{observedAtMs: time.Now().UnixMilli()})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			round := finishedViewRound(t, nil)
			tc.round(round)
			round.runtime.keepQuoteView(round.cycle)
			if round.runtime.quoteView.Load() != nil {
				t.Fatal("a view was kept that the receipts cannot account for")
			}
		})
	}
}

// A view kept after a write outside the round (protection, a stop's cleanup
// or a console cancel) is never used: that write may have changed the orders.
func TestMakerIgnoresAViewKeptAcrossAnOutsideWrite(t *testing.T) {
	round := finishedViewRound(t, nil)
	round.cycle.viewEpoch = round.runtime.quoteViewEpoch.Load()
	round.runtime.dropQuoteView()
	round.runtime.keepQuoteView(round.cycle)
	view := nextViewRound(t, round, round.cycle.profile)
	if view.carried || round.client.reads.Load() != 1 {
		t.Fatalf("carried=%t reads=%d, want a view kept across an outside write to be ignored", view.carried, round.client.reads.Load())
	}
}

// A round that re-read the account mid-round keeps the read plus what it did
// after it: the stale orders it then cancelled go, nothing is charged twice.
func TestMakerKeepsTheRereadViewAfterAnUnrestedReceipt(t *testing.T) {
	round := finishedViewRound(t, func(i int, r *gateway.SubmitResult) { r.Executed = i == 0 })
	if !round.cycle.reread {
		t.Fatal("an executed receipt did not force the re-read")
	}
	round.runtime.keepQuoteView(round.cycle)
	held := round.runtime.quoteView.Load()
	if held == nil {
		t.Fatal("a round that re-read kept no view")
	}
	if ids := viewOrderIDs(held.snapshot); !slices.Equal(ids, []string{"11", "12"}) || held.snapshot.Available != "100" {
		t.Fatalf("kept orders=%v available=%s, want the read less the cancelled stale ladder", ids, held.snapshot.Available)
	}
	if held.snapshot.StartedAtMs != round.client.observed.StartedAtMs {
		t.Fatal("the kept view lost the re-read's observation time")
	}
}

// The kept view's age bounds no send: only the source book's window does.
// Rounds that do not carry their view keep the observation's own window.
func TestCarriedViewAgeDoesNotBoundSends(t *testing.T) {
	now := time.Now()
	cycle := &quoteCycle{
		snapshot:  &common.VenueSnapshot{ValidUntilMs: now.Add(-time.Minute).UnixMilli()},
		authority: LiveAuthority{Book: &common.VenueBook{ValidUntilMs: now.Add(time.Second).UnixMilli()}},
	}
	if got := cycle.sendUntilMs(); got != cycle.snapshot.ValidUntilMs {
		t.Fatalf("send window ends %d, want the observation's %d", got, cycle.snapshot.ValidUntilMs)
	}
	cycle.viewUntimed = true
	if got := cycle.sendUntilMs(); got != cycle.authority.Book.ValidUntilMs {
		t.Fatalf("send window ends %d, want the source book's %d", got, cycle.authority.Book.ValidUntilMs)
	}

	// Receipts stand in for the re-read whatever the view's age.
	round := newReceiptRound(t, nil)
	round.cycle.viewUntimed = true
	round.cycle.snapshot.ValidUntilMs = now.Add(-time.Minute).UnixMilli()
	if _, err := round.runtime.finishQuoteDepth(t.Context(), round.cycle, round.wanted); err != nil {
		t.Fatal(err)
	}
	if reads := round.client.reads.Load(); reads != 0 || round.cycle.reread {
		t.Fatalf("reads=%d reread=%t, want resting receipts to count on an old view", reads, round.cycle.reread)
	}

	// A newer price hands crossing orders to retirement on an old view too.
	runtime, crossed := crossedDeferralCycle(true)
	crossed.viewUntimed = true
	crossed.snapshot.ValidUntilMs = now.Add(-time.Minute).UnixMilli()
	if deferral, err := runtime.quoteRetirementDeferral(crossed); err != nil || deferral == nil || len(deferral.unsafe) == 0 {
		t.Fatalf("deferral=%v err=%v, want crossing orders handed to retirement", deferral, err)
	}
}

// A round on a carried view never retires for margin: its balance only
// shrinks between reads, so the refusal sends the next round to read it.
func TestCarriedRoundNeverRetiresForMargin(t *testing.T) {
	cycle := &quoteCycle{marginShort: true, result: &pb.QuoteResult{}}
	if !cycle.marginStarved() {
		t.Fatal("a round on a read balance that placed nothing is no longer starved")
	}
	cycle.viewCarried = true
	if cycle.marginStarved() {
		t.Fatal("a round on a carried balance retired for margin")
	}
}
