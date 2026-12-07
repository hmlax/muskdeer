package venue

import (
	"context"
	"errors"
	"strconv"
	"time"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

const maximumQuoteCancelBatchWave = 64

func (r *Runtime) quoteCancelBatchClient() (gateway.QuoteCancelBatchClient, bool) {
	client, ok := r.client.Load().Client.(gateway.QuoteCancelBatchClient)
	return client, ok && (r.quoteBudget != nil || r.quoteSlots == nil)
}

func (r *Runtime) quoteCancellationWave() int {
	if _, ok := r.quoteCancelBatchClient(); ok {
		return maximumQuoteCancelBatchWave
	}
	return maximumQuoteWave
}

func quoteCancelRequests(profile *common.VenueProfilePolicy, orders []*common.VenueOrder) ([]gateway.CancelRequest, error) {
	requests := make([]gateway.CancelRequest, len(orders))
	seen := make(map[uint64]bool, len(orders))
	for i, order := range orders {
		id, err := strconv.ParseUint(order.GetOrderId(), 10, 64)
		if err != nil || id == 0 || seen[id] {
			return nil, errors.Join(gateway.ErrNotDispatched, ErrInvalidSubmit, err)
		}
		seen[id] = true
		requests[i] = gateway.CancelRequest{
			Scope: gateway.Scope{
				UserID: profile.GetUserId(),
				FundID: profile.GetFundId(),
				Symbol: profile.GetSymbol(),
			},
			OrderID: id,
		}
	}
	return requests, nil
}

func (r *Runtime) cancelQuoteBatchWave(ctx context.Context, client gateway.QuoteCancelBatchClient, profile *common.VenueProfilePolicy, orders []*common.VenueOrder, result *pb.QuoteResult) error {
	for cursor := 0; cursor < len(orders); {
		batch := orders[cursor:min(cursor+maximumQuoteCancelBatchWave, len(orders))]
		requests, err := quoteCancelRequests(profile, batch)
		if err != nil {
			return err
		}
		waiting := time.Now()
		// One explicit same-fund batch is one upstream call, whether it
		// carries one ID or 64. Share the existing FIFO and caller deadline.
		work, _, release, err := r.reserveQuoteWave(ctx, 1, quoteOperationCancel, time.Time{})
		if err != nil {
			return err
		}
		r.noteQuotePoolWait(quoteOperationCancel, time.Since(waiting))
		failures := r.dispatchQuoteCancelBatch(work, client, requests, batch)
		release()
		for _, err := range failures {
			if err == nil {
				result.Cancelled++
			}
		}
		if err := errors.Join(failures...); err != nil {
			return err // Do not issue later chunks or replay ambiguous IDs.
		}
		cursor += len(batch)
	}
	return nil
}

func (r *Runtime) dispatchQuoteCancelBatch(ctx context.Context, client gateway.QuoteCancelBatchClient, requests []gateway.CancelRequest, orders []*common.VenueOrder) []error {
	work, release, err := r.reserveQuoteSend(ctx)
	if err == nil {
		defer release()
		err = work.Err()
	}
	if err != nil {
		failures := make([]error, len(requests))
		for i := range failures {
			failures[i] = errors.Join(gateway.ErrNotDispatched, err)
		}
		return failures
	}
	markQuoteObservationDirty(work)
	observed, observation := gateway.WithWashObservation(work)
	results := client.CancelQuoteBatch(observed, requests)
	if len(results) != len(requests) {
		results = make([]error, len(requests))
		for i := range results {
			results[i] = errors.Join(domain.ErrOutcomeUnknown, ErrInvalidSubmit)
		}
	}
	finished := time.Now().UnixMilli()
	for i, err := range results {
		if !errors.Is(err, gateway.ErrNotDispatched) {
			// Preserve the existing pending-cancel depth hint for every
			// attempted ID, including UNKNOWN. It is never terminal proof.
			r.quoteCancellations.Store(orders[i].OrderId, &quoteCancellationMark{observedAtMs: finished})
		}
	}
	call, ok := observation.Load()
	r.noteQuoteCall(quoteOperationCancel, len(requests), quoteBatchOutcome(results), call, ok)
	return results
}
