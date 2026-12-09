package venue

import (
	"slices"
	"strconv"
	"testing"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// slideRound rests 20 old bids starting at oldBest, the target's 20 asks from
// 100.1, and the first slice of the new bid ladder (89.9 to 89.5); the target
// wants bids from 89.9 down to 88.
func slideRound(t *testing.T, oldBest string) (*quoteCycle, map[string]*SubmitRequest) {
	t.Helper()
	profile := &commonv1.VenueProfilePolicy{Symbol: "BTCUSDT", MaximumOrderNotional: "1000"}
	snapshot := &commonv1.VenueSnapshot{}
	wanted := make(map[string]*SubmitRequest)
	tenth := func(level int) decimal.Decimal { return decimal.NewFromInt(int64(level)).Shift(-1) }
	old := decimal.RequireFromString(oldBest)
	for level := range 20 {
		bid := decimal.RequireFromString("89.9").Sub(tenth(level))
		ask := decimal.RequireFromString("100.1").Add(tenth(level))
		wanted["BUY/"+bid.String()] = &SubmitRequest{Side: domain.SideBuy, Price: bid, Quantity: decimal.NewFromInt(1)}
		wanted["SELL/"+ask.String()] = &SubmitRequest{Side: domain.SideSell, Price: ask, Quantity: decimal.NewFromInt(1)}
		snapshot.Orders = append(snapshot.Orders,
			retentionOrder("old"+strconv.Itoa(level), domain.SideBuy, old.Sub(tenth(level)).String()),
			retentionOrder("ask"+strconv.Itoa(level), domain.SideSell, ask.String()))
		if level < quoteSliceLevels {
			snapshot.Orders = append(snapshot.Orders, retentionOrder("new"+strconv.Itoa(level), domain.SideBuy, bid.String()))
		}
	}
	retained, err := retainMakerQuotes(profile, snapshot, wanted, 0)
	if err != nil {
		t.Fatal(err)
	}
	return &quoteCycle{profile: profile, snapshot: snapshot, retained: retained, fullReplacement: true}, wanted
}

func retiredPrices(orders []*commonv1.VenueOrder) []string {
	prices := make([]string, 0, len(orders))
	for _, order := range orders {
		prices = append(prices, order.Side+"/"+order.Price)
	}
	return prices
}

// After a slice rests, the floor lets as many old levels go as the slice
// added. When the price fell, the old bids above the new best are stale and
// the likeliest to be filled: they go first, most aggressive first.
func TestSliceRetiresStaleAggressiveLevelsFirst(t *testing.T) {
	t.Parallel()
	cycle, wanted := slideRound(t, "94.9")
	slices.Reverse(cycle.snapshot.Orders) // The venue's order says nothing about staleness.
	got := retiredPrices(depthRetirements(cycle, wanted, fullReplacementFraction))
	want := []string{"BUY/94.9", "BUY/94.8", "BUY/94.7", "BUY/94.6", "BUY/94.5"}
	if !slices.Equal(got, want) {
		t.Fatalf("retired %v, want the five most aggressive stale bids %v", got, want)
	}
}

// When the price rose, no old bid is more aggressive than the new ones: the
// farthest go first, so the old levels left sit right below the new slice
// and the ladder slides without a gap.
func TestSliceRetiresFarthestOldLevelsWhenNoneIsStaleAggressive(t *testing.T) {
	t.Parallel()
	cycle, wanted := slideRound(t, "79.9")
	got := retiredPrices(depthRetirements(cycle, wanted, fullReplacementFraction))
	want := []string{"BUY/78", "BUY/78.1", "BUY/78.2", "BUY/78.3", "BUY/78.4"}
	if !slices.Equal(got, want) {
		t.Fatalf("retired %v, want the five farthest old bids %v", got, want)
	}
}

func TestQuoteSliceLimitCoversTheDeepestSidePlusOne(t *testing.T) {
	t.Parallel()
	targets := func(buys, sells int) []*commonv1.VenueTarget {
		var all []*commonv1.VenueTarget
		for range buys {
			all = append(all, &commonv1.VenueTarget{Side: string(domain.SideBuy)})
		}
		for range sells {
			all = append(all, &commonv1.VenueTarget{Side: string(domain.SideSell)})
		}
		return all
	}
	for _, tc := range []struct{ buys, sells, want int }{{20, 20, 5}, {20, 3, 5}, {5, 5, 2}, {6, 1, 3}, {1, 0, 2}} {
		if got := quoteSliceLimit(targets(tc.buys, tc.sells)); got != tc.want {
			t.Fatalf("quoteSliceLimit(%d buys, %d sells) = %d, want %d", tc.buys, tc.sells, got, tc.want)
		}
	}
}

// A slice's retirement counts its receipts without re-reading the account,
// then drops the confirmed cancellations from the round's view so the next
// slice sees them gone. The next slice's receipts are counted the same way.
func TestSliceRetirementUsesReceiptsAndDropsConfirmedCancellations(t *testing.T) {
	round := newReceiptRound(t, nil)
	cycle := round.cycle
	if err := round.runtime.retireQuoteSlice(t.Context(), cycle, round.wanted); err != nil {
		t.Fatal(err)
	}
	if reads := round.client.reads.Load(); reads != 0 || cycle.reread {
		t.Fatalf("account reads=%d reread=%t, want the slice's receipts to stand in", reads, cycle.reread)
	}
	if got := round.client.cancellations(); !slices.Equal(got, []uint64{1, 2}) || cycle.result.Cancelled != 2 {
		t.Fatalf("cancelled=%v (%d), want both stale orders", got, cycle.result.Cancelled)
	}
	ids := make([]string, 0, len(cycle.snapshot.Orders))
	for _, order := range cycle.snapshot.Orders {
		ids = append(ids, order.OrderId)
	}
	if !slices.Equal(ids, []string{"11", "12"}) || len(cycle.retired) != 0 || cycle.viewPlaced != 2 {
		t.Fatalf("view=%v retired=%d viewPlaced=%d, want only the new ladder left in view", ids, len(cycle.retired), cycle.viewPlaced)
	}

	// The next slice places one more bid; its receipt alone stands in again.
	request := gateway.QuoteRequest{
		Scope:    gateway.Scope{UserID: 1, FundID: 1, Symbol: "BTCUSDT"},
		ClientID: native.InstanceClientPrefix(cycle.profile) + "next-bid",
		Side:     domain.SideBuy,
		Price:    decimal.NewFromInt(98),
		Quantity: decimal.RequireFromString("0.1"),
		Leverage: 10,
	}
	cycle.result.Placed++
	cycle.placed = append(cycle.placed, quotePlacement{request: request, receipt: &gateway.SubmitResult{OrderID: 13, ClientID: request.ClientID, Status: native.StatusOpen}})
	view, ok := placedQuoteSnapshot(cycle)
	if !ok || len(view.Orders) != 3 || view.Orders[2].OrderId != "13" {
		t.Fatalf("second slice view ok=%t orders=%d, want the earlier view plus the new receipt", ok, len(view.GetOrders()))
	}
	// A placement without a receipt since the view still forces the re-read.
	cycle.result.Placed++
	if _, ok := placedQuoteSnapshot(cycle); ok {
		t.Fatal("a placement without a receipt since the view was counted")
	}
}

// A view absorbs its placements once: a later step with nothing new placed
// retires against it without re-reading.
func TestRetirementWithNothingNewPlacedKeepsTheView(t *testing.T) {
	round := newReceiptRound(t, nil)
	cycle := round.cycle
	if err := round.runtime.retireQuoteSlice(t.Context(), cycle, round.wanted); err != nil {
		t.Fatal(err)
	}
	before := proto.CloneOf(cycle.snapshot)
	result, err := round.runtime.finishQuoteDepth(t.Context(), cycle, round.wanted)
	if err != nil {
		t.Fatal(err)
	}
	if reads := round.client.reads.Load(); reads != 0 || !proto.Equal(before, cycle.snapshot) || result.Cancelled != 2 {
		t.Fatalf("reads=%d view changed=%t cancelled=%d, want the finished round to keep the slice's view", reads, !proto.Equal(before, cycle.snapshot), result.Cancelled)
	}
	if result.State != native.StateRunning {
		t.Fatalf("state=%s, want running once both targets rest", result.State)
	}
}
