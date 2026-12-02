// Package washflow carries optional, bounded diagnostic timestamps. It never
// authorizes a publication or changes a source deadline.
package washflow

import (
	"context"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/metadata"
)

const header = "x-muskdeer-wash-timing"

type contextKey struct{}

// Timing belongs to a single source event, before the execution RPC.
type Timing struct {
	Received   time.Time
	Dequeued   time.Time
	Prepared   time.Time
	RulesStart time.Time
	RulesDone  time.Time
	Calling    time.Time
}

// With binds a copy of request-scoped diagnostics, preserving cancellation.
func With(ctx context.Context, timing Timing) context.Context {
	return context.WithValue(ctx, contextKey{}, timing)
}

// From retrieves the strategy's local diagnostic copy.
func From(ctx context.Context) (Timing, bool) {
	timing, ok := ctx.Value(contextKey{}).(Timing)
	return timing, ok
}

// Outgoing attaches only six integer timestamps, never business values.
func Outgoing(ctx context.Context, timing Timing) context.Context {
	values := []time.Time{timing.Received, timing.Dequeued, timing.Prepared, timing.RulesStart, timing.RulesDone, timing.Calling}
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.FormatInt(value.UnixNano(), 10)
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set(header, strings.Join(parts, ","))
	return metadata.NewOutgoingContext(ctx, md)
}

// Incoming ignores absent, malformed or unordered diagnostics. Invalid timing
// must never reject, admit or repeat a business request.
func Incoming(ctx context.Context) (Timing, bool) {
	md, _ := metadata.FromIncomingContext(ctx)
	values := md.Get(header)
	if len(values) != 1 || len(values[0]) > 128 {
		return Timing{}, false
	}
	parts := strings.Split(values[0], ",")
	if len(parts) != 6 {
		return Timing{}, false
	}
	var valuesAt [6]time.Time
	var previous int64
	for i, part := range parts {
		ns, err := strconv.ParseInt(part, 10, 64)
		if err != nil || ns <= 0 || ns < previous {
			return Timing{}, false
		}
		valuesAt[i], previous = time.Unix(0, ns), ns
	}
	return Timing{
		Received:   valuesAt[0],
		Dequeued:   valuesAt[1],
		Prepared:   valuesAt[2],
		RulesStart: valuesAt[3],
		RulesDone:  valuesAt[4],
		Calling:    valuesAt[5],
	}, true
}
