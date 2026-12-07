package native

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
)

// liveWash publishes edited settings as the control loop would after a live
// edit: a fresh copy, changed before it is stored.
func liveWash(live *washLive, change func(*venueconfig.RuntimeConfig)) {
	next := *live.settings()
	next.Venue = proto.CloneOf(next.Venue)
	change(&next)
	live.current.Store(&next)
}

// Each event is sized from the settings current when it is prepared, so a
// live quantity or fraction edit applies to the next source trade.
func TestWashEventsUseCurrentLiveQuantity(t *testing.T) {
	live := newWashLive(sourceWashConfig())
	var sent []string
	send := func(_ context.Context, input *pb.WashTradeRequest) error {
		sent = append(sent, input.Quantity)
		return nil
	}
	stats := &washSourceStats{}
	publishWashSource(t.Context(), live, "BTCUSDT", &washObservation{trade: sourceWashTrade("41")}, send, stats)
	liveWash(live, func(next *venueconfig.RuntimeConfig) {
		venue := next.Venue
		venue.QuantityFraction = "0.5"
		venue.SyntheticTape.Profiles[0].Quantity = "0.05"
	})
	publishWashSource(t.Context(), live, "BTCUSDT", &washObservation{trade: sourceWashTrade("42")}, send, stats)
	if len(sent) != 2 || sent[0] != "0.008" || sent[1] != "0.04" {
		t.Fatalf("live quantity not applied: %v", sent)
	}
	if live.startup.Venue.QuantityFraction != "0.1" || live.startup.Venue.SyntheticTape.Profiles[0].Quantity != "0.01" {
		t.Fatal("live settings modified the startup snapshot")
	}
}

// Switching a following WashTrade to a sampling interval stops new admissions
// and returns errWashRestructure, so the worker resubscribes with the new
// structure instead of reporting a failure.
func TestFollowingWashRestructuresOnLiveIntervalChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		live := newWashLive(sourceWashConfig())
		updates := make(chan *washObservation)
		failure := make(chan error)
		done := make(chan error, 1)
		go func() {
			done <- followWashSource(t.Context(), live, "BTCUSDT", updates, failure, func(context.Context, *pb.WashTradeRequest) error { return nil }, sourceWashLogger(t))
		}()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("unchanged sampling ended the subscription: %v", err)
		default:
		}
		liveWash(live, func(next *venueconfig.RuntimeConfig) {
			next.Venue.SyntheticTape.Interval = durationpb.New(200 * time.Millisecond)
		})
		time.Sleep(washControlInterval)
		synctest.Wait()
		if err := <-done; !errors.Is(err, errWashRestructure) {
			t.Fatalf("err=%v", err)
		}
	})
}
