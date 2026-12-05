package gateway

import (
	"context"
	"sync/atomic"
	"time"
)

// WashCallObservation contains bounded diagnostic values, never an SDK error
// message, request body, token or receipt payload. It cannot authorize a call.
// Direct maker cancels and batch placements use the same observation.
type WashCallObservation struct {
	StartedAt             time.Time
	CompletedAt           time.Time
	DeadlineRemaining     time.Duration
	DeadlineSet           bool
	TransportEntered      bool
	BodyAttempted         bool
	BodyStartedAtUnixNano int64
	BodyDeadlineRemaining time.Duration
	BodyDeadlineSet       bool
	Phase                 string
	GRPCCode              string
	BusinessCode          uint32
	ContextCode           string
}

// WashObservation belongs to one synchronous publication. Immutable snapshots
// may be read after the adapter returns; no process-wide record is retained.
type WashObservation struct {
	call atomic.Pointer[WashCallObservation]
}

type washObservationKey struct{}

// WithWashObservation preserves the parent's cancellation and deadline.
func WithWashObservation(ctx context.Context) (context.Context, *WashObservation) {
	observation := &WashObservation{}
	return context.WithValue(ctx, washObservationKey{}, observation), observation
}

// WashObservationEnabled reports whether this request has a diagnostic owner.
func WashObservationEnabled(ctx context.Context) bool {
	_, ok := ctx.Value(washObservationKey{}).(*WashObservation)
	return ok
}

// RecordWashCall publishes a copy without changing the call's result or context.
func RecordWashCall(ctx context.Context, call WashCallObservation) {
	if observation, ok := ctx.Value(washObservationKey{}).(*WashObservation); ok {
		observation.call.Store(&call)
	}
}

// Load returns an independent value; an unobserved call is explicitly absent.
func (o *WashObservation) Load() (WashCallObservation, bool) {
	if call := o.call.Load(); call != nil {
		return *call, true
	}
	return WashCallObservation{}, false
}
