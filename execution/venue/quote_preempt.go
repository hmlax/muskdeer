package venue

import (
	"strings"
	"time"

	"github.com/shopspring/decimal"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// quoteDeferral hands an obsolete retirement set to a newer accepted target.
// unsafe lists own orders that would cross that target; only full-replacement
// rounds carry them, to be cancelled directly as a controlled risk reduction.
type quoteDeferral struct {
	next   *pb.QuotePlan
	unsafe []*common.VenueOrder
}

func (r *Runtime) deferQuoteRetirement(cycle *quoteCycle) (bool, error) {
	deferral, err := r.quoteRetirementDeferral(cycle)
	return deferral != nil, err
}

// Deferring an obsolete plan must not retain a quote that is unsafe against
// the accepted replacement. A rolling round runs the existing protection; a
// full-replacement round cancels exactly those orders and stays pending.
func (r *Runtime) quoteRetirementDeferral(cycle *quoteCycle) (*quoteDeferral, error) {
	if cycle.plan == nil {
		return nil, nil
	}
	// Read the newer intent once so the move check and the safety check see
	// the same target even if it expires in between.
	next := r.newerMakerIntent(cycle.plan)
	if next == nil || !quotePriceMovedTo(cycle.plan, next) {
		return nil, nil
	}
	if cycle.snapshot.GetValidUntilMs() <= time.Now().UnixMilli() {
		return nil, native.ErrInvalid
	}
	best := make(map[domain.Side]decimal.Decimal)
	for side, target := range quoteBestTargets(next.Targets) {
		price, err := native.Value(target.Price, false, false)
		if err != nil {
			return nil, err
		}
		best[side] = price
	}
	limit, err := native.Value(cycle.profile.MaximumOrderNotional, false, false)
	if err != nil {
		return nil, err
	}
	deferral := &quoteDeferral{next: next}
	for _, order := range cycle.snapshot.Orders {
		if !native.Active(order.Status) || !strings.HasPrefix(order.ClientId, native.InstanceClientPrefix(cycle.profile)) {
			continue
		}
		if _, safe := bridgePrice(order, best, limit); safe {
			continue
		}
		if !cycle.fullReplacement {
			return nil, native.ErrInvalid
		}
		if !cycle.cancelling[order.OrderId] {
			deferral.unsafe = append(deferral.unsafe, order)
		}
	}
	return deferral, nil
}

func (r *Runtime) quotePriceMoved(cycle *quoteCycle) bool {
	if cycle.plan == nil {
		return false
	}
	next := r.newerMakerIntent(cycle.plan)
	return next != nil && quotePriceMovedTo(cycle.plan, next)
}

func quotePriceMovedTo(plan, next *pb.QuotePlan) bool {
	previous, latest := quoteBestTargets(plan.Targets), quoteBestTargets(next.Targets)
	for _, side := range []domain.Side{domain.SideBuy, domain.SideSell} {
		left, right := previous[side], latest[side]
		if left == nil || right == nil {
			if left != right {
				return true
			}
			continue
		}
		before, e1 := native.Value(left.Price, false, false)
		after, e2 := native.Value(right.Price, false, false)
		if e1 == nil && e2 == nil && !before.Equal(after) {
			return true
		}
	}
	return false
}

// mergeRetirements appends extra orders not already selected or attempted.
func mergeRetirements(orders, extra []*common.VenueOrder, done map[string]bool) []*common.VenueOrder {
	seen := make(map[string]bool, len(orders))
	merged := make([]*common.VenueOrder, 0, len(orders)+len(extra))
	for _, order := range orders {
		if !seen[order.OrderId] && !done[order.OrderId] {
			seen[order.OrderId] = true
			merged = append(merged, order)
		}
	}
	for _, order := range extra {
		if !seen[order.OrderId] && !done[order.OrderId] {
			seen[order.OrderId] = true
			merged = append(merged, order)
		}
	}
	return merged
}

// deferredRetirements keeps levels the newer target wants and adds the orders
// that would cross it.
func (r *Runtime) deferredRetirements(cycle *quoteCycle, deferral *quoteDeferral, orders []*common.VenueOrder, done map[string]bool) ([]*common.VenueOrder, error) {
	next, err := r.targets(cycle.profile, deferral.next)
	if err != nil {
		return nil, err
	}
	return mergeRetirements(retirementsOutside(orders, next), deferral.unsafe, done), nil
}
