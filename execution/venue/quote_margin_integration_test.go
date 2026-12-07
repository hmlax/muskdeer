//go:build integration

package venue

import (
	"context"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/hmlax/muskdeer/deer/logging"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// A margin refusal, inside or beyond base capacity, ends the fill pending so
// the round still retires stale quotes; what fitted before it is still sent.
func TestMakerMarginRefusalEndsFillPendingInsteadOfFailingTheRound(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available string
		sent      int64
	}{
		{name: "nothing fits", available: "0", sent: 0},
		// One order costs about 1.01 at 10x with the 0.001 worst fee; two cost 2.02.
		{name: "one fits", available: "1.5", sent: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, cycle, client, setup := batchQuoteSetup(t.Context(), t, 2)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			close(client.release)
			cycle.fullReplacement = true
			cycle.snapshot.Available = tc.available
			budget, err := runtime.store.Budget(ctx, setup.budget.AccountId)
			if err != nil {
				t.Fatal(err)
			}
			cycle.budget = budget
			if cycle.extraPlacement(cycle.targets[0]) {
				t.Fatal("fixture target is beyond base capacity; this case covers the base refusal")
			}
			err = runtime.fillQuoteDepth(ctx, cycle)
			if err != nil || client.calls.Load() != tc.sent || !cycle.retained.pending || !cycle.marginShort {
				t.Fatalf("margin refusal err=%v dispatched=%d pending=%v marginShort=%v, want nil/%d/true/true",
					err, client.calls.Load(), cycle.retained.pending, cycle.marginShort, tc.sent)
			}
		})
	}
}

// marginQuoteClient reports the available balance a venue would: a fixed
// capacity less the margin and worst-case fee its own resting orders hold.
type marginQuoteClient struct {
	*directQuoteClient
	capacity decimal.Decimal
}

func (c *marginQuoteClient) Read(ctx context.Context, scope gateway.Scope) (*gateway.Observation, error) {
	observation, err := c.directQuoteClient.Read(ctx, scope)
	if err != nil {
		return nil, err
	}
	observation.Snapshot.Available = decimal.Max(decimal.Zero, c.capacity.Sub(restingMargin(observation.Snapshot.Orders))).String()
	return observation, nil
}

func restingMargin(orders []*common.VenueOrder) decimal.Decimal {
	notional := decimal.Zero
	for _, order := range orders {
		if native.Active(order.Status) {
			notional = notional.Add(decimal.RequireFromString(order.Price).Mul(decimal.RequireFromString(order.Quantity)))
		}
	}
	cost, _ := domain.QuoteMarginCost(notional, 10, decimal.RequireFromString("0.001"))
	return cost
}

