//go:build integration

package venue

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	execution "github.com/hmlax/muskdeer/deer/pb/execution/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/longgrid"
)

func sameDecimal(t *testing.T, got decimal.Decimal, want string) bool {
	t.Helper()
	return got.Equal(decimal.RequireFromString(want))
}

func TestLongGridStartsNewRoundRightAfterTheLastLotTakesProfit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t)
	runtime := fixture.runtime()
	fixture.openFirstLot(ctx, t, runtime)
	before, versions := fixture.control(ctx, t)

	fixture.client.setPrice("101", "101.1", "101")
	fixture.evaluate(ctx, t, runtime, true, 1)
	if fixture.client.count() != 2 || !fixture.client.requests[1].ReduceOnly || !sameDecimal(t, fixture.client.requests[1].Quantity, "1") {
		t.Fatal("profit did not sell the only lot")
	}
	// The tick that learns the sale filled buys a new first lot at the current ask.
	fixture.evaluate(ctx, t, runtime, true, 1)
	if fixture.client.count() != 3 {
		t.Fatalf("flat grid sent %d requests, want a new first lot", fixture.client.count())
	}
	buy := fixture.client.requests[2]
	if buy.ReduceOnly || buy.Side != domain.SideBuy || !sameDecimal(t, buy.Price, "101.1") || !sameDecimal(t, buy.Quantity, "0.989") {
		t.Fatalf("new round request = %+v", buy)
	}
	state := fixture.cursor(ctx, t)
	if state.PendingActionId == nil || state.Started || !samePrice(t, state.NextBuyPrice, "0") || len(state.GetLots().GetItems()) != 0 {
		t.Fatalf("sold-out cursor still waits for the buyback: %v", state)
	}
	if kind := fixture.action(ctx, t, *state.PendingActionId).Kind; kind != longgrid.InitialBuy {
		t.Fatalf("new round opened with %s", kind)
	}

	fixture.evaluate(ctx, t, runtime, true, 1)
	state = fixture.cursor(ctx, t)
	lots := state.GetLots().GetItems()
	if fixture.client.count() != 3 || state.State != longgrid.Running || !state.Started || state.PendingActionId != nil || len(lots) != 1 || !samePrice(t, lots[0].EntryPrice, "101.1") || !samePrice(t, state.NextBuyPrice, "100.089") {
		t.Fatalf("new round cursor = %v, requests %d", state, fixture.client.count())
	}
	after, afterVersions := fixture.control(ctx, t)
	if !after.DesiredRunning || after.RequestedConfigVersion != before.RequestedConfigVersion || afterVersions != versions {
		t.Fatalf("new round touched the switch: %v, versions %d -> %d", after, versions, afterVersions)
	}
}

func TestLongGridStillWaitsForTheBuybackWhileOtherLotsRemain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// A wide stop lets the grid hold two lots.
	fixture := newLongGridFixture(ctx, t, func(p *common.LongGridParameters) { p.StopLossFraction = "0.05" })
	runtime := fixture.runtime()
	fixture.openFirstLot(ctx, t, runtime)

	fixture.client.setPrice("98.9", "99", "99")
	fixture.evaluate(ctx, t, runtime, true, 2)
	if fixture.client.count() != 2 || fixture.client.requests[1].ReduceOnly || len(fixture.cursor(ctx, t).GetLots().GetItems()) != 2 {
		t.Fatal("one spacing lower buy missing")
	}

	fixture.client.setPrice("100", "100.1", "100")
	fixture.evaluate(ctx, t, runtime, true, 1)
	if fixture.client.count() != 3 || !fixture.client.requests[2].ReduceOnly || !sameDecimal(t, fixture.client.requests[2].Quantity, "1.01") {
		t.Fatal("profit did not sell the lower lot")
	}
	fixture.evaluate(ctx, t, runtime, true, 2)
	state := fixture.cursor(ctx, t)
	lots := state.GetLots().GetItems()
	if fixture.client.count() != 3 || !state.Started || len(lots) != 1 || !samePrice(t, lots[0].EntryPrice, "100") || !samePrice(t, state.NextBuyPrice, "99") {
		t.Fatalf("lot still held yet cursor = %v, requests %d", state, fixture.client.count())
	}
}

func TestLongGridPartlyFilledProfitKeepsTheRestOfTheLot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t)
	runtime := fixture.runtime()
	fixture.openFirstLot(ctx, t, runtime)

	fixture.client.setPrice("101", "101.1", "101")
	fixture.client.partialQuantity = "0.4"
	fixture.evaluate(ctx, t, runtime, true, 2)
	if fixture.client.count() != 3 || !fixture.client.requests[2].ReduceOnly || !sameDecimal(t, fixture.client.requests[2].Quantity, "0.6") {
		t.Fatalf("rest of the lot not offered for profit: %d requests", fixture.client.count())
	}
	fixture.evaluate(ctx, t, runtime, true, 1)
	if fixture.client.count() != 4 || fixture.client.requests[3].ReduceOnly || fixture.client.requests[3].Side != domain.SideBuy {
		t.Fatal("final sale did not start a new round")
	}
}

// Cursors emptied by a sale under the earlier rule kept started=true and the
// sold lot's entry as the next buy price; they open a new round at once too.
func TestLongGridEmptyCursorLeftWaitingForTheBuybackOpensAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t)
	runtime := fixture.runtime()
	fixture.evaluate(ctx, t, runtime, false, 1)
	if err := fixture.setup.db.WithContext(ctx).Model(&execution.LongGridRuntime{}).Where("instance_id = ?", fixture.row.Id).Updates(map[string]any{"started": true, "next_buy_price": "99"}).Error; err != nil {
		t.Fatal(err)
	}
	if state := fixture.cursor(ctx, t); !state.Started || len(state.GetLots().GetItems()) != 0 || fixture.client.count() != 0 {
		t.Fatalf("waiting cursor not set up: %v", state)
	}
	fixture.evaluate(ctx, t, runtime, true, 1)
	if fixture.client.count() != 1 || fixture.client.requests[0].ReduceOnly || !sameDecimal(t, fixture.client.requests[0].Price, "100") {
		t.Fatalf("empty waiting grid did not open at the ask: %d requests", fixture.client.count())
	}
	state := fixture.cursor(ctx, t)
	if state.PendingActionId == nil || fixture.action(ctx, t, *state.PendingActionId).Kind != longgrid.InitialBuy {
		t.Fatalf("empty waiting grid opened with the wrong action: %v", state)
	}
	fixture.evaluate(ctx, t, runtime, true, 1)
	state = fixture.cursor(ctx, t)
	if lots := state.GetLots().GetItems(); !state.Started || len(lots) != 1 || !samePrice(t, lots[0].EntryPrice, "100") || !samePrice(t, state.NextBuyPrice, "99") || fixture.client.count() != 1 {
		t.Fatalf("cursor after new round = %v", state)
	}
}
