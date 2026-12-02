package himalaya

import (
	"context"
	"errors"
	"testing"
	"time"

	pb "gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

type observedWashPeer struct {
	*sdkPeer
	failure error
	block   bool
}

func (p *observedWashPeer) WashTrade(ctx context.Context, request *pb.WashTradeRequest) (*pb.WashTradeResponse, error) {
	if p.failure != nil || p.block {
		p.mu.Lock()
		p.syntheticRequests = append(p.syntheticRequests, request)
		p.mu.Unlock()
		if p.block {
			<-ctx.Done()
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, p.failure
	}
	return p.sdkPeer.WashTrade(ctx, request)
}

func TestWashObservationPreservesSDKCodeDeadlineAndSingleSend(t *testing.T) {
	for _, code := range []codes.Code{codes.OK, codes.DeadlineExceeded, codes.Unavailable, codes.InvalidArgument} {
		t.Run(code.String(), func(t *testing.T) {
			peer := &observedWashPeer{
				sdkPeer: &sdkPeer{washMarket: pepeWashMarket()},
			}
			if code != codes.OK {
				peer.failure = status.Error(code, "[E1008] secret-sdk-test-token must not reach diagnostics")
			}
			client := sdkClient(t, peer, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			ctx, recorder := gateway.WithWashObservation(ctx)
			_, err := client.WashTrade(ctx, &gateway.SyntheticRequest{
				Symbol:   "1000PEPEUSDT",
				Side:     domain.SideBuy,
				Price:    "0.5",
				Quantity: "1",
			})
			call, ok := recorder.Load()
			if !ok || call.GRPCCode != code.String() || !call.TransportEntered || !call.BodyAttempted || !call.DeadlineSet || !call.BodyDeadlineSet {
				t.Fatalf("missing SDK diagnostic: %+v", call)
			}
			if call.DeadlineRemaining <= 0 || call.DeadlineRemaining > 500*time.Millisecond || call.BodyDeadlineRemaining > call.DeadlineRemaining || call.CompletedAt.Before(call.StartedAt) {
				t.Fatalf("deadline or timing changed: %+v", call)
			}
			if code != codes.OK && call.BusinessCode != 1008 {
				t.Fatalf("wrapped business error was lost: %+v", call)
			}
			if call.ContextCode != codes.OK.String() {
				t.Fatalf("peer status was confused with local deadline: %+v", call)
			}
			if status.Code(err) != code || errors.Is(err, gateway.ErrNotDispatched) != (code == codes.InvalidArgument) {
				t.Fatalf("diagnostics changed SDK error semantics: %v", err)
			}
			peer.mu.Lock()
			defer peer.mu.Unlock()
			if len(peer.syntheticRequests) != 1 {
				t.Fatalf("diagnostics repeated SDK request: %d", len(peer.syntheticRequests))
			}
		})
	}
}

func TestWashObservationDistinguishesLocalDeadline(t *testing.T) {
	peer := &observedWashPeer{
		sdkPeer: &sdkPeer{washMarket: pepeWashMarket()},
		block:   true,
	}
	client := sdkClient(t, peer, nil)
	if _, err := client.WashMarket(t.Context(), "1000PEPEUSDT"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	ctx, recorder := gateway.WithWashObservation(ctx)
	_, err := client.WashTrade(ctx, &gateway.SyntheticRequest{
		Symbol:   "1000PEPEUSDT",
		Side:     domain.SideBuy,
		Price:    "0.5",
		Quantity: "1",
	})
	call, ok := recorder.Load()
	if !ok || status.Code(err) != codes.DeadlineExceeded || call.ContextCode != codes.DeadlineExceeded.String() || !call.BodyAttempted || call.Phase != "receive_response" {
		t.Fatalf("local deadline was not identified: %+v err=%v", call, err)
	}
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if len(peer.syntheticRequests) != 1 {
		t.Fatalf("local timeout repeated SDK request: %d", len(peer.syntheticRequests))
	}
}

func TestWashObservationIdentifiesFailureBeforeBody(t *testing.T) {
	conn, err := grpc.NewClient("passthrough:///closed-observation", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ctx, recorder := gateway.WithWashObservation(ctx)
	ctx, trace, call := beginWashObservation(ctx)
	err = invokeSDKOnce(ctx, "/orderservice.Order/WashTrade", &pb.WashTradeRequest{}, &pb.WashTradeResponse{}, conn, nil)
	finishWashObservation(ctx, trace, call, err)
	call, ok := recorder.Load()
	if err == nil || !ok || !call.TransportEntered || call.BodyAttempted || call.BodyDeadlineSet || call.BodyStartedAtUnixNano != 0 || call.Phase != "stream_open" {
		t.Fatalf("pre-body failure was not identified: %+v err=%v", call, err)
	}
}
