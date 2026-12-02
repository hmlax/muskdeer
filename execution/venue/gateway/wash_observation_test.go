package gateway

import (
	"context"
	"testing"
	"time"
)

func TestWashObservationIsRequestScopedAndDoesNotAlterDeadline(t *testing.T) {
	parent, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	first, recorder := WithWashObservation(parent)
	second, other := WithWashObservation(parent)
	before, _ := parent.Deadline()
	after, _ := first.Deadline()
	if before != after {
		t.Fatal("diagnostics changed the request deadline")
	}
	call := WashCallObservation{
		StartedAt: time.Now(),
		GRPCCode:  "DeadlineExceeded",
	}
	RecordWashCall(first, call)
	got, ok := recorder.Load()
	if !ok || got.GRPCCode != call.GRPCCode {
		t.Fatal("request did not retain its own observation")
	}
	got.GRPCCode = "mutated"
	stored, _ := recorder.Load()
	if stored.GRPCCode != call.GRPCCode {
		t.Fatal("reader changed the immutable observation")
	}
	if _, ok := other.Load(); ok || WashObservationEnabled(parent) || !WashObservationEnabled(second) {
		t.Fatal("diagnostic observation escaped its request")
	}
	RecordWashCall(parent, call)
	cancel()
	if first.Err() != context.Canceled {
		t.Fatal("diagnostics detached cancellation")
	}
}
