package orderclient

import (
	"errors"
	"testing"
)

func TestTradingCursorDetectsExpiredOrReplacedStream(t *testing.T) {
	t.Parallel()
	cursor := TradingCursor{
		Stream:         TradingEventStream,
		SubjectFilter:  "os.events.v1.*.7.70",
		Epoch:          "epoch-one",
		StreamSequence: 100,
		UserID:         7,
		FundID:         70,
	}
	state := TradingStreamState{
		Stream:        TradingEventStream,
		SubjectFilter: "os.events.v1.*.7.70",
		Epoch:         "epoch-one",
		FirstSequence: 101,
		LastSequence:  200,
		UserID:        7,
		FundID:        70,
	}
	if err := ValidateTradingCursor(cursor, state); err != nil {
		t.Fatalf("ValidateTradingCursor(at retained boundary) = %v, want nil", err)
	}
	state.FirstSequence = 102
	if err := ValidateTradingCursor(cursor, state); !errors.Is(err, ErrResnapshotRequired) {
		t.Errorf("ValidateTradingCursor(expired) = %v, want ErrResnapshotRequired", err)
	}
	state.FirstSequence = 1
	state.Epoch = "epoch-two"
	if err := ValidateTradingCursor(cursor, state); !errors.Is(err, ErrResnapshotRequired) {
		t.Errorf("ValidateTradingCursor(replaced stream) = %v, want ErrResnapshotRequired", err)
	}
	state.Epoch = cursor.Epoch
	state.LastSequence = 99
	if err := ValidateTradingCursor(cursor, state); !errors.Is(err, ErrResnapshotRequired) {
		t.Errorf("ValidateTradingCursor(rollback) = %v, want ErrResnapshotRequired", err)
	}
}
