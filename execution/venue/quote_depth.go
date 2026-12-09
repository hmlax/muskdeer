package venue

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	execution "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// Fill bridge capacity first, then retire old quotes against what now rests.
// The direct maker counts receipts that show each placement resting unchanged
// (see placedQuoteSnapshot); any other receipt, or a round whose observation
// is too old for retirement and a refill, re-reads the venue first. It places
// in slices and retires after each one; see slideQuoteDepth.
func (r *Runtime) maintainCurrentDepth(ctx context.Context, cycle *quoteCycle, wanted map[string]*SubmitRequest, cutover bool) (*execution.QuoteResult, error) {
	if !cutover {
		if err := r.cancelObsolete(ctx, cycle.profile, cycle.lease, cycle.snapshot, cycle.retained, cycle.result, false); err != nil {
			return nil, err
		}
		if cycle.result.Cancelled > 0 {
			return cycle.result, nil
		}
		if r.directMaker() {
			r.cutover.Store(true)
		} else {
			if err := r.store.CompleteCutover(ctx, cycle.lease); err != nil {
				return nil, err
			}
		}
	}
	if err := r.makeQuoteRoom(ctx, cycle, wanted); err != nil {
		return nil, quoteFailed(quoteStepRoom, err)
	}
	if err := r.slideQuoteDepth(ctx, cycle, wanted); err != nil {
		return nil, err
	}
	result, err := r.finishQuoteDepth(ctx, cycle, wanted)
	if err != nil {
		if r.directMaker() {
			r.noteQuoteRefill(len(cycle.touchClamps) > 0, refillRetirementFailed, nil)
		}
		return nil, quoteFailed(quoteStepRetirement, err)
	}
	if err := r.refillAfterRetirement(ctx, cycle); err != nil {
		return nil, quoteFailed(quoteStepFill, err)
	}
	r.keepQuoteView(cycle)
	return result, nil
}

// quoteSliceLevels is how many levels per side one direct maker slice places.
// Sending a moved ladder whole put about 20 new levels per side on the book at
// once and cancelled as many a moment later, about once a second; slices
// move it a few levels at a time and bring the nearest levels back sooner.
const quoteSliceLevels = 5

// slideQuoteDepth places this round's missing levels. The direct maker sends
// them nearest first in slices of quoteSliceLevels per side; once a slice
// rests it retires the old levels that slice replaced, then sends the next.
// A newer accepted price stops slicing after the slice already sent: the
// round's retirement and same-round refill move to the newest target. Every
// slice keeps the fill's own freshness, capacity, crossing and budget checks.
func (r *Runtime) slideQuoteDepth(ctx context.Context, cycle *quoteCycle, wanted map[string]*SubmitRequest) error {
	if !r.directMaker() || !cycle.fullReplacement {
		if err := r.fillQuoteDepth(ctx, cycle); err != nil {
			return quoteFailed(quoteStepFill, err)
		}
		return nil
	}
	cycle.sliceLevels = quoteSliceLevels
	for slices := quoteSliceLimit(cycle.targets); ; slices-- {
		cycle.sliceRemaining = false
		before := cycle.result.GetPlaced()
		if err := r.fillQuoteDepth(ctx, cycle); err != nil {
			return quoteFailed(quoteStepFill, err)
		}
		if slices <= 1 || !cycle.sliceRemaining || cycle.result.GetPlaced() == before || r.quotePriceMoved(cycle) {
			return nil
		}
		if err := r.retireQuoteSlice(ctx, cycle, wanted); err != nil {
			r.noteQuoteRefill(len(cycle.touchClamps) > 0, refillRetirementFailed, nil)
			return quoteFailed(quoteStepRetirement, err)
		}
	}
}

