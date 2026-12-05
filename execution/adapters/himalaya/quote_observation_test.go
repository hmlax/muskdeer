package himalaya

import (
	"context"
	"errors"
	"testing"
	"time"

	pb "gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

type blockingCancelPeer struct {
	*sdkPeer
}

func (p *blockingCancelPeer) CancelOrder(ctx context.Context, _ *pb.CancelOrderRequest) (*pb.CancelOrderResponse, error) {
	p.mu.Lock()
	p.cancelCalls++
	p.mu.Unlock()
	<-ctx.Done()
	return nil, status.FromContextError(ctx.Err()).Err()
}

// A maker cancel owning an observation records where its time went; the
// outcome and single send are unchanged.
func TestDirectCancellationObservationKeepsOutcome(t *testing.T) {
	t.Parallel()
	for _, blocked := range []bool{false, true} {
		t.Run(map[bool]string{false: "acknowledged", true: "server_deadline"}[blocked], func(t *testing.T) {
			t.Parallel()
			base := &sdkPeer{}
			var peer pb.OrderServer = base
			if blocked {
				peer = &blockingCancelPeer{sdkPeer: base}
			}
			client := sdkClient(t, peer, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			ctx, recorder := gateway.WithWashObservation(ctx)
			err := client.CancelQuote(ctx, gateway.CancelRequest{Scope: directOrder().Scope, OrderID: 42})
			call, ok := recorder.Load()
			if !ok || !call.TransportEntered || !call.BodyAttempted || call.BodyStartedAtUnixNano == 0 || !call.BodyDeadlineSet {
				t.Fatalf("cancel was not observed: %+v", call)
			}
			if blocked {
				if !errors.Is(err, domain.ErrOutcomeUnknown) || call.Phase != "receive_response" || call.GRPCCode != codes.DeadlineExceeded.String() {
					t.Fatalf("err=%v call=%+v", err, call)
				}
			} else if err != nil || call.Phase != "complete" {
				t.Fatalf("err=%v call=%+v", err, call)
			}
			base.mu.Lock()
			defer base.mu.Unlock()
			if base.cancelCalls != 1 {
				t.Fatalf("cancel sent %d times", base.cancelCalls)
			}
		})
	}
}

func TestMakerBatchObservationKeepsReceipts(t *testing.T) {
	t.Parallel()
	peer := &batchQuotePeer{sdkPeer: &sdkPeer{}}
	client := sdkClient(t, peer, nil)
	ctx, recorder := gateway.WithWashObservation(t.Context())
	got := client.SubmitQuoteBatch(ctx, batchQuoteRequests())
	call, ok := recorder.Load()
	if !ok || call.Phase != "complete" || call.BodyStartedAtUnixNano == 0 || call.CompletedAt.Before(time.Unix(0, call.BodyStartedAtUnixNano)) {
		t.Fatalf("batch was not observed: %+v", call)
	}
	for i, outcome := range got {
		if outcome.Err != nil || outcome.Result == nil || outcome.Result.OrderID != uint64(100+i) {
			t.Fatalf("observation changed receipt %d: %+v", i, outcome)
		}
	}
	if peer.batches != 1 {
		t.Fatalf("batch sent %d times", peer.batches)
	}
}
