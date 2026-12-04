package orderclient

import "errors"

const recoveryCursorExpired = "orderclient: trading event cursor requires a new snapshot"

// ErrResnapshotRequired includes stream replacement, rollback, expired replay
// ranges and a changed subscription scope. Callers must not silently skip ahead.
var ErrResnapshotRequired = errors.New(recoveryCursorExpired)

type TradingCursor struct {
	SubjectFilter  string
	Stream         string
	Epoch          string
	StreamSequence uint64
	UserID         int64
	FundID         int64
}

// TradingStreamState comes from JetStream stream info. Epoch is the stream's
// himalaya.events_epoch metadata; the subscription must cover the same scope.
type TradingStreamState struct {
	SubjectFilter string
	Stream        string
	Epoch         string
	FirstSequence uint64
	LastSequence  uint64
	UserID        int64
	FundID        int64
}

// ValidateTradingCursor runs before resuming from StreamSequence+1. Filtering
// subjects can create legitimate stream sequence gaps, so never require +1
// between individual delivered messages.
func ValidateTradingCursor(cursor TradingCursor, state TradingStreamState) error {
	if cursor.Stream != TradingEventStream || state.Stream != cursor.Stream {
		return ErrResnapshotRequired
	}
	if cursor.Epoch == "" || cursor.Epoch != state.Epoch {
		return ErrResnapshotRequired
	}
	if cursor.UserID <= 0 || cursor.FundID <= 0 || cursor.UserID != state.UserID || cursor.FundID != state.FundID || cursor.SubjectFilter == "" || cursor.SubjectFilter != state.SubjectFilter {
		return ErrResnapshotRequired
	}
	if cursor.StreamSequence > state.LastSequence {
		return ErrResnapshotRequired
	}
	if state.FirstSequence > 0 && cursor.StreamSequence < state.FirstSequence-1 {
		return ErrResnapshotRequired
	}
	return nil
}
