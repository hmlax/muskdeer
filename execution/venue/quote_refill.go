package venue

import (
	"context"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// refillAfterRetirement lets the same round place targets that were skipped
// only because own orders crossed them, once this round's acknowledged
// cancellations removed those orders. Without it the opposite side waited a
// whole round with the crossing orders gone and its new price not yet up,
// which left the widest spreads on dw. It runs only while this round's target
// is still the newest; the fill's own freshness, self-crossing, capacity and
// budget checks bound every send. The round stays pending so the next
// observation verifies what became visible.
func (r *Runtime) refillAfterRetirement(ctx context.Context, cycle *quoteCycle) error {
	retired := cycle.retired
	cycle.retired = nil
	if !r.directMaker() || !cycle.retained.pending || !cycle.blockedByRetired(retired) || r.quotePriceMoved(cycle) {
		return nil
	}
	gone := make(map[string]bool, len(retired))
	for _, order := range retired {
		gone[order.OrderId] = true
	}
	view := proto.CloneOf(cycle.snapshot)
	view.Orders = view.Orders[:0]
	for _, order := range cycle.snapshot.Orders {
		if !gone[order.OrderId] {
			view.Orders = append(view.Orders, order)
		}
	}
	cycle.snapshot = view
	return r.fillDirectQuoteDepth(ctx, cycle)
}

// blockedByRetired reports whether some target would self-cross one of the
// retired orders, i.e. whether cancelling them unblocked a placement.
func (cycle *quoteCycle) blockedByRetired(retired []*commonv1.VenueOrder) bool {
	for _, target := range cycle.targets {
		price, err := native.Value(target.Price, false, false)
		if err != nil || cycle.retained.targets[target.Side+"/"+price.String()] {
			continue
		}
		for _, order := range retired {
			if quoteBlocksPlacement(domain.Side(target.Side), price, domain.Side(order.Side), order.Price) {
				return true
			}
		}
	}
	return false
}
