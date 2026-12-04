package himalaya

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// snapshotQueryPeer holds the market and fund-snapshot reads at a barrier
// until both have started. The superseded per-part fund calls fail.
type snapshotQueryPeer struct {
	sdkPeer
	barrier    sync.WaitGroup
	started    chan struct{}
	failMarket bool
	stopped    atomic.Int32
	legacy     atomic.Int32
}

func newSnapshotQueryPeer(failMarket bool) *snapshotQueryPeer {
	peer := &snapshotQueryPeer{started: make(chan struct{}), failMarket: failMarket}
	peer.barrier.Add(2)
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

func (p *snapshotQueryPeer) GetFundSnapshot(ctx context.Context, request *pb.GetFundSnapshotRequest) (*pb.GetFundSnapshotResponse, error) {
	defer p.stopped.Add(1)
	if err := p.arrive(ctx); err != nil {
		return nil, err
	}
	if p.failMarket {
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	return p.sdkPeer.GetFundSnapshot(ctx, request)
}

func (p *snapshotQueryPeer) GetAccount(context.Context, *pb.GetAccountRequest) (*pb.GetAccountResponse, error) {
	p.legacy.Add(1)
	return nil, status.Error(codes.Internal, "superseded account read")
}

func (p *snapshotQueryPeer) ListOrders(context.Context, *pb.ListOrdersRequest) (*pb.ListOrdersResponse, error) {
	p.legacy.Add(1)
	return nil, status.Error(codes.Internal, "superseded order read")
}

func (p *snapshotQueryPeer) ListPositions(context.Context, *pb.ListPositionsRequest) (*pb.ListPositionsResponse, error) {
	p.legacy.Add(1)
	return nil, status.Error(codes.Internal, "superseded position read")
}

func healthyMarket(symbol string) *pb.GetMarketResponse {
	return &pb.GetMarketResponse{
		Market: &pb.MarketView{Symbol: symbol, Status: 1, EffectiveQuotePrecision: 2, EffectiveBasePrecision: 3, PriceTickTicks: 1, BaseIncrement: 1, BaseMinSize: 1},
		Health: &pb.MarketHealth{Ok: true, MarkPriceTicks: 10000},
	}
}

var testScope = Scope{UserID: 10001, FundID: 10001, Symbol: "BTCUSDT"}

func TestSnapshotReadsFundInOneCallAlongsideMarket(t *testing.T) {
	t.Parallel()
	peer := newSnapshotQueryPeer(false)
	peer.openOrders = []*pb.OrderRow{{OrderId: 7, UserId: testScope.UserID, FundId: testScope.FundID, Symbol: testScope.Symbol, Price: "100", Quantity: 1}}
	client := sdkClient(t, peer, nil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	snapshot, err := client.readSDK(ctx, testScope)
	if err != nil || snapshot == nil {
		t.Fatalf("market and fund snapshot did not overlap: %v", err)
	}
	if got := peer.legacy.Load(); got != 0 {
		t.Fatalf("observation still made %d per-part fund calls", got)
	}
	if snapshot.Account.GetUserId() != testScope.UserID || len(snapshot.Orders) != 1 || snapshot.Orders[0].GetOrderId() != 7 {
		t.Fatalf("fund snapshot not carried into the observation: %+v", snapshot)
	}
	if snapshot.ReadAt.Before(snapshot.StartedAt) || snapshot.StartedAt.IsZero() {
		t.Fatal("observation lost its original freshness interval")
	}
}

func TestSnapshotReadFailureCancelsAndJoinsOtherReadBeforeReturning(t *testing.T) {
	t.Parallel()
	peer := newSnapshotQueryPeer(true)
	client := sdkClient(t, peer, nil)
	if _, err := client.readSDK(t.Context(), testScope); status.Code(err) != codes.Unavailable {
		t.Fatalf("market failure lost: %v", err)
	}
	// The server observes the cancellation asynchronously.
	for deadline := time.Now().Add(time.Second); peer.stopped.Load() != 2; {
		if time.Now().After(deadline) {
			t.Fatal("failed observation left the fund snapshot read running")
		}
		time.Sleep(time.Millisecond)
	}
	if _, ok := client.cachedMarket(testScope.Symbol); ok {
		t.Fatal("failed market read was cached")
	}
}

func TestSnapshotRejectsFundRowsOutsideScope(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"order_symbol", "order_fund", "position_fund"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			peer := &countingMarketPeer{}
			row := &pb.OrderRow{OrderId: 1, UserId: testScope.UserID, FundId: testScope.FundID, Symbol: testScope.Symbol, Price: "100", Quantity: 1}
			peer.openOrders = []*pb.OrderRow{row}
			switch kind {
			case "position_fund":
				peer.wrongFund = true
			case "order_symbol":
				row.Symbol = "ETHUSDT"
			case "order_fund":
				row.FundId++
			}
			if _, err := sdkClient(t, peer, nil).readSDK(t.Context(), testScope); !errors.Is(err, ErrInvalidSnapshot) {
				t.Fatalf("%s outside the observed fund accepted: %v", kind, err)
			}
		})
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
