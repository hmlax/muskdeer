package venue

import (
	"testing"

	"github.com/shopspring/decimal"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// clampCycle has a 3-level ladder at 99.9/99.8/99.7 and 100.1/100.2/100.3
// and no resting orders.
func clampCycle() *quoteCycle {
	cycle := fullQuoteTouchCycle(3)
	cycle.profile.PriceTick = "0.1"
	cycle.snapshot.Orders = nil
	return cycle
}

func restingOrder(cycle *quoteCycle, id string, side domain.Side, price string) {
	cycle.snapshot.Orders = append(cycle.snapshot.Orders, &common.VenueOrder{
		OrderId:          id,
		ClientId:         native.InstanceClientPrefix(cycle.profile) + id,
		Side:             string(side),
		Price:            price,
		Quantity:         "0.1",
		ExecutedQuantity: "0",
		Status:           native.StatusOpen,
	})
}

func TestBlockedBestPriceQuotesOneTickInsideStaleOppositeOrder(t *testing.T) {
	t.Parallel()
	for _, side := range []domain.Side{domain.SideBuy, domain.SideSell} {
		t.Run(string(side), func(t *testing.T) {
			t.Parallel()
			cycle := clampCycle()
			best := quoteBestTargets(cycle.targets)[side]
			// Price moved: a stale opposite order now crosses the new best price.
			blocker, other, want := domain.SideSell, "99.8", "99.7"
			if side == domain.SideSell {
				blocker, other, want = domain.SideBuy, "100.2", "100.3"
			}
			restingOrder(cycle, "stale", blocker, other)
			restingOrder(cycle, "stale_far", blocker, map[domain.Side]string{domain.SideSell: "99.85", domain.SideBuy: "100.15"}[blocker])
			if cycle.canPlace(best) {
				t.Fatal("fixture best target is not blocked")
			}
			clamped := cycle.clampedTouch(best)
			if clamped == nil || clamped.Price != want || clamped.Side != best.Side || clamped.Quantity != best.Quantity {
				t.Fatalf("clamped touch = %v, want %s %s one tick inside the nearest stale order", clamped, side, want)
			}
			if best.Price == want {
				t.Fatal("clamp changed the configured target in place")
			}
		})
	}
}

func TestTouchClampNeverAppliesWhereItCannotHelp(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"not_best", "not_blocked", "own_already_close", "admitted_already_close", "no_tick", "bad_tick_alignment"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			cycle := clampCycle()
			target := quoteBestTargets(cycle.targets)[domain.SideBuy]
			restingOrder(cycle, "stale", domain.SideSell, "99.8")
			switch kind {
			case "not_best":
				target = cycle.targets[1] // 99.8
			case "not_blocked":
				cycle.snapshot.Orders = nil
				restingOrder(cycle, "ask", domain.SideSell, "100.0")
			case "own_already_close":
				restingOrder(cycle, "bid", domain.SideBuy, "99.7")
			case "admitted_already_close":
				cycle.admitted = append(cycle.admitted, &common.VenueTarget{Side: string(domain.SideBuy), Price: "99.7", Quantity: "0.1"})
			case "no_tick":
				cycle.profile.PriceTick = ""
			case "bad_tick_alignment":
				cycle.snapshot.Orders[0].Price = "99.85"
			}
			if clamped := cycle.clampedTouch(target); clamped != nil {
				t.Fatalf("%s: unexpected clamp to %s", kind, clamped.Price)
			}
		})
	}
}

func TestClampedTouchSendsAsUrgentBestPrice(t *testing.T) {
	t.Parallel()
	cycle := clampCycle()
	restingOrder(cycle, "stale", domain.SideSell, "99.8")
	// Keep the bid side otherwise full so only the clamp can mark urgency.
	for _, price := range []string{"99.5", "99.4", "99.3"} {
		restingOrder(cycle, "bid"+price, domain.SideBuy, price)
	}
	clamped := cycle.clampedTouch(quoteBestTargets(cycle.targets)[domain.SideBuy])
	if clamped == nil {
		t.Fatal("no clamp")
	}
	price, _ := native.Value(clamped.Price, false, false)
	request := gateway.QuoteRequest{Side: domain.SideBuy, Price: price}
	if cycle.needsQuoteTouch(request) {
		t.Fatal("unclamped cycle already treats the lower price as the touch")
	}
	cycle.touchClamps = map[domain.Side]decimal.Decimal{domain.SideBuy: price}
	if !cycle.needsQuoteTouch(request) {
		t.Fatal("clamped best price was not urgent")
	}
}

// After a fast move the stale opposite order can lie far beyond the new
// ladder; the side still quotes one tick inside it instead of staying behind.
func TestTouchClampFollowsStaleOrderBeyondTheLadder(t *testing.T) {
	t.Parallel()
	cycle := clampCycle()
	restingOrder(cycle, "stale", domain.SideSell, "98.0")
	restingOrder(cycle, "old_bid", domain.SideBuy, "97.0")
	clamped := cycle.clampedTouch(quoteBestTargets(cycle.targets)[domain.SideBuy])
	if clamped == nil || clamped.Price != "97.9" {
		t.Fatalf("clamp beyond the ladder = %v, want 97.9", clamped)
	}
}
