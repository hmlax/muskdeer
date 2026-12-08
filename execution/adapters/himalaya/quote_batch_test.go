package himalaya

import (
	"context"
	"errors"
	"testing"

	pb "gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

type batchQuotePeer struct {
	*sdkPeer
	batches int
	batch   *pb.BatchPlaceRequest
	failure error
	edit    func(*pb.BatchPlaceResponse)
}

func (p *batchQuotePeer) BatchPlace(_ context.Context, request *pb.BatchPlaceRequest) (*pb.BatchPlaceResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.batches++
	p.batch = proto.CloneOf(request)
	if p.failure != nil {
		return nil, p.failure
	}
	reply := &pb.BatchPlaceResponse{}
	for i, order := range request.Orders {
		reply.Results = append(reply.Results, &pb.BatchPlaceResult{
			Index:    uint32(i),
			ClientId: order.ClientId,
			Result: &pb.BatchPlaceResult_Response{Response: &pb.PlaceOrderResponse{
				OrderId:  uint64(100 + i),
				ClientId: order.ClientId,
				Status:   "OPEN",
			}},
		})
	}
	if p.edit != nil {
		p.edit(reply)
	}
	return reply, nil
}

func batchQuoteRequests() []gateway.QuoteRequest {
	requests := make([]gateway.QuoteRequest, 3)
	for i, id := range []string{"batch-near", "batch-middle", "batch-far"} {
		requests[i] = directOrder()
		requests[i].ClientID = id
	}
	return requests
}

func TestMakerBatchUsesOneRPCExactLimitGTCAndPartialReceipts(t *testing.T) {
	peer := &batchQuotePeer{
		sdkPeer: &sdkPeer{},
		edit: func(reply *pb.BatchPlaceResponse) {
			reply.Results[1].Result = &pb.BatchPlaceResult_Error{Error: &pb.BatchPlaceError{
				GrpcCode:  int32(codes.Internal),
				ErrorCode: 1008,
				Message:   "secret-upstream-message",
			}}
		},
	}
	client := sdkClient(t, peer, nil)
	requests := batchQuoteRequests()
	got := client.SubmitQuoteBatch(t.Context(), requests)
	if len(got) != 3 || got[0].Err != nil || got[2].Err != nil || !errors.Is(got[1].Err, domain.ErrOutcomeUnknown) {
		t.Fatalf("partial batch result lost: %+v", got)
	}
	if peer.batches != 1 || peer.calls != 0 || peer.batch.MarginRate != nil || peer.batch.ReduceOnly || peer.batch.PositionType != pb.PositionType_POSITION_TYPE_CROSS {
		t.Fatal("batch replayed, fell back to Place or changed common settings")
	}
	for i, order := range peer.batch.Orders {
		if order.ClientId != requests[i].ClientID || order.Price != requests[i].Price.String() || order.Quantity != requests[i].Quantity.String() || order.OrderKind != pb.OrderKind_ORDER_KIND_LIMIT || order.TimeInForce != pb.TimeInForce_TIME_IN_FORCE_GTC || order.RequestId != "" {
			t.Fatal("batch changed exact amounts, type or identities")
		}
	}
}

func TestMakerBatchTransportFailureNeverReplaysOrFallsBack(t *testing.T) {
	for _, code := range []codes.Code{codes.DeadlineExceeded, codes.Unavailable, codes.Unimplemented} {
		t.Run(code.String(), func(t *testing.T) {
			peer := &batchQuotePeer{
				sdkPeer: &sdkPeer{},
				failure: status.Error(code, "test failure"),
			}
			got := sdkClient(t, peer, nil).SubmitQuoteBatch(t.Context(), batchQuoteRequests())
			for _, item := range got {
				if !errors.Is(item.Err, domain.ErrOutcomeUnknown) {
					t.Fatalf("ambiguous batch was treated as final: %+v", item)
				}
			}
			if peer.batches != 1 || peer.calls != 0 {
				t.Fatal("batch retried or fell back to single Place")
			}
		})
	}
}

func TestMakerBatchValidatesReceiptMappingWithoutLosingConfirmedItems(t *testing.T) {
	for _, kind := range []string{"reversed", "missing", "duplicate", "wrong-client", "empty-response", "rejected"} {
		t.Run(kind, func(t *testing.T) {
			peer := &batchQuotePeer{
				sdkPeer: &sdkPeer{},
				edit: func(r *pb.BatchPlaceResponse) {
					switch kind {
					case "reversed":
						r.Results[0], r.Results[2] = r.Results[2], r.Results[0]
					case "missing":
						r.Results = append(r.Results[:1], r.Results[2])
					case "duplicate":
						r.Results = append(r.Results, r.Results[1])
					case "wrong-client":
						r.Results[1].ClientId = "foreign"
					case "empty-response":
						r.Results[1].Result = nil
					case "rejected":
						r.Results[1].GetResponse().Status = "REJECTED"
					}
				},
			}
			got := sdkClient(t, peer, nil).SubmitQuoteBatch(t.Context(), batchQuoteRequests())
			if len(got) != 3 || got[0].Err != nil || got[2].Err != nil || got[0].Result.GetOrderID() != 100 || got[2].Result.GetOrderID() != 102 {
				t.Fatalf("confirmed identities lost: %+v", got)
			}
			switch kind {
			case "reversed":
				if got[1].Err != nil {
					t.Fatal(got[1].Err)
				}
			case "rejected":
				if !errors.Is(got[1].Err, gateway.ErrQuoteRejected) || errors.Is(got[1].Err, domain.ErrOutcomeUnknown) {
					t.Fatal("explicit rejection not distinguished")
				}
			default:
				if !errors.Is(got[1].Err, domain.ErrOutcomeUnknown) {
					t.Fatal("bad receipt was accepted")
				}
			}
		})
	}
}

func TestMakerBatchInvalidScopeOrCanceledContextHasNoSDKCall(t *testing.T) {
	for _, kind := range []string{"side", "fund", "leverage", "identity", "canceled"} {
		t.Run(kind, func(t *testing.T) {
			peer := &batchQuotePeer{sdkPeer: &sdkPeer{}}
			client := sdkClient(t, peer, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			requests := batchQuoteRequests()
			switch kind {
			case "side":
				requests[1].Side = domain.SideSell
			case "fund":
				requests[1].Scope.FundID++
			case "leverage":
				requests[1].Leverage++
			case "identity":
				requests[1].ClientID = requests[0].ClientID
			case "canceled":
				cancel()
			}
			got := client.SubmitQuoteBatch(ctx, requests)
			for _, item := range got {
				if !errors.Is(item.Err, gateway.ErrNotDispatched) || errors.Is(item.Err, domain.ErrOutcomeUnknown) {
					t.Fatal("local refusal became an ambiguous dispatch")
				}
			}
			if peer.batches != 0 || peer.calls != 0 {
				t.Fatal("local refusal sent an SDK request")
			}
		})
	}
}

// Retirement may count a placement from its receipt only when the receipt
// shows it resting unchanged, so the receipt keeps the venue status and
// whether anything executed.
func TestMakerBatchReceiptsKeepStatusAndExecution(t *testing.T) {
	peer := &batchQuotePeer{
		sdkPeer: &sdkPeer{},
		edit: func(reply *pb.BatchPlaceResponse) {
			partial := reply.Results[1].GetResponse()
			partial.Status, partial.ExecutedQuantity, partial.RemainingQuantity = "PARTIALLY_FILLED", 3, 7
			filled := reply.Results[2].GetResponse()
			filled.Status, filled.ExecutedQuantity, filled.IsComplete = "FILLED", 10, true
		},
	}
	client := sdkClient(t, peer, nil)
	got := client.SubmitQuoteBatch(t.Context(), batchQuoteRequests())
	want := []gateway.SubmitResult{
		{OrderID: 100, ClientID: "batch-near", Status: native.StatusOpen},
		{OrderID: 101, ClientID: "batch-middle", Status: native.StatusPartial, Executed: true},
		{OrderID: 102, ClientID: "batch-far", Status: native.StatusFilled, Executed: true},
	}
	for i, outcome := range got {
		if outcome.Err != nil || outcome.Result == nil || *outcome.Result != want[i] {
			t.Fatalf("receipt %d = %+v (%v), want %+v", i, outcome.Result, outcome.Err, want[i])
		}
	}
}
