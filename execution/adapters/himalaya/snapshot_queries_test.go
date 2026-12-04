package himalaya

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// snapshotQueryPeer holds market, account and opening-order reads at a
// barrier until all three have started; positions must follow orders.
type snapshotQueryPeer struct {
	sdkPeer
	barrier       sync.WaitGroup
	started       chan struct{}
	failMarket    bool
	stopped       atomic.Int32
	ordersRead    atomic.Bool
	positionsRead atomic.Bool
}

func newSnapshotQueryPeer(failMarket bool) *snapshotQueryPeer {
	peer := &snapshotQueryPeer{started: make(chan struct{}), failMarket: failMarket}
	peer.barrier.Add(3)
	go func() {
		peer.barrier.Wait()
		close(peer.started)
	}()
	return peer
}

func (p *snapshotQueryPeer) arrive(ctx context.Context) error {
	p.barrier.Done()
	select {
	case <-p.started:
		return nil
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	}
}

func (p *snapshotQueryPeer) GetMarket(ctx context.Context, request *pb.GetMarketRequest) (*pb.GetMarketResponse, error) {
	defer p.stopped.Add(1)
	if err := p.arrive(ctx); err != nil {
		return nil, err
	}
	if p.failMarket {
		return nil, status.Error(codes.Unavailable, "market read failed")
	}
	return healthyMarket(request.Symbol), nil
}

func (p *snapshotQueryPeer) GetAccount(ctx context.Context, request *pb.GetAccountRequest) (*pb.GetAccountResponse, error) {
	defer p.stopped.Add(1)
	if err := p.arrive(ctx); err != nil {
		return nil, err
	}
	if p.failMarket {
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	return p.sdkPeer.GetAccount(ctx, request)
}

func (p *snapshotQueryPeer) ListOrders(ctx context.Context, request *pb.ListOrdersRequest) (*pb.ListOrdersResponse, error) {
	defer p.stopped.Add(1)
	if err := p.arrive(ctx); err != nil {
		return nil, err
	}
	if p.failMarket {
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	response, err := p.sdkPeer.ListOrders(ctx, request)
	p.ordersRead.Store(true)
	return response, err
}

func (p *snapshotQueryPeer) ListPositions(ctx context.Context, request *pb.ListPositionsRequest) (*pb.ListPositionsResponse, error) {
	if !p.ordersRead.Load() {
		return nil, status.Error(codes.Internal, "positions read before opening obligations completed")
	}
	p.positionsRead.Store(true)
	return p.sdkPeer.ListPositions(ctx, request)
}

func healthyMarket(symbol string) *pb.GetMarketResponse {
	return &pb.GetMarketResponse{
		Market: &pb.MarketView{Symbol: symbol, Status: 1, EffectiveQuotePrecision: 2, EffectiveBasePrecision: 3, PriceTickTicks: 1, BaseIncrement: 1, BaseMinSize: 1},
		Health: &pb.MarketHealth{Ok: true, MarkPriceTicks: 10000},
	}
}

var testScope = Scope{UserID: 10001, FundID: 10001, Symbol: "BTCUSDT"}

func TestSnapshotOverlapsMarketAccountAndOrdersThenReadsPositions(t *testing.T) {
	t.Parallel()
	peer := newSnapshotQueryPeer(false)
	client := sdkClient(t, peer, nil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	snapshot, err := client.readSDK(ctx, testScope)
	if err != nil || snapshot == nil || !peer.ordersRead.Load() || !peer.positionsRead.Load() {
		t.Fatalf("market, account and orders did not overlap, or positions preceded orders: %v", err)
	}
	if snapshot.ReadAt.Before(snapshot.StartedAt) || snapshot.StartedAt.IsZero() {
		t.Fatal("concurrent observation lost its original freshness interval")
	}
}

func TestSnapshotReadFailureCancelsAndJoinsOtherReadsBeforeReturning(t *testing.T) {
	t.Parallel()
	peer := newSnapshotQueryPeer(true)
	client := sdkClient(t, peer, nil)
	if _, err := client.readSDK(t.Context(), testScope); status.Code(err) != codes.Unavailable {
		t.Fatalf("market failure lost: %v", err)
	}
	// The server observes the cancellation asynchronously.
	for deadline := time.Now().Add(time.Second); peer.stopped.Load() != 3; {
		if time.Now().After(deadline) {
			t.Fatalf("failed observation left %d of 3 sibling reads running", 3-peer.stopped.Load())
		}
		time.Sleep(time.Millisecond)
	}
	if peer.positionsRead.Load() {
		t.Fatal("failed observation continued to read positions")
	}
	if _, ok := client.cachedMarket(testScope.Symbol); ok {
		t.Fatal("failed market read was cached")
	}
}

// countingMarketPeer answers every read and counts GetMarket calls.
type countingMarketPeer struct {
	sdkPeer
	markets   atomic.Int32
	unhealthy atomic.Bool
}

func (p *countingMarketPeer) GetMarket(_ context.Context, request *pb.GetMarketRequest) (*pb.GetMarketResponse, error) {
	p.markets.Add(1)
	response := healthyMarket(request.Symbol)
	response.Health.Ok = !p.unhealthy.Load()
	return response, nil
}

func TestSnapshotReusesHealthyMarketWithinOneSecond(t *testing.T) {
	t.Parallel()
	peer := &countingMarketPeer{}
	client := sdkClient(t, peer, nil)
	now := time.Now()
	client.marketNow = func() time.Time { return now }
	for range 3 {
		if _, err := client.readSDK(t.Context(), testScope); err != nil {
			t.Fatal(err)
		}
	}
	if got := peer.markets.Load(); got != 1 {
		t.Fatalf("GetMarket called %d times within the reuse window, want 1", got)
	}
	now = now.Add(marketReuse)
	if _, err := client.readSDK(t.Context(), testScope); err != nil {
		t.Fatal(err)
	}
	if got := peer.markets.Load(); got != 2 {
		t.Fatalf("GetMarket called %d times after the reuse window, want 2", got)
	}
	other := testScope
	other.Symbol = "ETHUSDT"
	if _, err := client.readSDK(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	if got := peer.markets.Load(); got != 3 {
		t.Fatal("a market read was shared across symbols")
	}
}

func TestSnapshotNeverReusesUnhealthyMarket(t *testing.T) {
	t.Parallel()
	peer := &countingMarketPeer{}
	peer.unhealthy.Store(true)
	client := sdkClient(t, peer, nil)
	for range 2 {
		if _, err := client.readSDK(t.Context(), testScope); err != nil {
			t.Fatal(err)
		}
	}
	if got := peer.markets.Load(); got != 2 {
		t.Fatalf("unhealthy market reused: %d GetMarket calls, want 2", got)
	}
}
