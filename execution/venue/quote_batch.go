package venue

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// These bounds limit concurrent transport operations, never configured instances.
const (
	maximumQuoteWave = 8
	// maximumQuoteBatchWave bounds one placement wave sent through BatchPlace.
	// It equals the upstream per-call limit, so even a one-group wave fits a
	// single call. Each call still takes one send slot.
	maximumQuoteBatchWave              = 64
	maximumConcurrentQuoteSends        = 128
	maximumConcurrentQuotePreparations = 128
	maximumOptionalQuoteSends          = 4
)

var errQuoteRefreshBusy = errors.New("quote refresh transport busy")

// Optional refreshes must not queue ahead of a fund that is losing safe depth.
// Count only venue-visible, unique, own, non-crossing levels; acknowledgements
// and other instances' orders cannot turn a shallow side into a full side.
func (cycle *quoteCycle) needsQuoteDepth() bool {
	desired := make(map[domain.Side]int)
	for _, target := range cycle.targets {
		desired[domain.Side(target.Side)]++
	}
	visible := cycle.visibleQuoteDepth()
	return visible[domain.SideBuy] < desired[domain.SideBuy] || visible[domain.SideSell] < desired[domain.SideSell]
}

// A full side can still lack its current best target. Only that missing touch
// bypasses optional refresh admission; an existing touch with a size change
// remains optional. Another actor's order cannot stand in for our replacement.
func (cycle *quoteCycle) needsQuoteTouch(request gateway.QuoteRequest) bool {
	if clamp, ok := cycle.touchClamps[request.Side]; ok && clamp.Equal(request.Price) {
		return true // A clamped best price stands in for a blocked touch.
	}
	best := quoteBestTargets(cycle.targets)[request.Side]
	price, err := native.Value(best.GetPrice(), false, false)
	if err != nil || !price.Equal(request.Price) {
		return false
	}
	for _, order := range cycle.snapshot.Orders {
		if cycle.cancelling[order.OrderId] || !native.Active(order.Status) || order.Side != string(request.Side) || !strings.HasPrefix(order.ClientId, native.InstanceClientPrefix(cycle.profile)) {
			continue
		}
		_, quantity, e1 := orderKey(order)
		visible, e2 := native.Value(order.Price, false, false)
		if e1 == nil && e2 == nil && quantity.IsPositive() && visible.Equal(price) {
			return false
		}
	}
	return true
}

func (cycle *quoteCycle) visibleQuoteDepth() map[domain.Side]int {
	best := make(map[domain.Side]decimal.Decimal)
	for _, target := range cycle.targets {
		price, _ := native.Value(target.Price, false, false)
		side := domain.Side(target.Side)
		if previous := best[side]; previous.IsZero() || side == domain.SideBuy && price.GreaterThan(previous) || side == domain.SideSell && price.LessThan(previous) {
			best[side] = price
		}
	}
	visible := make(map[domain.Side]int)
	seen := make(map[string]bool)
	limit, err := native.Value(cycle.profile.MaximumOrderNotional, false, false)
	if err != nil {
		return nil
	}
	for _, order := range cycle.snapshot.Orders {
		if cycle.cancelling[order.OrderId] || !native.Active(order.Status) || !strings.HasPrefix(order.ClientId, native.InstanceClientPrefix(cycle.profile)) {
			continue
		}
		if _, safe := bridgePrice(order, best, limit); !safe {
			continue
		}
		key, _, err := orderKey(order)
		if err == nil && !seen[key] {
			visible[domain.Side(order.Side)]++
			seen[key] = true
		}
	}
	return visible
}

// quoteBatchClient returns the session client when this runtime sends
// placements through BatchPlace: the client supports it and placements are
// bounded by the shared call-weighted budget (or no bound at all).
func (r *Runtime) quoteBatchClient() (gateway.QuoteBatchClient, bool) {
	client, batching := r.client.Load().Client.(gateway.QuoteBatchClient)
	return client, batching && (r.quoteBudget != nil || r.quoteSlots == nil)
}

// quotePlacementWave is how many prepared placements one wave carries. A
// batching runtime sends a wave as one BatchPlace call per group (usually one
// per side), so the whole ladder goes in about two calls instead of waves of
// maximumQuoteWave orders, each waiting for the previous one to return.
func (r *Runtime) quotePlacementWave() int {
	if _, batching := r.quoteBatchClient(); batching {
		return maximumQuoteBatchWave
	}
	return maximumQuoteWave
}

