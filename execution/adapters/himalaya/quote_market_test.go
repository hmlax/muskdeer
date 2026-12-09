package himalaya

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	pb "gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
)

// marketOnlyPeer answers market reads and counts any fund read, which a
// market-only read must never make.
type marketOnlyPeer struct {
	countingMarketPeer
	funds atomic.Int32
}

// GetMarket answers a market a full read would accept: a leverage cap and
// parseable fee rates on top of the counted healthy answer.
func (p *marketOnlyPeer) GetMarket(ctx context.Context, request *pb.GetMarketRequest) (*pb.GetMarketResponse, error) {
	response, err := p.countingMarketPeer.GetMarket(ctx, request)
	if err == nil {
		response.Market.MaxLeverage, response.Market.MakerFeeRate, response.Market.TakerFeeRate = 20, "0.0002", "0.0005"
	}
	return response, err
}

func (p *marketOnlyPeer) GetFundSnapshot(ctx context.Context, request *pb.GetFundSnapshotRequest) (*pb.GetFundSnapshotResponse, error) {
	p.funds.Add(1)
	return p.countingMarketPeer.GetFundSnapshot(ctx, request)
}

// The direct maker refreshes market rules, health and mark price on rounds
// that carry their account view: one GetMarket, shared with Read's one-second
// reuse, and no fund read.
func TestQuoteMarketReadSkipsTheFundAndSharesTheReuse(t *testing.T) {
	t.Parallel()
	peer := &marketOnlyPeer{}
	client := sdkClient(t, peer, nil)
	now := time.Now()
	client.marketNow = func() time.Time { return now }
	want := &commonv1.VenueMarket{
		PriceTick:       "0.01",
		QuantityStep:    "0.001",
		MinimumQuantity: "0.001",
		MaximumQuantity: "0",
		MinimumNotional: "0",
		MarkPrice:       "100",
		MaximumLeverage: 20,
		WorstFeeRate:    "0.0005",
		BestBid:         "0",
		BestAsk:         "0",
	}
	for range 3 {
		market, err := client.ReadQuoteMarket(t.Context(), testScope)
		if err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(market, want) {
			t.Fatalf("market-only read %v, want %v", market, want)
		}
	}
	if markets, funds := peer.markets.Load(), peer.funds.Load(); markets != 1 || funds != 0 {
		t.Fatalf("GetMarket=%d GetFundSnapshot=%d, want one reused market read and no fund read", markets, funds)
	}
	// The reuse is the one Read keeps: a full read inside the window reads
	// the fund but not the market again.
	if _, err := client.readSDK(t.Context(), testScope); err != nil {
		t.Fatal(err)
	}
	if markets, funds := peer.markets.Load(), peer.funds.Load(); markets != 1 || funds != 1 {
		t.Fatalf("GetMarket=%d GetFundSnapshot=%d, want the full read to share the market", markets, funds)
	}
	now = now.Add(marketReuse)
	if _, err := client.ReadQuoteMarket(t.Context(), testScope); err != nil {
		t.Fatal(err)
	}
	if markets, funds := peer.markets.Load(), peer.funds.Load(); markets != 2 || funds != 1 {
		t.Fatalf("GetMarket=%d GetFundSnapshot=%d after the reuse window, want one more market read only", markets, funds)
	}
}

// An unhealthy market refuses the round, as a full read would, and is not
// reused by the next one.
func TestQuoteMarketReadRefusesAnUnhealthyMarket(t *testing.T) {
	t.Parallel()
	peer := &marketOnlyPeer{}
	peer.unhealthy.Store(true)
	client := sdkClient(t, peer, nil)
	for range 2 {
		if _, err := client.ReadQuoteMarket(t.Context(), testScope); !errors.Is(err, ErrInvalidSnapshot) {
			t.Fatalf("unhealthy market accepted: %v", err)
		}
	}
	if got := peer.markets.Load(); got != 2 {
		t.Fatalf("unhealthy market reused: %d GetMarket calls, want 2", got)
	}
	if got := peer.funds.Load(); got != 0 {
		t.Fatalf("market-only read made %d fund reads", got)
	}
}

func TestQuoteMarketReadRejectsInvalidScope(t *testing.T) {
	t.Parallel()
	peer := &marketOnlyPeer{}
	client := sdkClient(t, peer, nil)
	bad := testScope
	bad.FundID = 0
	if _, err := client.ReadQuoteMarket(t.Context(), bad); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid scope accepted: %v", err)
	}
	if peer.markets.Load() != 0 {
		t.Fatal("invalid scope reached the venue")
	}
}
