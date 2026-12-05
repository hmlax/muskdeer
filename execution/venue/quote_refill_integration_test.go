//go:build integration

package venue

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

func staleQuoteOrder(cycle *quoteCycle, id string, side domain.Side, price string) *common.VenueOrder {
	order := &common.VenueOrder{
		OrderId:          id,
		ClientId:         native.InstanceClientPrefix(cycle.profile) + id,
		Side:             string(side),
		Price:            price,
		Quantity:         "0.1",
		ExecutedQuantity: "0",
		Status:           native.StatusOpen,
	}
	cycle.snapshot.Orders = append(cycle.snapshot.Orders, order)
	return order
}

// Once this round's acknowledged cancellations remove the own ask that
// crossed the new best bid, the same round places that bid instead of
// leaving the side behind for another round.
func TestRetiredCrossingOrderUnblocksSameRoundRefill(t *testing.T) {
	for _, kind := range []string{"unblocked", "not_crossing", "not_pending", "still_blocked", "unacknowledged"} {
		t.Run(kind, func(t *testing.T) {
			runtime, cycle, client, _ := batchQuoteSetup(t.Context(), t, 2)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			close(client.release)
			cycle.fullReplacement = true
			cycle.retained.pending = true
			// The ask side is already placed; only the bid at 99 is missing.
			cycle.retained.targets["SELL/101.1"] = true
			stale := staleQuoteOrder(cycle, "40", domain.SideSell, "98.5")
			cycle.retired = []*common.VenueOrder{stale}
			want := map[string]bool{"BUY/99": true}
			switch kind {
			case "not_crossing":
				cycle.snapshot.Orders = nil
				cycle.retired = []*common.VenueOrder{staleQuoteOrder(cycle, "42", domain.SideSell, "105")}
				want = nil
			case "not_pending":
				cycle.retained.pending = false
				want = nil
			case "still_blocked":
				// Another crossing ask was not cancelled: its self-cross check
				// still applies, so only a clamp inside it may be placed.
				staleQuoteOrder(cycle, "43", domain.SideSell, "98.8")
				want = map[string]bool{"BUY/98.7": true}
			case "unacknowledged":
				cycle.retired = nil
				want = nil
			}
			if err := runtime.refillAfterRetirement(ctx, cycle); err != nil {
				t.Fatal(err)
			}
			close(client.started)
			sent := make(map[string]bool)
			for request := range client.started {
				sent[string(request.Side)+"/"+request.Price.String()] = true
			}
			if len(sent) != len(want) {
				t.Fatalf("%s: sent %v, want %v", kind, sent, want)
			}
			for key := range want {
				if !sent[key] {
					t.Fatalf("%s: sent %v, want %v", kind, sent, want)
				}
			}
			if cycle.retired != nil || !cycle.retained.pending && kind != "not_pending" {
				t.Fatalf("%s: retired=%v pending=%v after refill", kind, cycle.retired, cycle.retained.pending)
			}
		})
	}
}

type cancellingQuoteClient struct {
	*blockedQuoteClient
	fail error
}

func (c *cancellingQuoteClient) CancelQuote(context.Context, gateway.CancelRequest) error {
	return c.fail
}

// Only acknowledged cancellations are handed to the refill as gone.
func TestRetirementRecordsOnlyAcknowledgedCancellations(t *testing.T) {
	for _, acknowledged := range []bool{true, false} {
		t.Run(map[bool]string{true: "acknowledged", false: "failed"}[acknowledged], func(t *testing.T) {
			runtime, cycle, blocked, _ := batchQuoteSetup(t.Context(), t, 2)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			client := &cancellingQuoteClient{blockedQuoteClient: blocked}
			if !acknowledged {
				client.fail = errors.New("cancel rejected")
			}
			runtime.client.Store(&gatewaySession{Client: client})
			stale := staleQuoteOrder(cycle, "41", domain.SideSell, "98.5")
			err := runtime.cancelQuoteRetirements(ctx, cycle, []*common.VenueOrder{stale})
			if acknowledged != (err == nil) {
				t.Fatalf("cancel err=%v", err)
			}
			if got := len(cycle.retired); acknowledged && got != 1 || !acknowledged && got != 0 {
				t.Fatalf("retired %d orders, acknowledged=%v", got, acknowledged)
			}
			stats := runtime.sendStats.operations[quoteOperationCancel]
			if want := map[bool]string{true: "ok", false: "error"}[acknowledged]; stats == nil || stats.calls != 1 || stats.outcomes[want] != 1 || len(stats.pool.values) != 1 {
				t.Fatalf("cancel send stats = %+v", stats)
			}
		})
	}
}

