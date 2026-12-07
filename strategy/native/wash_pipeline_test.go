package native

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	values "github.com/hmlax/muskdeer/deer/trading/native"
)

func TestSourceWashPipelineDoesNotQueueBehindPreviousReceiptAndStaysBounded(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		market := &washMarket{incoming: make(chan *common.VenueTrade, 10)}
		started := make(chan string, 10)
		release := make(chan struct{})
		releaseAll := sync.OnceFunc(func() { close(release) })
		defer releaseAll()
		done := make(chan error, 1)
		go func() {
			done <- subscribeWash(ctx, newWashLive(sourceWashConfig()), "BTCUSDT", market, func(work context.Context, input *pb.WashTradeRequest) error {
				started <- input.GetTrade().EventId
				deadline, _ := work.Deadline()
				if deadline.After(time.UnixMilli(input.GetTrade().ValidUntilMs)) {
					t.Error("pipeline extended source deadline")
				}
				select {
				case <-work.Done():
					return work.Err()
				case <-release:
					return domain.ErrOutcomeUnknown
				}
			}, sourceWashLogger(t))
		}()
		for _, id := range []string{"40", "41", "42", "43", "44", "44", "39"} {
			market.incoming <- sourceWashTrade(id)
		}
		synctest.Wait()
		if len(started) != 4 {
			t.Fatalf("source still serialized behind a receipt or exceeded four calls: got %d", len(started))
		}
		seen := make(map[string]bool)
		for range 4 {
			id := <-started
			if seen[id] {
				t.Fatalf("source replayed: %s", id)
			}
			seen[id] = true
		}
		release <- struct{}{}
		synctest.Wait()
		if len(started) != 1 || <-started != "44" {
			t.Fatal("one completion did not admit exactly the next fresh event")
		}
		releaseAll()
		synctest.Wait()
		if len(started) != 0 {
			t.Fatal("UNKNOWN, duplicate or earlier source was replayed")
		}
		cancel()
		synctest.Wait()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}

func TestSourceWashPipelineCancellationJoinsEveryInFlightCall(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		market := &washMarket{incoming: make(chan *common.VenueTrade, 4)}
		started := make(chan struct{}, 4)
		release := make(chan struct{})
		releaseAll := sync.OnceFunc(func() { close(release) })
		defer releaseAll()
		done := make(chan error, 1)
		go func() {
			done <- subscribeWash(ctx, newWashLive(sourceWashConfig()), "BTCUSDT", market, func(work context.Context, _ *pb.WashTradeRequest) error {
				started <- struct{}{}
				<-release
				return work.Err()
			}, sourceWashLogger(t))
		}()
		for _, id := range []string{"40", "41", "42", "43"} {
			market.incoming <- sourceWashTrade(id)
		}
		synctest.Wait()
		if len(started) != 4 {
			t.Fatalf("pipeline did not fill: %d", len(started))
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("worker returned before all calls joined: %v", err)
		default:
		}
		releaseAll()
		synctest.Wait()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}

func TestSourceWashPipelineKeepsQuietSourceQuiet(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		market := &washMarket{incoming: make(chan *common.VenueTrade, 1)}
		calls := make(chan struct{}, 1)
		done := make(chan error, 1)
		go func() {
			done <- subscribeWash(ctx, newWashLive(sourceWashConfig()), "BTCUSDT", market, func(context.Context, *pb.WashTradeRequest) error { calls <- struct{}{}; return nil }, sourceWashLogger(t))
		}()
		time.Sleep(2 * values.TradeAge)
		synctest.Wait()
		if len(calls) != 0 {
			t.Fatal("pipeline invented source events")
		}
		cancel()
		synctest.Wait()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}

func TestSourceWashPipelineDrainsAcceptedCallsOnSourceFailure(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	synctest.Test(t, func(t *testing.T) {
		updates := make(chan *washObservation, 4)
		failure := make(chan error, 1)
		started := make(chan context.Context, 4)
		release := make(chan struct{})
		releaseAll := sync.OnceFunc(func() { close(release) })
		defer releaseAll()
		done := make(chan error, 1)
		go func() {
			done <- followWashSource(t.Context(), newWashLive(sourceWashConfig()), "BTCUSDT", updates, failure, func(ctx context.Context, _ *pb.WashTradeRequest) error {
				started <- ctx
				<-release
				return domain.ErrOutcomeUnknown
			}, sourceWashLogger(t))
		}()
		for _, id := range []string{"40", "41", "42", "43"} {
			updates <- &washObservation{
				trade:      sourceWashTrade(id),
				receivedAt: time.Now(),
			}
		}
		synctest.Wait()
		want := errors.New("source overflow")
		failure <- want
		synctest.Wait()
		if len(started) != 4 {
			t.Fatalf("pipeline did not fill: %d", len(started))
		}
		for range 4 {
			if ctx := <-started; ctx.Err() != nil {
				t.Fatal("source failure canceled an already sent call")
			}
		}
		select {
		case err := <-done:
			t.Fatalf("source failure returned before draining calls: %v", err)
		default:
		}
		releaseAll()
		synctest.Wait()
		if err := <-done; !errors.Is(err, want) {
			t.Fatal(err)
		}
	})
}
