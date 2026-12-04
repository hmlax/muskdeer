//go:build integration

package venue

import (
	"context"
	"errors"
	"testing"
	"time"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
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
		})
	}
}