// quoteSliceLimit bounds a round's slices: enough for its deepest side plus
// one for size refreshes and levels a retirement unblocked. Whatever is left
// stays pending for the next round.
func quoteSliceLimit(targets []*common.VenueTarget) int {
	levels := make(map[string]int)
	deepest := 0
	for _, target := range targets {
		levels[target.Side]++
		deepest = max(deepest, levels[target.Side])
	}
	return (deepest+quoteSliceLevels-1)/quoteSliceLevels + 1
}

// retireQuoteSlice retires what the slice replaced, then drops the
// acknowledged cancellations from the round's view so the next slice's
// capacity, crossing and budget checks see them gone, as the same-round
// refill already does. An attempt that was not acknowledged stays in view.
func (r *Runtime) retireQuoteSlice(ctx context.Context, cycle *quoteCycle, wanted map[string]*SubmitRequest) error {
	if err := r.retireQuoteDepth(ctx, cycle, wanted); err != nil {
		return err
	}
	cycle.snapshot = withoutOrders(cycle.snapshot, cycle.retired)
	cycle.retired = nil
	return nil
}

// withoutOrders returns a copy of snapshot without the given orders.
func withoutOrders(snapshot *common.VenueSnapshot, orders []*common.VenueOrder) *common.VenueSnapshot {
	if len(orders) == 0 {
		return snapshot
	}
	gone := make(map[string]bool, len(orders))
	for _, order := range orders {
		gone[order.OrderId] = true
	}
	view := proto.CloneOf(snapshot)
	view.Orders = view.Orders[:0]
	for _, order := range snapshot.Orders {
		if !gone[order.OrderId] {
			view.Orders = append(view.Orders, order)
		}
	}
	return view
}