func (r *Runtime) fillDirectQuoteDepth(ctx context.Context, cycle *quoteCycle) error {
	cycle.targets = cycle.quoteMakerMaintenanceOrder()
	sliced := make(map[domain.Side]int)
	for cursor := 0; cursor < len(cycle.targets); {
		reserved := len(cycle.admitted)
		wave := r.quotePlacementWave()
		requests := make([]gateway.QuoteRequest, 0, wave)
		for cursor < len(cycle.targets) && len(requests) < wave {
			target := cycle.targets[cursor]
			cursor++
			price, _ := native.Value(target.Price, false, false)
			if cycle.retained.targets[target.Side+"/"+price.String()] {
				continue
			}
			if cycle.sliceLevels > 0 && sliced[domain.Side(target.Side)] >= cycle.sliceLevels {
				// Nearest levels go first; the rest wait for the next slice.
				cycle.sliceRemaining, cycle.retained.pending = true, true
				continue
			}
			if !cycle.canPlace(target) {
				cycle.retained.pending = true
				// A stale opposite order still blocks this side's best price:
				// quote one tick inside it so the venue spread stays tight.
				if target = cycle.clampedTouch(target); target == nil {
					continue
				}
				if cycle.touchClamps == nil {
					cycle.touchClamps = make(map[domain.Side]decimal.Decimal)
				}
				cycle.touchClamps[domain.Side(target.Side)], _ = native.Value(target.Price, false, false)
			}
			deadline, bounded := ctx.Deadline()
			remaining := time.Until(time.UnixMilli(min(cycle.authority.Book.ValidUntilMs, cycle.snapshot.ValidUntilMs)))
			if !bounded || min(remaining, time.Until(deadline)) <= minimumLiveSDKWindow+50*time.Millisecond {
				cycle.retained.pending = true
				cursor = len(cycle.targets)
				break
			}
			extra := cycle.extraPlacement(target)
			request, err := r.prepareDirectQuote(ctx, cycle, target)
			if errors.Is(err, errQuoteMargin) {
				// The fund's margin, not the account limits, refused it.
				// Send what fitted and let retirement free margin for the
				// rest; failing the round left the old ladder in place.
				cycle.retained.pending, cycle.marginShort = true, true
				cursor = len(cycle.targets)
				break
			}
			if err != nil && extra && errors.Is(err, ErrRiskLimit) && len(requests) > 0 {
				// Extra replacement capacity is opportunistic: send what fits
				// and let retirement free budget for the rest next round.
				cycle.retained.pending = true
				cursor = len(cycle.targets)
				break
			}
			if err != nil && extra && errors.Is(err, ErrRiskLimit) {
				cycle.retained.pending = true
				return nil
			}
			if err != nil {
				cycle.admitted = cycle.admitted[:reserved]
				return err
			}
			// Reserve each candidate before selecting the next: capacity, crossing
			// checks and the full aggregate budget include all in-flight siblings.
			cycle.admitted = append(cycle.admitted, target)
			requests = append(requests, request)
			sliced[domain.Side(target.Side)]++
		}
		if err := r.sendQuoteWave(ctx, cycle, requests); err != nil {
			return err
		}
		if r.quotePriceMoved(cycle) {
			// Finish observation/retirement for this joined wave, then let the
			// same writer take the newest target instead of sending old depth.
			cycle.retained.pending = true
			if !cycle.fullReplacement {
				break
			}
			// A full replacement keeps sending this round's ladder: on a fast
			// source one wave per round left crossing old orders blocking the
			// opposite side for several rounds. Freshness and self-crossing
			// checks above still bound every remaining wave.
		}
	}
	return nil
}

func (r *Runtime) sendQuoteWave(ctx context.Context, cycle *quoteCycle, requests []gateway.QuoteRequest) error {
	until := time.UnixMilli(min(cycle.authority.Book.GetValidUntilMs(), cycle.snapshot.GetValidUntilMs())).Add(-minimumLiveSDKWindow - 50*time.Millisecond)
	for cursor := 0; cursor < len(requests); {
		client, batching := r.quoteBatchClient()
		var work context.Context
		var width int
		var release func()
		var err error
		waiting := time.Now()
		if batching {
			work, width, release, err = r.reserveQuoteBatchWave(ctx, requests[cursor:], quoteOperationPlace, until)
		} else {
			work, width, release, err = r.reserveQuoteWave(ctx, min(maximumQuoteWave, len(requests)-cursor), quoteOperationPlace, until)
		}
		if err != nil {
			return err
		}
		r.noteQuotePoolWait(quoteOperationPlace, time.Since(waiting))
		batch := requests[cursor:min(cursor+width, len(requests))]
		// Instance stop is not serialized by the fund gate. Read the current
		// configuration once, immediately before this wave's siblings start;
		// a refusal sends nothing from the wave.
		if err := r.checkDirectQuoteConfig(work, cycle.profile); err != nil {
			release()
			return err
		}
		work = withQuoteConfigChecked(work)
		results := make([]gateway.QuoteOutcome, len(batch))
		if batching {
			results = r.sendDirectQuoteBatches(work, cycle, client, batch)
		} else {
			// Legacy slot-only clients must acquire concurrently: preparing an
			// entire wave while holding a smaller channel would deadlock. A
			// batch-capable client still uses one-item BatchPlace in this path.
			var group sync.WaitGroup
			for index, request := range batch {
				group.Go(func() {
					receipt, err := r.sendDirectQuote(work, cycle, request)
					results[index] = gateway.QuoteOutcome{Result: receipt, Err: err}
				})
			}
			group.Wait()
		}
		// Join every accepted sibling before releasing any capacity or writer.
		// Never replay an ambiguous send or dispatch the remaining batch on failure.
		release()
		var failures []error
		for index, outcome := range results {
			err := outcome.Err
			if err == nil {
				cycle.result.Placed++
				cycle.placed = append(cycle.placed, quotePlacement{request: batch[index], receipt: outcome.Result})
				continue
			}
			if errors.Is(err, errQuoteRefreshBusy) {
				cycle.retained.pending = true
				continue
			}
			failures = append(failures, err)
		}
		if len(failures) > 0 {
			return errors.Join(failures...)
		}
		cursor += width
	}
	return nil
}
