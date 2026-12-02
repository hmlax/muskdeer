package rpcclient

import (
	"context"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/metadata"
)

const callTimingHeader = "x-muskdeer-rpc-timing"

type callTimingKey struct{}

// CallTiming describes admission/setup of one unary call, excluding its reply.
type CallTiming struct {
	Started  time.Time
	Admitted time.Time
	Ready    time.Time
}

// WithCallTiming opts one call into bounded timestamp metadata, not tracing or
// business configuration. It does not alter the deadline or admission limit.
func WithCallTiming(ctx context.Context) context.Context {
	return context.WithValue(ctx, callTimingKey{}, true)
}

func startCallTiming(ctx context.Context) CallTiming {
	if ctx == nil {
		return CallTiming{}
	}
	if enabled, _ := ctx.Value(callTimingKey{}).(bool); enabled {
		return CallTiming{Started: time.Now()}
	}
	return CallTiming{}
}

func outgoingCallTiming(ctx context.Context, timing CallTiming) context.Context {
	if timing.Started.IsZero() {
		return ctx
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set(callTimingHeader, strings.Join([]string{
		strconv.FormatInt(timing.Started.UnixNano(), 10),
		strconv.FormatInt(timing.Admitted.UnixNano(), 10),
		strconv.FormatInt(time.Now().UnixNano(), 10),
	}, ","))
	return metadata.NewOutgoingContext(ctx, md)
}

// IncomingCallTiming returns optional diagnostics; it conveys no authority.
func IncomingCallTiming(ctx context.Context) (CallTiming, bool) {
	md, _ := metadata.FromIncomingContext(ctx)
	values := md.Get(callTimingHeader)
	if len(values) != 1 || len(values[0]) > 64 {
		return CallTiming{}, false
	}
	parts := strings.Split(values[0], ",")
	if len(parts) != 3 {
		return CallTiming{}, false
	}
	var at [3]time.Time
	var previous int64
	for i, part := range parts {
		ns, err := strconv.ParseInt(part, 10, 64)
		if err != nil || ns <= 0 || ns < previous {
			return CallTiming{}, false
		}
		at[i], previous = time.Unix(0, ns), ns
	}
	return CallTiming{
		Started:  at[0],
		Admitted: at[1],
		Ready:    at[2],
	}, true
}