func (r *Runtime) fillQuoteDepth(ctx context.Context, cycle *quoteCycle) error {
	if r.directMaker() {
		return r.fillDirectQuoteDepth(ctx, cycle)
	}
	for _, target := range cycle.targets {
		price, _ := native.Value(target.Price, false, false)
		if cycle.retained.targets[target.Side+"/"+price.String()] {
			continue
		}
		if !cycle.canPlace(target) {
			cycle.retained.pending = true
			continue
		}
		deadline, bounded := ctx.Deadline()
		remaining := time.Until(time.UnixMilli(cycle.authority.Book.ValidUntilMs))
		if !bounded || min(remaining, time.Until(deadline)) <= minimumLiveSDKWindow+50*time.Millisecond {
			cycle.retained.pending = true
			break
		}
		if err := r.submitQuote(ctx, cycle, target); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) finishQuoteDepth(ctx context.Context, cycle *quoteCycle, wanted map[string]*SubmitRequest) (*execution.QuoteResult, error) {
	if err := r.retireQuoteDepth(ctx, cycle, wanted); err != nil {
		return nil, err
	}
	if !cycle.retained.pending {
		cycle.result.State = native.StateRunning
	}
	attrs := []slog.Attr{slog.String("symbol", cycle.profile.Symbol), slog.Uint64("placed", uint64(cycle.result.Placed)), slog.Uint64("cancelled", uint64(cycle.result.Cancelled))}
	if cycle.marginShort {
		// Margin refusals no longer fail the round; say so on its summary.
		attrs = append(attrs, slog.String("reason", reasonQuoteMarginShort))
	}
	if r.directMaker() && !cycle.viewCarried {
		// The round started from an account read, not a carried view.
		attrs = append(attrs, slog.Bool("account_read", true))
	}
	if cycle.reread && r.directMaker() {
		// A receipt did not show every placement resting unchanged:
		// retirement re-read the account.
		attrs = append(attrs, slog.Bool("reread", true))
	}
	if err := r.logger.LogAttrs(ctx, slog.LevelInfo, cycle.result.State, attrs...); err != nil {
		return nil, err
	}
	return cycle.result, nil
}

// retireQuoteDepth counts placements not yet in the round's view, then
// cancels the old levels they replaced against that view.
func (r *Runtime) retireQuoteDepth(ctx context.Context, cycle *quoteCycle, wanted map[string]*SubmitRequest) error {
	if cycle.result.Placed > cycle.viewPlaced {
		snapshot, reread, err := r.retirementSnapshot(ctx, cycle)
		if err != nil {
			return err
		}
		cycle.snapshot, cycle.admitted, cycle.placed, cycle.viewPlaced = snapshot, nil, nil, cycle.result.Placed
		cycle.reread = cycle.reread || reread
		if reread {
			// The read already shows the cancellations acknowledged so far.
			cycle.cancelled, cycle.viewCancelled = nil, cycle.result.GetCancelled()
		}
		cycle.cancelling = r.pendingQuoteCancellations(snapshot)
		retained, err := r.retainCycleQuotes(cycle, quoteRetentionSnapshot(snapshot, cycle.cancelling), wanted, 0)
		if err != nil {
			return err
		}
		cycle.retained = retained
	}
	for key := range wanted {
		if !cycle.retained.targets[key] {
			cycle.retained.pending = true
			break
		}
	}
	var selected []*common.VenueOrder
	deferral, err := r.quoteRetirementDeferral(cycle)
	if err != nil {
		return err
	}
	if deferral != nil {
		// A newer accepted price invalidates this old retirement set. Hand
		// back to the same writer's pending intent; it observes and checks
		// funds/source again before sending anything for that new target.
		cycle.retained.pending = true
		if cycle.fullReplacement {
			// Keep levels the newer target wants; retire the rest and every
			// order crossing it now instead of failing into protection.
			if selected, err = r.deferredRetirements(cycle, deferral, depthRetirements(cycle, wanted, r.cycleReplacementFraction(cycle)), nil); err != nil {
				return err
			}
		}
	} else {
		selected = depthRetirements(cycle, wanted, r.cycleReplacementFraction(cycle))
	}
	if err := r.warnQuoteDrain(ctx, cycle, selected); err != nil {
		return err
	}
	return r.cancelQuoteRetirements(ctx, cycle, selected)
}

// retirementsOutside drops retirements whose price level the newer target wants.
func retirementsOutside(orders []*common.VenueOrder, next map[string]*SubmitRequest) []*common.VenueOrder {
	if len(next) == 0 {
		return orders
	}
	kept := make([]*common.VenueOrder, 0, len(orders))
	for _, order := range orders {
		key, _, err := orderKey(order)
		if err == nil && next[key] != nil {
			continue
		}
		kept = append(kept, order)
	}
	return kept
}

// Schedule against the worst case in which every selected cancellation succeeds.
// Only venue-visible own orders contribute to the depth being protected.
func depthRetirements(cycle *quoteCycle, wanted map[string]*SubmitRequest, replacement decimal.Decimal) []*common.VenueOrder {
	levels, best := quoteTargetDepths(wanted)
	limit := decimal.RequireFromString(cycle.profile.MaximumOrderNotional)
	counts, depth := make(map[string]int), make(map[domain.Side]int)
	for _, order := range cycle.snapshot.Orders {
		if cycle.cancelling[order.OrderId] || !native.Active(order.Status) || !strings.HasPrefix(order.ClientId, native.InstanceClientPrefix(cycle.profile)) {
			continue
		}
		key, _, err := orderKey(order)
		if err != nil {
			continue // The normalized snapshot was already validated on admission.
		}
		if counts[key] == 0 {
			depth[domain.Side(order.Side)]++
		}
		counts[key]++
	}
	starved := cycle.marginStarved()
	candidates := cycle.snapshot.Orders
	if starved {
		candidates = farthestFirst(candidates)
	} else if cycle.fullReplacement {
		candidates = staleFirst(candidates, best)
	}
	var selected []*common.VenueOrder
	for _, order := range candidates {
		if cycle.cancelling[order.OrderId] || !native.Active(order.Status) || cycle.retained.orders[order.OrderId] || !strings.HasPrefix(order.ClientId, native.InstanceClientPrefix(cycle.profile)) {
			continue
		}
		key, _, err := orderKey(order)
		if err != nil {
			continue
		}
		side := domain.Side(order.Side)
		floor := levels[side]
		if cycle.bridgeSlots == 0 && !cycle.fullReplacement {
			floor = max(1, floor-max(1, int(decimal.NewFromInt(int64(floor)).Mul(replacement).Ceil().IntPart())))
		}
		if starved {
			// Margin cannot hold a replacement beside the old ladder, so
			// the full floor would keep it forever. Keep half the levels.
			floor = (levels[side] + 1) / 2
		}
		_, safe := bridgePrice(order, best, limit)
		if safe && counts[key] == 1 && depth[side] <= floor {
			continue
		}
		selected = append(selected, order)
		counts[key]--
		if counts[key] == 0 {
			depth[side]--
		}
	}
	return selected
}

// marginStarved reports a round whose placements the live available balance
// refused before any of them was sent. Nothing new is visible, so the old
// ladder is the whole depth and only retiring part of it frees margin. A round
// that placed some replacements keeps the full floor: the extra depth already
// lets the usual retirement drain the old ladder.
//
// A round on a carried view is never starved: its balance only shrinks
// between reads, so the refusal leaves no view and the next round reads the
// real balance before anything is retired for margin.
func (cycle *quoteCycle) marginStarved() bool {
	return cycle.marginShort && cycle.result.GetPlaced() == 0 && !cycle.viewCarried
}

// staleFirst orders a full replacement's retirements so that, when only part
// of the old ladder can go (each slice retires about as many as it placed),
// orders more aggressive than the side's best target go first, most
// aggressive first: they are stale and the likeliest to be filled. The rest
// go farthest from the best price first, so the remaining old levels stay
// next to the new ones and the ladder slides instead of leaving a gap. The
// relative order of equal prices and of anything unreadable is kept.
func staleFirst(orders []*common.VenueOrder, best map[domain.Side]decimal.Decimal) []*common.VenueOrder {
	rank := func(order *common.VenueOrder) (int, decimal.Decimal, bool) {
		price, err := native.Value(order.Price, false, false)
		if err != nil {
			return 0, decimal.Zero, false
		}
		edge := best[domain.Side(order.Side)]
		buy := domain.Side(order.Side) == domain.SideBuy
		if !edge.IsZero() && (buy && price.GreaterThan(edge) || !buy && price.LessThan(edge)) {
			// Most aggressive first: the highest bid, the lowest ask.
			if buy {
				return 0, price.Neg(), true
			}
			return 0, price, true
		}
		// Farthest first: the lowest bid, the highest ask.
		if buy {
			return 1, price, true
		}
		return 1, price.Neg(), true
	}
	ranked := slices.Clone(orders)
	slices.SortStableFunc(ranked, func(left, right *common.VenueOrder) int {
		if left.Side != right.Side {
			return strings.Compare(left.Side, right.Side)
		}
		g1, k1, ok1 := rank(left)
		g2, k2, ok2 := rank(right)
		if !ok1 || !ok2 {
			return 0
		}
		if g1 != g2 {
			return g1 - g2
		}
		return k1.Cmp(k2)
	})
	return ranked
}

// farthestFirst orders own orders so the least useful levels retire first:
// buys from the lowest price, sells from the highest. The relative order of
// equal prices and of anything unreadable is kept.
func farthestFirst(orders []*common.VenueOrder) []*common.VenueOrder {
	ranked := slices.Clone(orders)
	slices.SortStableFunc(ranked, func(left, right *common.VenueOrder) int {
		if left.Side != right.Side {
			return strings.Compare(left.Side, right.Side)
		}
		a, e1 := native.Value(left.Price, false, false)
		b, e2 := native.Value(right.Price, false, false)
		if e1 != nil || e2 != nil {
			return 0
		}
		if domain.Side(left.Side) == domain.SideSell {
			return b.Cmp(a)
		}
		return a.Cmp(b)
	})
	return ranked
}
