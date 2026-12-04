package venue

import (
	"strconv"
	"testing"

	"github.com/shopspring/decimal"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

func TestQuoteSideRefreshesBestPriceBeforeItsOuterEdge(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"full", "shallow_ask", "duplicate_bid", "foreign_bid", "unsafe_bid", "ack_only_bid"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			cycle := fullQuoteTouchCycle(3)
			wantBid, wantAsk := "99.9", "100.1"
			switch kind {
			case "shallow_ask":
				cycle.snapshot.Orders = cycle.snapshot.Orders[:4]
				wantAsk = "100.1"
			case "duplicate_bid":
				for _, order := range cycle.snapshot.Orders[:3] {
					order.Price = "98.9"
				}
				wantBid = "99.9"
			case "foreign_bid":
				for _, order := range cycle.snapshot.Orders[:3] {
					order.ClientId = "other_instance"
				}
				wantBid = "99.9"
			case "unsafe_bid":
				for _, order := range cycle.snapshot.Orders[:3] {
					order.Price = "100.2"
				}
				wantBid = "99.9"
			case "ack_only_bid":
				cycle.snapshot.Orders = cycle.snapshot.Orders[3:]
				cycle.admitted = cycle.targets[:3]
				wantBid = "99.9"
			}
			first := make(map[string]string)
			seen := make(map[*common.VenueTarget]bool)
			ordered := cycle.quoteMakerMaintenanceOrder()
			for _, target := range ordered {
				if first[target.Side] == "" {
					first[target.Side] = target.Price
				}
				if seen[target] {
					t.Fatal("maintenance duplicated a configured proposal")
				}
				seen[target] = true
			}
			if len(seen) != len(cycle.targets) || first[string(domain.SideBuy)] != wantBid || first[string(domain.SideSell)] != wantAsk {
				t.Fatalf("maintenance first prices = %v with %d proposals, want bid %s ask %s and %d proposals", first, len(seen), wantBid, wantAsk, len(cycle.targets))
			}
			if kind == "shallow_ask" && ordered[0].Side != string(domain.SideSell) {
				t.Fatal("full bid refresh ran before shallow ask refill")
			}
		})
	}
}

func fullQuoteTouchCycle(depth int) *quoteCycle {
	cycle := &quoteCycle{
		profile: &common.VenueProfilePolicy{
			Symbol:               "BTCUSDT",
			StrategyInstanceId:   1,
			MaximumOrderNotional: "500",
		},
		bridgeSlots: 1,
		snapshot:    &common.VenueSnapshot{},
	}
	for sideIndex, side := range []domain.Side{domain.SideBuy, domain.SideSell} {
		for level := range depth {
			distance := decimal.NewFromInt(int64(level + 1)).Shift(-1)
			price, old := decimal.NewFromInt(100).Sub(distance), decimal.NewFromInt(99).Sub(distance)
			if side == domain.SideSell {
				price, old = decimal.NewFromInt(100).Add(distance), decimal.NewFromInt(101).Add(distance)
			}
			cycle.targets = append(cycle.targets, &common.VenueTarget{
				Side:     string(side),
				Price:    price.String(),
				Quantity: "0.1",
			})
			cycle.snapshot.Orders = append(cycle.snapshot.Orders, &common.VenueOrder{
				OrderId:          strconv.Itoa(sideIndex*depth + level + 1),
				ClientId:         native.InstanceClientPrefix(cycle.profile) + strconv.Itoa(sideIndex*depth+level),
				Side:             string(side),
				Price:            old.String(),
				Quantity:         "0.1",
				ExecutedQuantity: "0",
				Status:           native.StatusOpen,
			})
		}
	}
	return cycle
}

func TestShallowRefillAlsoCoversMissingOppositeBestPrice(t *testing.T) {
	t.Parallel()
	cycle := fullQuoteTouchCycle(20)
	cycle.snapshot.Orders = cycle.snapshot.Orders[:21]
	ordered := cycle.quoteMakerMaintenanceOrder()
	for index, want := range []string{"100.1", "100.2", "99.9"} {
		if ordered[index].Price != want {
			t.Fatalf("first wave[%d]=%s, want %s: shallow coverage and opposite touch must share the wave", index, ordered[index].Price, want)
		}
	}
	seen := make(map[*common.VenueTarget]bool)
	for _, target := range ordered {
		if seen[target] {
			t.Fatal("touch allocation duplicated a proposal")
		}
		seen[target] = true
	}
	if len(seen) != len(cycle.targets) {
		t.Fatal("touch allocation dropped configured depth")
	}
}

func TestShallowSideRefillsBestPriceFirstWithOrWithoutOuterCoverage(t *testing.T) {
	t.Parallel()
	for _, keepOuter := range []bool{true, false} {
		for _, side := range []domain.Side{domain.SideBuy, domain.SideSell} {
			cycle := fullQuoteTouchCycle(20)
			index, best, second := 19, "99.9", "99.8"
			if side == domain.SideSell {
				index, best, second = 39, "100.1", "100.2"
			}
			cycle.snapshot.Orders = nil
			if keepOuter {
				cycle.snapshot.Orders = []*common.VenueOrder{fullQuoteTouchCycle(20).snapshot.Orders[index]}
			}
			var got []string
			for _, target := range cycle.quoteMakerMaintenanceOrder() {
				if target.Side == string(side) {
					got = append(got, target.Price)
				}
			}
			if len(got) < 2 || got[0] != best || got[1] != second {
				t.Fatalf("%s outer=%t dispatch %v, want %s then %s", side, keepOuter, got, best, second)
			}
		}
	}
}
