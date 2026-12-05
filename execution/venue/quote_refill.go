package venue

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	executionvenuev1 "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// refillAfterRetirement lets the same round place targets that were skipped
// only because own orders crossed them, once this round's acknowledged
// cancellations removed those orders. Without it the opposite side waited a
// whole round with the crossing orders gone and its new price not yet up,
// which left the widest spreads on dw. While this round's target is still the
// newest it refills that target. When a newer target is already waiting (on a
// fast source nearly always) it refills from the newest one instead; see
// refillFromNewestTarget. The fill's own freshness, self-crossing, capacity
// and budget checks bound every send. The round stays pending so the next
// observation verifies what became visible.
func (r *Runtime) refillAfterRetirement(ctx context.Context, cycle *quoteCycle) error {
	if !r.directMaker() {
		cycle.retired = nil
		return nil
	}
	clamped := len(cycle.touchClamps) > 0
	outcome, err := r.refill(ctx, cycle)
	r.noteQuoteRefill(clamped, outcome, err)
	return err
}

func (r *Runtime) refill(ctx context.Context, cycle *quoteCycle) (string, error) {
	retired := cycle.retired
	cycle.retired = nil
	if !cycle.retained.pending {
		return refillComplete, nil
	}
	if len(retired) == 0 {
		return refillNothingRetired, nil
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
	if r.quotePriceMoved(cycle) {
		return r.refillFromNewestTarget(ctx, cycle, retired, view)
	}
	if len(blockedSides(cycle.targets, cycle.retained.targets, retired)) == 0 {
		return refillSameUnblocked, nil
	}
	cycle.snapshot = view
	return refillSameFill, r.fillDirectQuoteDepth(ctx, cycle)
}

// refillFromNewestTarget fills, from the newest accepted target, only the
// sides whose targets the retired orders blocked. A fresh source book is read
// and the target is admitted through the same authority, source and target
// validation as a new round. The other side keeps what this round just placed;
// the next round reconciles it. Any read or validation failure skips the
// refill and leaves the round pending: the refill is an optional same-round
// shortcut and never triggers protection on its own.
func (r *Runtime) refillFromNewestTarget(ctx context.Context, cycle *quoteCycle, retired []*commonv1.VenueOrder, view *commonv1.VenueSnapshot) (string, error) {
	fresh, err := r.book(ctx, cycle.profile.Symbol)
	if err != nil {
		return refillNewestSource, nil
	}
	plan, book, err := r.adoptMakerIntent(ctx, cycle.profile, cycle.plan, fresh)
	if err != nil {
		return refillNewestAuthority, nil
	}
	return r.refillAdopted(ctx, cycle, retired, view, plan, book)
}

// refillAdopted runs the newest-target refill once plan and book passed the
// same authority validation as a new round. The returned outcome is a bounded
// diagnostic label only.
func (r *Runtime) refillAdopted(ctx context.Context, cycle *quoteCycle, retired []*commonv1.VenueOrder, view *commonv1.VenueSnapshot, plan *executionvenuev1.QuotePlan, book *commonv1.VenueBook) (string, error) {
	wanted, err := r.targets(cycle.profile, plan)
	if err != nil {
		return refillNewestTargets, nil
	}
	retained, err := retainQuoteOrders(cycle.profile, quoteRetentionSnapshot(view, cycle.cancelling), wanted, true, r.cycleReplacementFraction(cycle))
	if err != nil {
		return refillNewestRetention, nil
	}
	sides := blockedSides(plan.Targets, retained.targets, retired)
	if len(sides) == 0 {
		return refillNewestUnblocked, nil
	}
	targets := make([]*commonv1.VenueTarget, 0, len(plan.Targets))
	for _, target := range plan.Targets {
		if sides[domain.Side(target.Side)] {
			targets = append(targets, target)
		}
	}
	earlier := quoteTargetKeys(cycle.plan.GetTargets())
	retained.pending = true
	r.rememberQuotePlan(cycle.profile, plan, book)
	cycle.plan, cycle.authority.Strategy, cycle.authority.Book = plan, plan.Strategy, book
	cycle.targets, cycle.snapshot, cycle.retained, cycle.touchClamps = targets, view, retained, nil
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int("quote.refill.targets", len(targets)))
	before := cycle.result.Placed
	if err := r.fillDirectQuoteDepth(ctx, cycle); err != nil {
		return refillNewestFill, err
	}
	return cycle.newestRefillResult(cycle.result.Placed-before, earlier), nil
}

// blockedSides reports the sides with a target not already resting that would
// self-cross one of the retired orders, i.e. whose placement cancelling them
// unblocked.
func blockedSides(targets []*commonv1.VenueTarget, resting map[string]bool, retired []*commonv1.VenueOrder) map[domain.Side]bool {
	sides := make(map[domain.Side]bool)
	for _, target := range targets {
		price, err := native.Value(target.Price, false, false)
		if err != nil || resting[target.Side+"/"+price.String()] {
			continue
		}
		for _, order := range retired {
			if quoteBlocksPlacement(domain.Side(target.Side), price, domain.Side(order.Side), order.Price) {
				sides[domain.Side(target.Side)] = true
				break
			}
		}
	}
	return sides
}