// newestQuotePlan is a moved target: the price fell to bids 98.0/97.9 and
// asks 98.1/98.2.
func newestQuotePlan(asks ...string) (*pb.QuotePlan, *common.VenueBook) {
	if len(asks) == 0 {
		asks = []string{"98.1", "98.2"}
	}
	book := &common.VenueBook{
		Sequence:     11,
		ValidUntilMs: time.Now().Add(native.BookAge).UnixMilli(),
		Bids:         []*common.VenueLevel{{Price: "98"}, {Price: "97.9"}},
		Asks:         []*common.VenueLevel{{Price: "98.1"}, {Price: "98.2"}},
	}
	plan := &pb.QuotePlan{Book: book, Strategy: &common.VenueAuthority{AccountId: "newest"}}
	for _, price := range []string{"98", "97.9"} {
		plan.Targets = append(plan.Targets, &common.VenueTarget{Side: string(domain.SideBuy), Price: price, Quantity: "0.1"})
	}
	for _, price := range asks {
		plan.Targets = append(plan.Targets, &common.VenueTarget{Side: string(domain.SideSell), Price: price, Quantity: "0.1"})
	}
	return plan, book
}

// When a newer target is already waiting, the refill places only the side the
// retired orders blocked, at the newest target's prices, and the round adopts
// that target. The other side keeps what this round placed.
func TestRefillUsesNewestTargetForTheBlockedSideOnly(t *testing.T) {
	for _, kind := range []string{"newest", "unblocked", "already_resting", "still_blocked", "invalid_target"} {
		t.Run(kind, func(t *testing.T) {
			runtime, cycle, client, _ := batchQuoteSetup(t.Context(), t, 2)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			close(client.release)
			cycle.fullReplacement = true
			cycle.retained.pending = true
			cycle.snapshot.Orders = nil
			// The stale bid at 98.5 crossed every new ask; this round cancelled it.
			retired := []*common.VenueOrder{staleQuoteOrder(cycle, "50", domain.SideBuy, "98.5")}
			staleQuoteOrder(cycle, "51", domain.SideBuy, "98")
			plan, book := newestQuotePlan()
			want := map[string]bool{"SELL/98.1": true, "SELL/98.2": true}
			switch kind {
			case "unblocked":
				retired = []*common.VenueOrder{staleQuoteOrder(cycle, "52", domain.SideSell, "105")}
				cycle.snapshot.Orders = cycle.snapshot.Orders[1:] // 98.5 is not retired; drop it.
				want = nil
			case "already_resting":
				staleQuoteOrder(cycle, "53", domain.SideSell, "98.1")
				staleQuoteOrder(cycle, "54", domain.SideSell, "98.2")
				want = nil
			case "still_blocked":
				// A bid at 98.2 was not cancelled: only a clamp one tick
				// above it may be placed on the ask side.
				staleQuoteOrder(cycle, "55", domain.SideBuy, "98.2")
				want = map[string]bool{"SELL/98.3": true}
			case "invalid_target":
				plan, book = newestQuotePlan("98.1", "99")
				want = nil
			}
			view := proto.CloneOf(cycle.snapshot)
			view.Orders = nil
			for _, order := range cycle.snapshot.Orders {
				if order.OrderId != retired[0].OrderId {
					view.Orders = append(view.Orders, order)
				}
			}
			previous := cycle.plan
			outcome, err := runtime.refillAdopted(ctx, cycle, retired, view, plan, book)
			if err != nil {
				t.Fatal(err)
			}
			if wantOutcome := map[string]string{"newest": refillNewestFill, "unblocked": refillNewestUnblocked, "already_resting": refillNewestUnblocked,
				"still_blocked": refillNewestClampOlder, "invalid_target": refillNewestTargets}[kind]; outcome != wantOutcome {
				t.Fatalf("%s: outcome %q, want %q", kind, outcome, wantOutcome)
			}
			close(client.started)
			sent := make(map[string]bool)
			for request := range client.started {
				sent[string(request.Side)+"/"+request.Price.String()] = true
			}
			if len(sent) != len(want) {
				t.Fatalf("%s: sent %v, want %v", kind, sent, want)
			}
			for key := range want {
				if !sent[key] {
					t.Fatalf("%s: sent %v, want %v", kind, sent, want)
				}
			}
			adopted := cycle.plan == plan && cycle.authority.Book == book
			if adopted != (want != nil) || !adopted && cycle.plan != previous {
				t.Fatalf("%s: adopted=%v", kind, adopted)
			}
			if !cycle.retained.pending {
				t.Fatalf("%s: refill round is not pending", kind)
			}
		})
	}
}

func TestBlockedSidesIgnoresRestingAndUnblockedTargets(t *testing.T) {
	t.Parallel()
	plan, _ := newestQuotePlan()
	bid := &common.VenueOrder{Side: string(domain.SideBuy), Price: "98.15"}
	if got := blockedSides(plan.Targets, nil, []*common.VenueOrder{bid}); !got[domain.SideSell] || got[domain.SideBuy] || len(got) != 1 {
		t.Fatalf("blocked sides = %v, want SELL", got)
	}
	// 98.2 does not cross 98.15; 98.1 does but already rests.
	if got := blockedSides(plan.Targets, map[string]bool{"SELL/98.1": true}, []*common.VenueOrder{bid}); len(got) != 0 {
		t.Fatalf("blocked sides = %v, want none", got)
	}
}
