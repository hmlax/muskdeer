package native

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	values "github.com/hmlax/muskdeer/deer/trading/native"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type concurrentWashExecution struct {
	pb.ExecutionClient
	reads   atomic.Int64
	writes  atomic.Int64
	loaded  chan struct{}
	release <-chan struct{}
	oldDone <-chan struct{}
}

func (c *concurrentWashExecution) GetWashMarket(ctx context.Context, _ *pb.WashMarketRequest, _ ...grpc.CallOption) (*pb.WashMarketRules, error) {
	c.reads.Add(1)
	if c.loaded != nil {
		c.loaded <- struct{}{}
	}
	if c.release != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.release:
		}
	}
	return &pb.WashMarketRules{
		Market: &common.VenueMarket{
			PriceTick:       "0.1",
			QuantityStep:    "0.001",
			MinimumQuantity: "0.001",
			MaximumQuantity: "1",
			MinimumNotional: "0.5",
		},
		ValidUntilMs: time.Now().Add(time.Second).UnixMilli(),
	}, nil
}

func (c *concurrentWashExecution) WashTrade(_ context.Context, input *pb.WashTradeRequest, _ ...grpc.CallOption) (*common.SyntheticTapeResult, error) {
	c.writes.Add(1)
	if input.GetTrade().EventId == "40" && c.oldDone != nil {
		<-c.oldDone
		return nil, status.Error(codes.DeadlineExceeded, "test old reply")
	}
	return &common.SyntheticTapeResult{State: values.SyntheticPublished}, nil
}

func TestWashPipelineSharesOneRuleLoadAndCanceledWaiterDoesNotCancelOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		releaseAll := sync.OnceFunc(func() { close(release) })
		defer releaseAll()
		client := &concurrentWashExecution{
			loaded:  make(chan struct{}, 4),
			release: release,
		}
		sender := &washSender{live: newWashLive(sourceWashConfig())}
		ownerDone := make(chan error, 1)
		go func() { _, err := sender.currentRules(t.Context(), client, "BTCUSDT"); ownerDone <- err }()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		waiterDone := make(chan error, 1)
		go func() { _, err := sender.currentRules(ctx, client, "BTCUSDT"); waiterDone <- err }()
		var joined sync.WaitGroup
		for range 3 {
			joined.Go(func() {
				if _, err := sender.currentRules(t.Context(), client, "BTCUSDT"); err != nil {
					t.Error(err)
				}
			})
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		if err := <-waiterDone; err != context.Canceled {
			t.Fatal(err)
		}
		if client.reads.Load() != 1 {
			t.Fatal("parallel source events duplicated rule loading")
		}
		releaseAll()
		synctest.Wait()
		joined.Wait()
		if err := <-ownerDone; err != nil {
			t.Fatal(err)
		}
		if client.reads.Load() != 1 || sender.rules == nil {
			t.Fatal("canceled waiter invalidated rule owner")
		}
	})
}

func TestWashOldFailedReplyCannotInvalidateNewerRuleSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		releaseAll := sync.OnceFunc(func() { close(release) })
		defer releaseAll()
		client := &concurrentWashExecution{oldDone: release}
		sender := &washSender{live: newWashLive(sourceWashConfig())}
		input := func(id string) *pb.WashTradeRequest {
			return &pb.WashTradeRequest{
				Symbol: "BTCUSDT",
				Source: &pb.WashTradeRequest_Trade{Trade: sourceWashTrade(id)},
			}
		}
		done := make(chan error, 1)
		go func() { _, err := sender.send(t.Context(), client, input("40")); done <- err }()
		synctest.Wait()
		time.Sleep(1100 * time.Millisecond)
		if _, err := sender.send(t.Context(), client, input("41")); err != nil {
			t.Fatal(err)
		}
		if client.reads.Load() != 2 {
			t.Fatal("expired rules were reused")
		}
		releaseAll()
		synctest.Wait()
		if err := <-done; status.Code(err) != codes.DeadlineExceeded {
			t.Fatal(err)
		}
		if _, err := sender.send(t.Context(), client, input("42")); err != nil {
			t.Fatal(err)
		}
		if client.reads.Load() != 2 || client.writes.Load() != 3 {
			t.Fatal("old failure discarded newer snapshot or replayed a write")
		}
	})
}
