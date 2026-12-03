package venue

import (
	"strconv"
	"testing"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

func fullReplacementWanted(cycle *quoteCycle) map[string]*SubmitRequest {
	wanted := make(map[string]*SubmitRequest)
	for _, target := range cycle.targets {
		price, _ := native.Value(target.Price, false, false)
		wanted[target.Side+"/"+price.String()] = &SubmitRequest{
			Side:     domain.Side(target.Side),
			Price:    price,
			Quantity: decimal.RequireFromString(target.Quantity),
		}
	}
	return wanted
}

// A whole moved ladder can be placed in one round before the old one drains,
// so the venue never shows the old ladder with only a few new levels in front.
func TestFullReplacementCapacityPlacesWholeNewLadderBeforeDrain(t *testing.T) {
	t.Parallel()
	cycle := fullQuoteTouchCycle(20)
	cycle.fullReplacement = true
	var buys []*common.VenueTarget
	for _, target := range cycle.targets {
		if target.Side == string(domain.SideBuy) {
			buys = append(buys, target)
		}
	}
	for index, target := range buys {
		if !cycle.canPlace(target) {
			t.Fatalf("new buy level %d refused with %d of 20 replacements admitted", index, index)
		}
		if cycle.extraPlacement(target) != (index > 0) {
			t.Fatalf("level %d extra=%v: only placements beyond the 20+1 base capacity are extra", index, cycle.extraPlacement(target))
		}
		cycle.admitted = append(cycle.admitted, target)
	}
	if cycle.canPlace(buys[0]) {
		t.Fatal("capacity exceeded one full replacement ladder")
	}

	legacy := fullQuoteTouchCycle(20)
	if !legacy.canPlace(buys[0]) {
		t.Fatal("legacy single bridge slot refused its first placement")
	}
	legacy.admitted = append(legacy.admitted, buys[0])
	if legacy.canPlace(buys[1]) {
		t.Fatal("non-full-replacement cycle gained extra capacity")
	}
}

// Once the new ladder is visible every obsolete level retires in the same
// round, not two per side per round.
func TestFullReplacementRetiresEveryObsoleteLevelOnceReplacementIsVisible(t *testing.T) {
	t.Parallel()
	for _, visible := range []int{20, 5} {
		t.Run(strconv.Itoa(visible), func(t *testing.T) {
			t.Parallel()
			cycle := fullQuoteTouchCycle(20)
			cycle.fullReplacement = true
			// Move the old ladder well away so it shares no level with the target.
			for _, order := range cycle.snapshot.Orders {
				price := decimal.RequireFromString(order.Price)
				if order.Side == string(domain.SideBuy) {
					order.Price = price.Sub(decimal.NewFromInt(4)).String()
				} else {
					order.Price = price.Add(decimal.NewFromInt(4)).String()
				}
			}
			wanted := fullReplacementWanted(cycle)
			for index, target := range cycle.targets {
				level := index % 20
				if level >= visible {
					continue
				}
				cycle.snapshot.Orders = append(cycle.snapshot.Orders, &common.VenueOrder{
					OrderId:          "new" + strconv.Itoa(index),
					ClientId:         native.InstanceClientPrefix(cycle.profile) + "new" + strconv.Itoa(index),
					Side:             target.Side,
					Price:            target.Price,
					Quantity:         target.Quantity,
					ExecutedQuantity: "0",
					Status:           native.StatusOpen,
				})
			}
			retained, err := retainQuoteOrders(cycle.profile, cycle.snapshot, wanted, true, fullReplacementFraction)
			if err != nil {
				t.Fatal(err)
			}
			cycle.retained = retained
			retiring := depthRetirements(cycle, wanted, fullReplacementFraction)
			if want := 2 * visible; len(retiring) != want {
				t.Fatalf("retired %d obsolete orders with %d visible replacements per side, want %d", len(retiring), visible, want)
			}
			gone := make(map[string]bool)
			for _, order := range retiring {
				if wanted[order.Side+"/"+order.Price] != nil {
					t.Fatalf("retired a current target level %s/%s", order.Side, order.Price)
				}
				gone[order.OrderId] = true
			}
			depth := make(map[string]map[string]bool)
			for _, order := range cycle.snapshot.Orders {
				if gone[order.OrderId] {
					continue
				}
				if depth[order.Side] == nil {
					depth[order.Side] = make(map[string]bool)
				}
				depth[order.Side][order.Price] = true
			}
			for _, side := range []domain.Side{domain.SideBuy, domain.SideSell} {
				if len(depth[string(side)]) < 20 {
					t.Fatalf("%s side thinned to %d levels", side, len(depth[string(side)]))
				}
			}
		})
	}
}

func TestFullReplacementRoomRetiresEveryUnsafeOrderButTheLastStable(t *testing.T) {
	t.Parallel()
	cycle := fullQuoteTouchCycle(20)
	cycle.fullReplacement = true
	for _, order := range cycle.snapshot.Orders[:20] {
		order.Price = "101"
	}
	extra := proto.CloneOf(cycle.snapshot.Orders[0])
	extra.OrderId = "extra"
	cycle.snapshot.Orders = append(cycle.snapshot.Orders, extra)
	orders, err := quoteRoomRetirements(cycle, fullReplacementWanted(cycle))
	if err != nil {
		t.Fatal(err)
	}
	if len(orders) != 20 {
		t.Fatalf("room retired %d of 21 unsafe buys, want all but the last stable order", len(orders))
	}
}

func TestDeferredRetirementKeepsLevelsWantedByNewerTarget(t *testing.T) {
	t.Parallel()
	orders := []*common.VenueOrder{
		{OrderId: "keep", Side: string(domain.SideBuy), Price: "99.5", Quantity: "1", ExecutedQuantity: "0", Status: native.StatusOpen},
		{OrderId: "drop", Side: string(domain.SideBuy), Price: "98", Quantity: "1", ExecutedQuantity: "0", Status: native.StatusOpen},
	}
	next := map[string]*SubmitRequest{"BUY/99.5": {Side: domain.SideBuy, Price: decimal.RequireFromString("99.5")}}
	left := retirementsOutside(orders, next)
	if len(left) != 1 || left[0].OrderId != "drop" {
		t.Fatalf("retirements outside newer target = %v", left)
	}
	if got := retirementsOutside(orders, nil); len(got) != 2 {
		t.Fatalf("no newer target should keep every retirement, got %d", len(got))
	}
}

func TestQuotePreparationCapacityAllowsEveryMakerTurnConcurrently(t *testing.T) {
	t.Parallel()
	if maximumConcurrentQuotePreparations != 128 {
		t.Fatalf("maximumConcurrentQuotePreparations=%d, want 128", maximumConcurrentQuotePreparations)
	}
}
