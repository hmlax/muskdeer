package venue

import (
	"context"
	"errors"
	"sync"
	"time"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
)

func (r *Runtime) cancelQuoteRetirements(ctx context.Context, cycle *quoteCycle, orders []*common.VenueOrder) error {
	if !r.directMaker() {
		return r.cancelOrders(ctx, cycle.lease, cycle.profile, orders, cycle.result)
	}
	done := make(map[string]bool, len(orders))
	for remaining := orders; len(remaining) > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		deferral, err := r.quoteRetirementDeferral(cycle)
		if err != nil {
			return err
		}
		if deferral != nil {
			cycle.retained.pending = true
			if !cycle.fullReplacement {
				return nil
			}
			// The source moved between waves: re-filter what is left against
			// the newest target and add orders that would now cross it.
			if remaining, err = r.deferredRetirements(cycle, deferral, remaining, done); err != nil || len(remaining) == 0 {
				return err
			}
		}
		batch := remaining[:min(r.quoteCancellationWave(), len(remaining))]
		remaining = remaining[len(batch):]
		for _, order := range batch {
			done[order.OrderId] = true
		}
		if err := r.cancelQuoteWave(ctx, cycle.lease, cycle.profile, batch, cycle.result); err != nil {
			return err
		}
		// Only acknowledged cancellations may stop blocking a same-round refill.
		cycle.retired = append(cycle.retired, batch...)
		cycle.cancelled = append(cycle.cancelled, batch...)
	}
	return nil
}

func (r *Runtime) cancelOrders(ctx context.Context, lease domain.LeaseToken, profile *common.VenueProfilePolicy, orders []*common.VenueOrder, result *pb.QuoteResult) error {
	if r.directMaker() {
		width := r.quoteCancellationWave()
		for cursor := 0; cursor < len(orders); cursor += width {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := r.cancelQuoteWave(ctx, lease, profile, orders[cursor:min(cursor+width, len(orders))], result); err != nil {
				return err
			}
		}
		return nil
	}
	for _, order := range orders {
		if err := r.cancelOne(ctx, lease, profile, order); err != nil {
			return err
		}
		result.Cancelled++
	}
	return nil
}

// Selection already assumes every cancellation succeeds. Concurrency changes
// neither that worst-case floor nor the requirement for visible replacements.
func (r *Runtime) cancelQuoteWave(ctx context.Context, lease domain.LeaseToken, profile *common.VenueProfilePolicy, orders []*common.VenueOrder, result *pb.QuoteResult) error {
	if client, batching := r.quoteCancelBatchClient(); batching {
		return r.cancelQuoteBatchWave(ctx, client, profile, orders, result)
	}
	for cursor := 0; cursor < len(orders); {
		waiting := time.Now()
		work, width, release, err := r.reserveQuoteWave(ctx, min(maximumQuoteWave, len(orders)-cursor), quoteOperationCancel, time.Time{})
		if err != nil {
			return err
		}
		r.noteQuotePoolWait(quoteOperationCancel, time.Since(waiting))
		batch := orders[cursor:min(cursor+width, len(orders))]
		failures := make([]error, len(batch))
		var group sync.WaitGroup
		for index, order := range batch {
			group.Go(func() { failures[index] = r.sendQuoteCancellation(work, lease, profile, order) })
		}
		group.Wait()
		release()
		for _, err := range failures {
			if err == nil {
				result.Cancelled++
			}
		}
		if err := errors.Join(failures...); err != nil {
			return err
		}
		cursor += width
	}
	return nil
}

func (r *Runtime) sendQuoteCancellation(ctx context.Context, lease domain.LeaseToken, profile *common.VenueProfilePolicy, order *common.VenueOrder) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	finishAdmission := r.traceQuoteAdmission(ctx, quoteOperationCancel)
	if r.quoteBudget != nil {
		work, release, err := r.reserveQuoteSend(ctx)
		if err != nil {
			finishAdmission(err)
			return err
		}
		defer release()
		ctx = work
	} else if r.quoteSlots != nil {
		select {
		case r.quoteSlots <- struct{}{}:
		case <-ctx.Done():
			finishAdmission(ctx.Err())
			return ctx.Err()
		}
		defer func() { <-r.quoteSlots }()
	}
	finishAdmission(nil)
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.cancelOne(ctx, lease, profile, order)
}
