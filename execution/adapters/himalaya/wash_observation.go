package himalaya

import (
	"context"
	"sync/atomic"
	"time"

	sdk "gitlab.com/himalaya/lukla-go"
	"google.golang.org/grpc/status"

	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

const (
	sdkPhaseUnobserved int32 = iota
	sdkPhaseStreamOpen
	sdkPhaseSend
	sdkPhaseCloseSend
	sdkPhaseReceive
	sdkPhaseTrailers
	sdkPhaseComplete
)

type sdkDispatchDetail struct {
	phase           atomic.Int32
	bodyStarted     atomic.Int64
	bodyRemaining   atomic.Int64
	bodyDeadlineSet atomic.Bool
}

func (t *sdkDispatchTrace) setPhase(phase int32) {
	if t != nil && t.detail != nil {
		t.detail.phase.Store(phase)
	}
}

func sdkPhaseName(phase int32) string {
	switch phase {
	case sdkPhaseUnobserved:
		return "unobserved"
	case sdkPhaseStreamOpen:
		return "stream_open"
	case sdkPhaseSend:
		return "send_message"
	case sdkPhaseCloseSend:
		return "close_send"
	case sdkPhaseReceive:
		return "receive_response"
	case sdkPhaseTrailers:
		return "receive_trailers"
	case sdkPhaseComplete:
		return "complete"
	default:
		return "unobserved"
	}
}

func beginWashObservation(ctx context.Context) (context.Context, *sdkDispatchTrace, gateway.WashCallObservation) {
	if !gateway.WashObservationEnabled(ctx) {
		return ctx, nil, gateway.WashCallObservation{}
	}
	trace := &sdkDispatchTrace{detail: &sdkDispatchDetail{}}
	call := gateway.WashCallObservation{StartedAt: time.Now()}
	if deadline, ok := ctx.Deadline(); ok {
		call.DeadlineSet = true
		call.DeadlineRemaining = deadline.Sub(call.StartedAt)
	}
	return context.WithValue(ctx, sdkDispatchContextKey{}, trace), trace, call
}

func finishWashObservation(ctx context.Context, trace *sdkDispatchTrace, call gateway.WashCallObservation, err error) {
	if trace == nil {
		return
	}
	call.CompletedAt = time.Now()
	call.GRPCCode = status.Code(err).String()
	call.BusinessCode = sdk.ErrorCodeFrom(err)
	call.ContextCode = status.FromContextError(ctx.Err()).Code().String()
	call.TransportEntered = trace.entered.Load()
	call.BodyAttempted = trace.body.Load()
	call.BodyStartedAtUnixNano = trace.detail.bodyStarted.Load()
	call.BodyDeadlineSet = trace.detail.bodyDeadlineSet.Load()
	call.BodyDeadlineRemaining = time.Duration(trace.detail.bodyRemaining.Load())
	call.Phase = sdkPhaseName(trace.detail.phase.Load())
	gateway.RecordWashCall(ctx, call)
}