// On dw a maker whose fund margin held one ladder but not two neither placed
// nor cancelled after the price moved: the replacement was refused and the old
// ladder counted as the depth floor. Rounds now retire the farthest stale
// orders when nothing fits, place the freed margin's worth of near-touch
// levels, and converge to the new ladder with half the depth always visible.
func TestMakerMarginStarvedLadderRotatesToTheNewTargets(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	setup := newCurrentStateTest(ctx, t)
	runtime, profile := setup.runtime, setup.profile
	runtime.cfg.Template = domain.StrategyTemplateMarketMaker
	runtime.store.matching = true
	profile.StrategyInstanceId = setup.instance.Id
	profile.MaximumOrderNotional = "100"
	logger, err := logging.New(ctx, nil, logging.Identity{Service: "execution", Instance: "margin-test"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	runtime.logger = logger
	t.Cleanup(func() {
		if err := logger.Close(); err != nil {
			t.Error(err)
		}
	})
	client := &marginQuoteClient{directQuoteClient: &directQuoteClient{currentStateClient: setup.client}}
	client.snapshot.Orders = nil
	old := make(map[string]bool)
	for level := range 20 {
		for _, side := range []domain.Side{domain.SideBuy, domain.SideSell} {
			price := decimal.NewFromInt(95).Sub(decimal.NewFromInt(int64(level)).Shift(-1))
			if side == domain.SideSell {
				price = decimal.NewFromInt(105).Add(decimal.NewFromInt(int64(level)).Shift(-1))
			}
			id := strconv.Itoa(len(client.snapshot.Orders) + 1)
			old[id] = true
			client.snapshot.Orders = append(client.snapshot.Orders, &common.VenueOrder{
				OrderId:          id,
				ClientId:         native.InstanceClientPrefix(profile) + id,
				Side:             string(side),
				Price:            price.String(),
				Quantity:         "0.1",
				ExecutedQuantity: "0",
				Status:           native.StatusOpen,
			})
		}
	}
	// Room for the old ladder plus less than one more order.
	client.capacity = restingMargin(client.snapshot.Orders).Add(decimal.RequireFromString("0.5"))
	runtime.client.Store(&gatewaySession{Client: client})
	book, plan := retentionAdmissionPlan(setup)
	book.Bids = []*common.VenueLevel{{Price: "99"}, {Price: "97.1"}}
	book.Asks = []*common.VenueLevel{{Price: "100"}, {Price: "101.9"}}
	plan.Targets = nil
	for level := range 20 {
		for _, side := range []domain.Side{domain.SideBuy, domain.SideSell} {
			price := decimal.NewFromInt(99).Sub(decimal.NewFromInt(int64(level)).Shift(-1))
			if side == domain.SideSell {
				price = decimal.NewFromInt(100).Add(decimal.NewFromInt(int64(level)).Shift(-1))
			}
			plan.Targets = append(plan.Targets, &common.VenueTarget{Side: string(side), Price: price.String(), Quantity: "0.1"})
		}
	}
	wanted, err := runtime.targets(profile, plan)
	if err != nil {
		t.Fatal(err)
	}
	visible := func() (map[domain.Side]int, int, int) {
		client.mu.Lock()
		defer client.mu.Unlock()
		depth := make(map[domain.Side]int)
		stale, current := 0, 0
		for _, order := range client.snapshot.Orders {
			if !native.Active(order.Status) {
				continue
			}
			depth[domain.Side(order.Side)]++
			if old[order.OrderId] {
				stale++
			} else if wanted[order.Side+"/"+order.Price] != nil {
				current++
			}
		}
		return depth, stale, current
	}
	var first *pb.QuoteResult
	for round := 1; ; round++ {
		if round > 6 {
			depth, stale, current := visible()
			t.Fatalf("ladder did not converge in 6 rounds: depth=%v stale=%d current=%d", depth, stale, current)
		}
		book.ValidUntilMs = time.Now().Add(native.BookAge).UnixMilli()
		snapshot, err := runtime.refresh(ctx, profile, setup.lease, book)
		if err != nil {
			t.Fatal(err)
		}
		retained, err := retainQuoteOrders(profile, snapshot, wanted, true, fullReplacementFraction)
		if err != nil {
			t.Fatal(err)
		}
		result, err := runtime.maintainCurrentDepth(ctx, &quoteCycle{
			profile:         profile,
			lease:           setup.lease,
			bridgeSlots:     1,
			fullReplacement: true,
			snapshot:        snapshot,
			retained:        retained,
			targets:         plan.Targets,
			authority: LiveAuthority{
				InstanceID: setup.instance.Id,
				Revision:   setup.instance.Revision,
				Book:       book,
			},
			result: &pb.QuoteResult{},
		}, wanted, true)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if first == nil {
			first = result
		}
		depth, stale, current := visible()
		if depth[domain.SideBuy] < 10 || depth[domain.SideSell] < 10 {
			t.Fatalf("round %d thinned the book below half depth: %v", round, depth)
		}
		if stale == 0 && current == 40 {
			break
		}
	}
	if first.GetPlaced() != 0 || first.GetCancelled() != 20 {
		t.Fatalf("first starved round placed=%d cancelled=%d, want 0 placed and the 10 farthest stale orders per side cancelled", first.GetPlaced(), first.GetCancelled())
	}
	if client.submissions.Load() != 40 || client.cancellations.Load() != 40 {
		t.Fatalf("submissions=%d cancellations=%d, want each target placed once and each stale order cancelled once", client.submissions.Load(), client.cancellations.Load())
	}
}
