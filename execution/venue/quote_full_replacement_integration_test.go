//go:build integration

package venue

import (
	"context"
	"errors"
	"testing"
	"time"

	model "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// Capacity beyond the configured levels plus bridge slots is opportunistic:
// a budget refusal there leaves the round pending instead of failing it into
// protection. Within base capacity the refusal still fails the round.
func TestMakerExtraReplacementStopsAtBudgetWithoutFailingTheRound(t *testing.T) {
	for _, extra := range []bool{true, false} {
		t.Run(map[bool]string{true: "extra", false: "base"}[extra], func(t *testing.T) {
			runtime, cycle, client, setup := batchQuoteSetup(t.Context(), t, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			close(client.release)
			cycle.fullReplacement = true
			if extra {
				cycle.snapshot.Orders = append(cycle.snapshot.Orders, &common.VenueOrder{
					OrderId:          "stale",
					ClientId:         native.InstanceClientPrefix(cycle.profile) + "stale",
					Side:             string(domain.SideBuy),
					Price:            "90",
					Quantity:         "0.1",
					ExecutedQuantity: "0",
					Status:           native.StatusOpen,
				})
				if !cycle.extraPlacement(cycle.targets[0]) {
					t.Fatal("fixture target is not beyond base capacity")
				}
			}
			if err := setup.db.WithContext(ctx).Model(&model.TradingAccountPolicy{}).Where("id = ?", setup.budget.Id).Update("maximum_notional", "1").Error; err != nil {
				t.Fatal(err)
			}
			budget, err := runtime.store.Budget(ctx, setup.budget.AccountId)
			if err != nil {
				t.Fatal(err)
			}
			cycle.budget = budget
			err = runtime.fillQuoteDepth(ctx, cycle)
			if extra {
				if err != nil || client.calls.Load() != 0 || !cycle.retained.pending {
					t.Fatalf("extra refusal err=%v dispatched=%d pending=%v, want quiet pending round", err, client.calls.Load(), cycle.retained.pending)
				}
				return
			}
			if !errors.Is(err, ErrRiskLimit) || client.calls.Load() != 0 {
				t.Fatalf("base refusal err=%v dispatched=%d, want risk refusal", err, client.calls.Load())
			}
		})
	}
}

// A stale own ask that crosses the new best bid must not leave the bid side
// far from the venue touch: the round places the bid one tick inside it.
func TestMakerBlockedBestBidQuotesOneTickInsideStaleAsk(t *testing.T) {
	runtime, cycle, client, _ := batchQuoteSetup(t.Context(), t, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	close(client.release)
	cycle.fullReplacement = true
	cycle.snapshot.Orders = append(cycle.snapshot.Orders, &common.VenueOrder{
		OrderId:          "stale_ask",
		ClientId:         native.InstanceClientPrefix(cycle.profile) + "stale_ask",
		Side:             string(domain.SideSell),
		Price:            "98.5",
		Quantity:         "0.1",
		ExecutedQuantity: "0",
		Status:           native.StatusOpen,
	})
	// Give the bid side a deeper level so the clamp stays inside its ladder.
	cycle.targets = append(cycle.targets, &common.VenueTarget{Side: string(domain.SideBuy), Price: "98", Quantity: "0.1"})
	if err := runtime.fillQuoteDepth(ctx, cycle); err != nil {
		t.Fatal(err)
	}
	close(client.started)
	sent := make(map[string]bool)
	for request := range client.started {
		sent[string(request.Side)+"/"+request.Price.String()] = true
	}
	if !sent["BUY/98.4"] || sent["BUY/99"] || !sent["SELL/101.1"] || !cycle.retained.pending {
		t.Fatalf("sent %v pending=%v, want clamped bid 98.4 and ask 101.1 with the touch still pending", sent, cycle.retained.pending)
	}
}
