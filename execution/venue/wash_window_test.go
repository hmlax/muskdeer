package venue

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hmlax/muskdeer/deer/trading/native"
)

func TestWashReplayWindowAllowsUnseenOutOfOrderEventsWithoutReplayingUnknown(t *testing.T) {
	var window washSourceWindow
	for _, id := range []int64{104, 102, 103, 101} {
		if !window.admit(id) {
			t.Fatalf("fresh in-flight event rejected: %d", id)
		}
	}
	for _, id := range []int64{101, 104, 102, 103} {
		if window.admit(id) {
			t.Fatalf("previously admitted event replayed: %d", id)
		}
	}
	for id := int64(105); id < 105+native.WashSourceReplayWindow*2; id++ {
		if !window.admit(id) {
			t.Fatalf("later source blocked: %d", id)
		}
	}
	if window.admit(101) || len(window.seen) > native.WashSourceReplayWindow {
		t.Fatal("retired UNKNOWN identity replayed or replay memory grew unbounded")
	}
}

func TestWashReplayWindowClaimsConcurrentDuplicateOnlyOnce(t *testing.T) {
	var window washSourceWindow
	var accepted atomic.Int64
	var joined sync.WaitGroup
	for range 100 {
		joined.Go(func() {
			if window.admit(100) {
				accepted.Add(1)
			}
		})
	}
	joined.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("duplicate claims admitted: %d", accepted.Load())
	}
}
