package venue

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	execution "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// Fill bridge capacity first, then retire old quotes against what now rests.
// The direct maker counts receipts that show each placement resting unchanged
// (see placedQuoteSnapshot); any other receipt, or a round whose observation
// is too old for retirement and a refill, re-reads the venue first.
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
	if err := r.fillQuoteDepth(ctx, cycle); err != nil {
		return nil, quoteFailed(quoteStepFill, err)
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
	return result, nil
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
	if cycle.result.Placed > 0 {
		snapshot, reread, err := r.retirementSnapshot(ctx, cycle)
		if err != nil {
			return nil, err
		}
		cycle.snapshot, cycle.admitted, cycle.placed, cycle.reread = snapshot, nil, nil, reread
		cycle.cancelling = r.pendingQuoteCancellations(snapshot)
		retained, err := retainQuoteOrders(cycle.profile, quoteRetentionSnapshot(snapshot, cycle.cancelling), wanted, true, r.cycleReplacementFraction(cycle))
		if err != nil {
			return nil, err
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
		return nil, err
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
				return nil, err
			}
		}
	} else {
		selected = depthRetirements(cycle, wanted, r.cycleReplacementFraction(cycle))
	}
	if err := r.warnQuoteDrain(ctx, cycle, selected); err != nil {
		return nil, err
	}
	if err := r.cancelQuoteRetirements(ctx, cycle, selected); err != nil {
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
	if cycle.reread && r.directMaker() {
		// A receipt did not show every placement resting unchanged, or the
		// observation was too old: retirement re-read the account.
		attrs = append(attrs, slog.Bool("reread", true))
	}
	if err := r.logger.LogAttrs(ctx, slog.LevelInfo, cycle.result.State, attrs...); err != nil {
		return nil, err
	}
	return cycle.result, nil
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
func (cycle *quoteCycle) marginStarved() bool {
	return cycle.marginShort && cycle.result.GetPlaced() == 0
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
