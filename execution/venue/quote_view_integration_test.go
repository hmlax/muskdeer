//go:build integration

package venue

import (
	"context"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// viewSlideClient counts account and market-only reads on top of the slide
// client, which rests every placement and confirms every cancellation.
type viewSlideClient struct {
	*slideClient
	market  *common.VenueMarket
	reads   atomic.Int64
	markets atomic.Int64
}

func (c *viewSlideClient) Read(ctx context.Context, scope gateway.Scope) (*gateway.Observation, error) {
	c.reads.Add(1)
	return c.slideClient.Read(ctx, scope)
}

func (c *viewSlideClient) ReadQuoteMarket(context.Context, gateway.Scope) (*common.VenueMarket, error) {
	c.markets.Add(1)
	return proto.CloneOf(c.market), nil
}

// A round that moved the whole ladder on receipts keeps a view holding
// exactly the orders the venue holds. The next round starts from it with a
// market read only; with nothing to change it sends nothing, reads no account
// and keeps the view again.
func TestMakerRoundCarriesAViewMatchingTheVenue(t *testing.T) {
	runtime, cycle, wanted, slide := slideSetup(t)
	cycle.viewUntimed = true
	cycle.snapshot.Available = "1000000"
	client := &viewSlideClient{slideClient: slide, market: proto.CloneOf(cycle.snapshot.Market)}
	runtime.client.Store(&gatewaySession{Client: client})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := runtime.maintainCurrentDepth(ctx, cycle, wanted, true); err != nil {
		t.Fatal(err)
	}
	held := runtime.quoteView.Load()
	if held == nil {
		t.Fatal("a round that moved the ladder on receipts kept no view")
	}
	kept := make(map[string]string, len(held.snapshot.Orders))
	for _, order := range held.snapshot.Orders {
		kept[order.OrderId] = order.Side
	}
	slide.mu.Lock()
	venue := make(map[string]string, len(slide.live))
	for id, side := range slide.live {
		venue[id] = string(side)
	}
	calls := len(slide.log)
	slide.mu.Unlock()
	if !maps.Equal(kept, venue) || len(kept) != 40 {
		t.Fatalf("kept %d orders %v, want exactly the venue's %d %v", len(kept), slices.Sorted(maps.Keys(kept)), len(venue), slices.Sorted(maps.Keys(venue)))
	}

	view, err := runtime.quoteRoundSnapshot(ctx, cycle.profile, cycle.lease, cycle.plan, cycle.authority.Book)
	if err != nil {
		t.Fatal(err)
	}
	if !view.carried || client.reads.Load() != 0 || client.markets.Load() != 1 {
		t.Fatalf("carried=%t account reads=%d market reads=%d, want the next round on the kept view", view.carried, client.reads.Load(), client.markets.Load())
	}
	retained, err := retainMakerQuotes(cycle.profile, view.snapshot, wanted, quoteSizeRefreshesPerSide)
	if err != nil {
		t.Fatal(err)
	}
	next := &quoteCycle{
		profile:         cycle.profile,
		plan:            cycle.plan,
		fullReplacement: true,
		authority:       cycle.authority,
		targets:         quoteMaintenanceOrder(cycle.plan.Targets, view.snapshot),
		snapshot:        view.snapshot,
		retained:        retained,
		result:          &pb.QuoteResult{},
		budget:          cycle.budget,
		viewUntimed:     true,
		viewCarried:     view.carried,
		viewEpoch:       view.epoch,
	}
	result, err := runtime.maintainCurrentDepth(ctx, next, wanted, true)
	if err != nil {
		t.Fatal(err)
	}
	slide.mu.Lock()
	after := len(slide.log)
	slide.mu.Unlock()
	if result.Placed != 0 || result.Cancelled != 0 || after != calls || client.reads.Load() != 0 {
		t.Fatalf("placed=%d cancelled=%d venue calls=%d account reads=%d, want an empty round with no call at all", result.Placed, result.Cancelled, after-calls, client.reads.Load())
	}
	if again := runtime.quoteView.Load(); again == nil || len(again.snapshot.Orders) != 40 {
		t.Fatal("the empty round did not keep its view for the next one")
	}
}
