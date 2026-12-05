package venue

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// sendDirectQuoteBatches groups only within an already budgeted wave. The
// process permit counts orders, never RPCs; each optional member also retains
// its own refresh slot. No state is mutated until all group owners have joined.
func (r *Runtime) sendDirectQuoteBatches(ctx context.Context, cycle *quoteCycle, client gateway.QuoteBatchClient, requests []gateway.QuoteRequest) []error {
	results := make([]error, len(requests))
	contexts := make([]context.Context, len(requests))
	var cleanups []func()
	defer func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}()
	type batchKey struct {
		scope    gateway.Scope
		side     domain.Side
		leverage uint32
	}
	type quoteGroup struct {
		indices  []int
		requests []gateway.QuoteRequest
	}
	var groups []quoteGroup
	positions := make(map[batchKey]int)
	for i, request := range requests {
		bounded, release, err := r.admitDirectQuote(ctx, cycle, request)
		if err != nil {
			results[i] = err
			continue
		}
		contexts[i] = bounded
		cleanups = append(cleanups, release)
		key := batchKey{
			scope:    request.Scope,
			side:     request.Side,
			leverage: request.Leverage,
		}
		position, found := positions[key]
		if !found {
			position = len(groups)
			positions[key] = position
			groups = append(groups, quoteGroup{})
		}
		groups[position].indices = append(groups[position].indices, i)
		groups[position].requests = append(groups[position].requests, request)
	}
	var owners sync.WaitGroup
	for _, group := range groups {
		owners.Go(func() {
			// Use the earliest member deadline; grouping never extends a source,
			// account observation, caller deadline or SDK operation timeout.
			bounded := contexts[group.indices[0]]
			deadline, _ := bounded.Deadline()
			for _, index := range group.indices[1:] {
				if next, _ := contexts[index].Deadline(); next.Before(deadline) {
					bounded, deadline = contexts[index], next
				}
			}
			outcomes := r.dispatchQuoteBatch(bounded, cycle, client, group.requests)
			for i, index := range group.indices {
				results[index] = outcomes[i]
			}
		})
	}
	owners.Wait()
	return results
}

func (r *Runtime) dispatchQuoteBatch(ctx context.Context, cycle *quoteCycle, client gateway.QuoteBatchClient, requests []gateway.QuoteRequest) []error {
	results := make([]error, len(requests))
	deadline, bounded := ctx.Deadline()
	until := time.UnixMilli(min(cycle.authority.Book.GetValidUntilMs(), cycle.snapshot.GetValidUntilMs())).Add(-50 * time.Millisecond)
	err := ctx.Err()
	if err == nil && (!bounded || min(time.Until(deadline), time.Until(until)) < minimumLiveSDKWindow) {
		err = native.ErrInvalid
	}
	if err != nil {
		for i := range results {
			results[i] = err
		}
		return results
	}
	markQuoteObservationDirty(ctx)
	started := time.Now()
	outcomes := client.SubmitQuoteBatch(ctx, requests)
	finished := time.Now()
	for i, request := range requests {
		outcome := gateway.QuoteOutcome{Err: errors.Join(domain.ErrOutcomeUnknown, ErrInvalidSubmit)}
		if len(outcomes) == len(requests) {
			outcome = outcomes[i]
			if outcome.Err == nil && (outcome.Result == nil || outcome.Result.OrderID == 0 || outcome.Result.ClientID != request.ClientID) {
				outcome.Err = errors.Join(domain.ErrOutcomeUnknown, ErrInvalidSubmit)
			}
		}
		// These timestamps bound the shared batch RPC. They do not pretend to
		// measure individual server execution within the sequential batch.
		r.publishQuoteFlow(ctx, cycle, request, outcome.Result, started, finished, outcome.Err)
		results[i] = outcome.Err
	}
	return results
}
