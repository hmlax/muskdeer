package venue

import (
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// clampedTouch keeps the venue spread tight while a moved ladder drains. When
// the side's best target would self-cross an older opposite order that has
// not been retired yet, it returns a copy of that target moved to one tick
// inside the nearest such order. The copy is never more aggressive than the
// target (it cannot cross the source), stays within the side's target range,
// and is offered only when it improves this side's current best order. It
// returns nil when no clamp applies; the caller then skips the target as
// before.
func (cycle *quoteCycle) clampedTouch(target *commonv1.VenueTarget) *commonv1.VenueTarget {
	side := domain.Side(target.Side)
	if side != domain.SideBuy && side != domain.SideSell || quoteBestTargets(cycle.targets)[side] != target {
		return nil
	}
	price, e1 := native.Value(target.Price, false, false)
	tick, e2 := native.Value(cycle.profile.GetPriceTick(), false, false)
	if e1 != nil || e2 != nil || !tick.IsPositive() {
		return nil
	}
	nearest, own, blocked, owned, ok := cycle.touchBounds(side)
	if !ok || !blocked {
		return nil
	}
	// closer reports whether a is closer to the opposite side than b.
	closer := func(a, b decimal.Decimal) bool {
		return side == domain.SideBuy && a.GreaterThan(b) || side == domain.SideSell && a.LessThan(b)
	}
	clamp := nearest.Sub(tick)
	if side == domain.SideSell {
		clamp = nearest.Add(tick)
	}
	if _, remainder := clamp.QuoRem(tick, 0); !remainder.IsZero() || !clamp.IsPositive() {
		return nil
	}
	if !closer(price, clamp) {
		return nil // The target itself is not blocked by a crossing order.
	}
	if owned && !closer(clamp, own) {
		return nil // This side already quotes at least as close.
	}
	if !cycle.ladderReaches(side, clamp) {
		return nil
	}
	clamped := proto.CloneOf(target)
	clamped.Price = clamp.String()
	if !cycle.canPlace(clamped) {
		return nil
	}
	return clamped
}

// touchBounds scans active and admitted orders: nearest is the opposite order
// closest to side and own is side's current best order. ok is false when any
// price cannot be read.
func (cycle *quoteCycle) touchBounds(side domain.Side) (nearest, own decimal.Decimal, blocked, owned, ok bool) {
	buy := side == domain.SideBuy
	visit := func(orderSide, text string) bool {
		value, err := native.Value(text, false, false)
		if err != nil {
			return false
		}
		switch {
		case domain.Side(orderSide) == side:
			if !owned || buy && value.GreaterThan(own) || !buy && value.LessThan(own) {
				own, owned = value, true
			}
		case !blocked || buy && value.LessThan(nearest) || !buy && value.GreaterThan(nearest):
			nearest, blocked = value, true
		}
		return true
	}
	for _, order := range cycle.snapshot.Orders {
		if native.Active(order.Status) && !visit(order.Side, order.Price) {
			return nearest, own, blocked, owned, false
		}
	}
	for _, admitted := range cycle.admitted {
		if !visit(admitted.Side, admitted.Price) {
			return nearest, own, blocked, owned, false
		}
	}
	return nearest, own, blocked, owned, true
}

// ladderReaches reports whether some target on side lies at or beyond price,
// so price stays within that side's ladder.
func (cycle *quoteCycle) ladderReaches(side domain.Side, price decimal.Decimal) bool {
	for _, other := range cycle.targets {
		value, err := native.Value(other.Price, false, false)
		if err != nil {
			return false
		}
		if domain.Side(other.Side) == side && (side == domain.SideBuy && !value.GreaterThan(price) || side == domain.SideSell && !value.LessThan(price)) {
			return true
		}
	}
	return false
}
