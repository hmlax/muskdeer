package himalaya

import (
	"context"
	"errors"
	"strings"
	"testing"

	pb "gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

type batchCancelPeer struct {
	*sdkPeer
	batches int
	request *pb.BatchCancelRequest
	failure error
	edit    func(*pb.BatchCancelResponse)
}

func (p *batchCancelPeer) BatchCancel(_ context.Context, request *pb.BatchCancelRequest) (*pb.BatchCancelResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.batches++
	p.request = proto.CloneOf(request)
	if p.failure != nil {
		return nil, p.failure
	}
	reply := &pb.BatchCancelResponse{}
	for i, id := range request.OrderIds {
		reply.Results = append(reply.Results, &pb.BatchCancelResult{
			Index:   uint32(i),
			OrderId: id,
			Result:  &pb.BatchCancelResult_Response{Response: &pb.CancelOrderResponse{Success: true}},
		})
	}
	if p.edit != nil {
		p.edit(reply)
	}
	return reply, nil
}

func batchCancelRequests(count int) []gateway.CancelRequest {
	requests := make([]gateway.CancelRequest, count)
	for i := range requests {
		requests[i] = gateway.CancelRequest{
			Scope:   directOrder().Scope,
			OrderID: uint64(100 + i),
		}
	}
	return requests
}

func cancelBatchClient(t *testing.T, peer *batchCancelPeer) gateway.QuoteCancelBatchClient {
	t.Helper()
	client, ok := any(sdkClient(t, peer, nil)).(gateway.QuoteCancelBatchClient)
	if !ok {
		t.Fatal("maker SDK adapter does not support explicit batch cancellations")
	}
	return client
}

func TestMakerBatchCancelSendsOneExplicitSameFundRPC(t *testing.T) {
	peer := &batchCancelPeer{sdkPeer: &sdkPeer{}}
	client := cancelBatchClient(t, peer)
	requests := batchCancelRequests(64)
	ctx, observation := gateway.WithWashObservation(t.Context())
	got := client.CancelQuoteBatch(ctx, requests)
	if len(got) != 64 || peer.batches != 1 || peer.cancelCalls != 0 || peer.request.UserId != requests[0].Scope.UserID || peer.request.FundId != requests[0].Scope.FundID || peer.request.Symbol != requests[0].Scope.Symbol {
		t.Fatal("explicit batch was split, replayed, or changed scope")
	}
	for i, err := range got {
		if err != nil || peer.request.OrderIds[i] != requests[i].OrderID {
			t.Fatalf("cancellation identity/result changed at %d: %v", i, err)
		}
	}
	if _, ok := observation.Load(); !ok {
		t.Fatal("batch cancellation lost existing SDK phase observation")
	}
}

func TestMakerBatchCancelKeepsConfirmedItemsAndRejectsUnsafeReceipts(t *testing.T) {
	for _, kind := range []string{"reversed", "missing", "duplicate", "wrong-id", "unknown", "no-response", "not-success", "response-error", "item-error", "foreign-index", "nil-row"} {
		t.Run(kind, func(t *testing.T) {
			peer := &batchCancelPeer{
				sdkPeer: &sdkPeer{},
				edit: func(r *pb.BatchCancelResponse) {
					switch kind {
					case "reversed":
						r.Results[0], r.Results[2] = r.Results[2], r.Results[0]
					case "missing":
						r.Results = append(r.Results[:1], r.Results[2])
					case "duplicate":
						r.Results = append(r.Results, proto.CloneOf(r.Results[1]))
					case "wrong-id":
						r.Results[1].OrderId++
					case "unknown":
						r.Results[1].OutcomeUnknown = true
					case "no-response":
						r.Results[1].Result = nil
					case "not-success":
						r.Results[1].GetResponse().Success = false
					case "response-error":
						r.Results[1].GetResponse().Error = "secret response"
					case "item-error":
						r.Results[1].Result = &pb.BatchCancelResult_Error{Error: &pb.BatchCancelError{
							GrpcCode:  int32(codes.Internal),
							ErrorCode: 1008,
							Message:   "secret upstream text",
						}}
					case "foreign-index":
						r.Results[1].Index = 99
					case "nil-row":
						r.Results[1] = nil
					}
				},
			}
			got := cancelBatchClient(t, peer).CancelQuoteBatch(t.Context(), batchCancelRequests(3))
			if len(got) != 3 {
				t.Fatalf("lost per-item results: %d", len(got))
			}
			for i, err := range got {
				unknown := kind != "reversed" && (i == 1 || kind == "foreign-index" || kind == "nil-row" && i == 0)
				if unknown != errors.Is(err, domain.ErrOutcomeUnknown) || !unknown && err != nil || err != nil && strings.Contains(err.Error(), "secret") {
					t.Fatalf("%s item %d lost finality/identity or exposed text: %v", kind, i, err)
				}
			}
			if kind == "item-error" && status.Code(got[1]) != codes.Internal {
				t.Fatal("typed SDK failure code lost")
			}
			if peer.batches != 1 || peer.cancelCalls != 0 {
				t.Fatal("bad receipt was replayed or fell back to CancelOrder")
			}
		})
	}
}

func TestMakerBatchCancelNeverReplaysTransportFailures(t *testing.T) {
	for _, code := range []codes.Code{codes.DeadlineExceeded, codes.Canceled, codes.Unavailable, codes.Unimplemented} {
		t.Run(code.String(), func(t *testing.T) {
			peer := &batchCancelPeer{
				sdkPeer: &sdkPeer{},
				failure: status.Error(code, "secret upstream text"),
			}
			got := cancelBatchClient(t, peer).CancelQuoteBatch(t.Context(), batchCancelRequests(3))
			if len(got) != 3 {
				t.Fatalf("lost per-item results: %d", len(got))
			}
			for _, err := range got {
				if !errors.Is(err, domain.ErrOutcomeUnknown) {
					t.Fatalf("transport error treated as final: %v", err)
				}
			}
			if peer.batches != 1 || peer.cancelCalls != 0 {
				t.Fatal("batch cancellation repeated")
			}
		})
	}
}

func TestMakerBatchCancelInvalidInputsNeverDispatch(t *testing.T) {
	for _, kind := range []string{"empty", "oversize", "zero", "duplicate", "user", "fund", "symbol", "canceled"} {
		t.Run(kind, func(t *testing.T) {
			peer := &batchCancelPeer{sdkPeer: &sdkPeer{}}
			client := cancelBatchClient(t, peer)
			requests := batchCancelRequests(3)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch kind {
			case "empty":
				requests = nil
			case "oversize":
				requests = batchCancelRequests(65)
			case "zero":
				requests[1].OrderID = 0
			case "duplicate":
				requests[1].OrderID = requests[0].OrderID
			case "user":
				requests[1].Scope.UserID++
			case "fund":
				requests[1].Scope.FundID++
			case "symbol":
				requests[1].Scope.Symbol = "ETHUSDT"
			case "canceled":
				cancel()
			}
			for _, err := range client.CancelQuoteBatch(ctx, requests) {
				if !errors.Is(err, gateway.ErrNotDispatched) || errors.Is(err, domain.ErrOutcomeUnknown) {
					t.Fatalf("invalid batch became an ambiguous attempt: %v", err)
				}
			}
			if peer.batches != 0 || peer.cancelCalls != 0 {
				t.Fatal("invalid batch reached SDK")
			}
		})
	}
}
