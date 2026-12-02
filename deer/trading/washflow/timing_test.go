package washflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"
)

func TestDiagnosticTimingRoundTripPreservesContextAndRejectsInvalidMetadata(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	at := time.Now()
	timing := Timing{
		Received:   at,
		Dequeued:   at.Add(time.Millisecond),
		Prepared:   at.Add(2 * time.Millisecond),
		RulesStart: at.Add(3 * time.Millisecond),
		RulesDone:  at.Add(4 * time.Millisecond),
		Calling:    at.Add(5 * time.Millisecond),
	}
	local := With(ctx, timing)
	if got, ok := From(local); !ok || got != timing {
		t.Fatal("request-scoped diagnostic was lost")
	}
	outgoing := Outgoing(local, timing)
	before, _ := ctx.Deadline()
	after, _ := outgoing.Deadline()
	if !before.Equal(after) {
		t.Fatal("diagnostic extended deadline")
	}
	md, _ := metadata.FromOutgoingContext(outgoing)
	got, ok := Incoming(metadata.NewIncomingContext(ctx, md))
	if !ok || !got.Received.Equal(timing.Received) || !got.Calling.Equal(timing.Calling) {
		t.Fatal("timestamp precision changed")
	}
	for _, value := range []string{"", "1,2", "6,5,4,3,2,1", "1,2,3,4,5,not-time", strings.Repeat("1", 129)} {
		if _, ok := Incoming(metadata.NewIncomingContext(ctx, metadata.Pairs(header, value))); ok {
			t.Fatalf("invalid diagnostic accepted: %q", value)
		}
	}
	cancel()
	if outgoing.Err() != context.Canceled {
		t.Fatal("diagnostic detached cancellation")
	}
}
