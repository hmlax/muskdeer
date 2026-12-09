package venue

import (
	"slices"
	"strconv"
	"testing"

	"github.com/shopspring/decimal"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
)

// sizeRefreshLadder rests 20 levels per side around 100 at size 1 while the
// target wants size 2 at the same prices; offTarget of the farthest bids move
// to prices the target no longer wants.
func sizeRefreshLadder(offTarget int) (*commonv1.VenueSnapshot, map[string]*SubmitRequest) {
	snapshot := &commonv1.VenueSnapshot{}
	wanted := make(map[string]*SubmitRequest)
	for index, side := range []domain.Side{domain.SideBuy, domain.SideSell} {
		for level := range 20 {
			distance := decimal.NewFromInt(int64(level + 1)).Shift(-1)
			price := decimal.NewFromInt(100).Sub(distance)
			if side == domain.SideSell {
				price = decimal.NewFromInt(100).Add(distance)
			}
			wanted[string(side)+"/"+price.String()] = &SubmitRequest{Side: side, Price: price, Quantity: decimal.NewFromInt(2)}
			resting := price
			if side == domain.SideBuy && level >= 20-offTarget {
				resting = price.Sub(decimal.NewFromInt(5)) // Below every wanted bid.
			}
			snapshot.Orders = append(snapshot.Orders, retentionOrder(strconv.Itoa(index*20+level+1), side, resting.String()))
		}
	}
	return snapshot, wanted
}

func releasedPrices(snapshot *commonv1.VenueSnapshot, retained *quoteRetention, side domain.Side) []string {
	var prices []string
	for _, order := range snapshot.Orders {
		if order.Side == string(side) && !retained.orders[order.OrderId] {
			prices = append(prices, order.Price)
		}
	}
	return prices
}

// A level whose price the target still wants keeps its resting order when
// only the size changed. Each side releases at most two such orders per round
// for replacement, nearest the best price first, so a size-only change no
// longer cancels and re-places the whole ladder.
func TestMakerKeepsSizeOnlyChangesAndRefreshesTwoPerSideNearestFirst(t *testing.T) {
	t.Parallel()
	profile := &commonv1.VenueProfilePolicy{Symbol: "BTCUSDT", MaximumOrderNotional: "500"}
	snapshot, wanted := sizeRefreshLadder(0)
	retained, err := retainMakerQuotes(profile, snapshot, wanted, quoteSizeRefreshesPerSide)
	if err != nil {
		t.Fatal(err)
	}
	if got := releasedPrices(snapshot, retained, domain.SideBuy); !slices.Equal(got, []string{"99.9", "99.8"}) {
		t.Fatalf("released bids %v, want the two nearest the best price", got)
	}
	if got := releasedPrices(snapshot, retained, domain.SideSell); !slices.Equal(got, []string{"100.1", "100.2"}) {
		t.Fatalf("released asks %v, want the two nearest the best price", got)
	}
	if len(retained.targets) != 36 || retained.targets["BUY/99.9"] || retained.targets["SELL/100.2"] || !retained.targets["BUY/99.7"] || !retained.pending {
		t.Fatalf("covered=%d pending=%t, want 18 levels per side kept at their old size and the round pending", len(retained.targets), retained.pending)
	}
}

// After this round's placements, retention keeps every remaining size-only
// change: a later step must not release levels that nothing replaced.
func TestMakerKeepsEverySizeOnlyChangeOnceTheRoundsRefreshesAreChosen(t *testing.T) {
	t.Parallel()
	profile := &commonv1.VenueProfilePolicy{Symbol: "BTCUSDT", MaximumOrderNotional: "500"}
	snapshot, wanted := sizeRefreshLadder(0)
	// The round's refresh of the best bid now rests beside the old order.
	fresh := retentionOrder("99", domain.SideBuy, "99.9")
	fresh.Quantity = "2"
	snapshot.Orders = append(snapshot.Orders, fresh)
	retained, err := retainMakerQuotes(profile, snapshot, wanted, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := releasedPrices(snapshot, retained, domain.SideBuy); !slices.Equal(got, []string{"99.9"}) || !retained.orders["99"] {
		t.Fatalf("released bids %v, want only the old order its refresh replaced", got)
	}
	if got := releasedPrices(snapshot, retained, domain.SideSell); len(got) != 0 {
		t.Fatalf("released asks %v, want every unreplaced size-only change kept", got)
	}
}

// Moved levels still retire in full: the size refresh limit applies only to
// prices the target still wants.
func TestMakerSizeRefreshLimitLeavesMovedLevelsToRetire(t *testing.T) {
	t.Parallel()
	profile := &commonv1.VenueProfilePolicy{Symbol: "BTCUSDT", MaximumOrderNotional: "500"}
	snapshot, wanted := sizeRefreshLadder(5)
	retained, err := retainMakerQuotes(profile, snapshot, wanted, quoteSizeRefreshesPerSide)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"99.9", "99.8", "93.4", "93.3", "93.2", "93.1", "93"}
	if got := releasedPrices(snapshot, retained, domain.SideBuy); !slices.Equal(got, want) {
		t.Fatalf("released bids %v, want the two nearest size refreshes and all five moved levels %v", got, want)
	}
}

// Other paths keep the configured rolling fraction unchanged.
func TestRollingRetentionStillReplacesSizeChangesByFraction(t *testing.T) {
	t.Parallel()
	profile := &commonv1.VenueProfilePolicy{Symbol: "BTCUSDT", MaximumOrderNotional: "500"}
	snapshot, wanted := sizeRefreshLadder(0)
	retained, err := retainQuoteOrders(profile, snapshot, wanted, true, decimal.NewFromInt(1))
	if err != nil {
		t.Fatal(err)
	}
	if got := releasedPrices(snapshot, retained, domain.SideBuy); len(got) != 19 {
		t.Fatalf("released %d bids, want the rolling fraction to keep only one", len(got))
	}
}
