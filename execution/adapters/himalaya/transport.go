package himalaya

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	"github.com/hmlax/muskdeer/deer/tracing"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type sdkDispatchContextKey struct{}

type sdkDispatchTrace struct {
	entered atomic.Bool
	body    atomic.Bool
	detail  *sdkDispatchDetail
}

const (
	sdkAuthorizationHeader = "authorization"
	sdkProtocolHeader      = "x-orderbook-protocol"
	messageMultipleReplies = "himalaya SDK unary call returned multiple replies"
)

// invokeSDKOnce uses the provided SDK's dial/interceptor extension point.
// Commit the stream before SendMsg, as in deer/rpcclient, to prevent transparent
// replay of a business request; WithDisableRetry alone does not prevent it.
func invokeSDKOnce(ctx context.Context, method string, request, reply any, conn *grpc.ClientConn, _ grpc.UnaryInvoker, options ...grpc.CallOption) (result error) {
	ctx, span := tracing.StartChild(ctx, method, trace.WithSpanKind(trace.SpanKindClient))
	defer func() { tracing.RecordError(ctx, result); span.End() }()
	trace, _ := ctx.Value(sdkDispatchContextKey{}).(*sdkDispatchTrace)
	if trace != nil {
		trace.entered.Store(true)
		trace.setPhase(sdkPhaseStreamOpen)
	}
	// The SDK's unary interceptor has already appended authentication. NewStream
	// invokes its stream interceptor, which appends that same authentication;
	// remove the first copy so the unchanged SDK supplies exactly one of each.
	headers, _ := metadata.FromOutgoingContext(ctx)
	headers = headers.Copy()
	headers.Delete(sdkAuthorizationHeader)
	headers.Delete(sdkProtocolHeader)
	carrier := propagation.MapCarrier{}
	tracing.Propagator().Inject(ctx, carrier)
	for key, value := range carrier {
		headers.Set(key, value)
	}
	ctx = metadata.NewOutgoingContext(ctx, headers)
	options = append(options, grpc.MaxRetryRPCBufferSize(0), grpc.WaitForReady(false),
		grpc.MaxCallSendMsgSize(64*1024), grpc.MaxCallRecvMsgSize(4*1024*1024))
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{}, method, options...)
	if err != nil {
		return err
	}
	_ = stream.Context()
	if trace != nil {
		// NewStream cannot send the unary request body. Once SendMsg is
		// entered, even its error remains ambiguous; never infer no effect.
		trace.body.Store(true)
		trace.setPhase(sdkPhaseSend)
		if trace.detail != nil {
			started := time.Now()
			trace.detail.bodyStarted.Store(started.UnixNano())
			if deadline, ok := ctx.Deadline(); ok {
				trace.detail.bodyRemaining.Store(int64(deadline.Sub(started)))
				trace.detail.bodyDeadlineSet.Store(true)
			}
		}
	}
	if err := stream.SendMsg(request); err != nil && err != io.EOF {
		return err
	}
	trace.setPhase(sdkPhaseCloseSend)
	if err := stream.CloseSend(); err != nil && err != io.EOF {
		return err
	}
	trace.setPhase(sdkPhaseReceive)
	if err := stream.RecvMsg(reply); err != nil {
		return err
	}
	trace.setPhase(sdkPhaseTrailers)
	if err := stream.RecvMsg(reply); err != io.EOF {
		if err == nil {
			return status.Error(codes.Internal, messageMultipleReplies)
		}
		return err
	}
	trace.setPhase(sdkPhaseComplete)
	return nil
}
