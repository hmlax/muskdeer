package orderclient_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	orderclient "gitlab.com/himalaya/lukla-go"
	"gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

type cancelBatchCall struct {
	request       *pb.BatchCancelRequest
	authenticated bool
	deadline      time.Time
}

type cancelBatchServer struct {
	pb.UnimplementedOrderServer
	calls   chan cancelBatchCall
	reply   *pb.BatchCancelResponse
	failure error
	single  atomic.Int32
}

func (s *cancelBatchServer) BatchCancel(ctx context.Context, req *pb.BatchCancelRequest) (*pb.BatchCancelResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	deadline, _ := ctx.Deadline()
	s.calls <- cancelBatchCall{
		request: proto.Clone(req).(*pb.BatchCancelRequest),
		authenticated: len(md.Get("authorization")) == 1 && md.Get("authorization")[0] == "Bearer "+testUserToken &&
			len(md.Get("x-orderbook-protocol")) == 1 && md.Get("x-orderbook-protocol")[0] == "2",
		deadline: deadline,
	}
	return s.reply, s.failure
}

func (s *cancelBatchServer) CancelOrder(context.Context, *pb.CancelOrderRequest) (*pb.CancelOrderResponse, error) {
	s.single.Add(1)
	return nil, status.Error(codes.Internal, "unexpected single CancelOrder call")
}

func TestBatchCancelSendsOneRPCWithoutWavesOrReplay(t *testing.T) {
	t.Parallel()
	input := orderclient.BatchCancelInput{
		UserID:   7,
		FundID:   9001,
		Symbol:   "BTCUSDT",
		OrderIDs: make([]uint64, orderclient.MaxBatchCancelOrders),
	}
	want := &pb.BatchCancelResponse{}
	for index := range input.OrderIDs {
		id := uint64(1000 + index)
		input.OrderIDs[index] = id
		want.Results = append(want.Results, &pb.BatchCancelResult{
			Index:   uint32(index),
			OrderId: id,
			Result: &pb.BatchCancelResult_Response{
				Response: &pb.CancelOrderResponse{
					Success: true,
				},
			},
		})
	}
	want.Results[8].Result = &pb.BatchCancelResult_Response{
		Response: &pb.CancelOrderResponse{
			Success:   false,
			Error:     "no active orders found",
			ErrorCode: 1015,
		},
	}
	want.Results[17].Result = &pb.BatchCancelResult_Error{
		Error: &pb.BatchCancelError{
			GrpcCode:  int32(codes.Unavailable),
			Message:   "matching response lost",
			ErrorCode: 1006,
		},
	}
	want.Results[17].OutcomeUnknown = true
	for _, test := range []struct {
		name    string
		failure error
	}{
		{
			name: "ordered mixed receipts for 64 IDs",
		},
		{
			name:    "lost response is not replayed despite configured retry policy",
			failure: status.Error(codes.Unavailable, "batch response lost"),
		},
		{
			name:    "old server has no single-order fallback",
			failure: status.Error(codes.Unimplemented, "method BatchCancel not implemented"),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			backend := &cancelBatchServer{
				calls:   make(chan cancelBatchCall, 8),
				reply:   want,
				failure: test.failure,
			}
			listener := bufconn.Listen(1024 * 1024)
			server := grpc.NewServer()
			pb.RegisterOrderServer(server, backend)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = server.Serve(listener)
			}()
			t.Cleanup(func() {
				server.Stop()
				_ = listener.Close()
				<-done
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			client, err := orderclient.New(ctx, "passthrough:///batch-cancel-test",
				orderclient.WithAuthToken(testUserToken),
				orderclient.WithDialOptions(
					grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
						return listener.Dial()
					}),
					grpc.WithDefaultServiceConfig(`{"methodConfig":[{"name":[{"service":"orderservice.Order","method":"BatchCancel"}],"retryPolicy":{"MaxAttempts":4,"InitialBackoff":"0.001s","MaxBackoff":"0.001s","BackoffMultiplier":1,"RetryableStatusCodes":["UNAVAILABLE"]}}]}`),
				),
			)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			got, err := client.BatchCancelWith(ctx, input)
			if status.Code(err) != status.Code(test.failure) {
				t.Fatalf("BatchCancelWith error = %v, want %v", err, test.failure)
			}
			if test.failure == nil && !proto.Equal(got, want) {
				t.Errorf("receipts changed: got %v, want %v", got, want)
			}
			if len(backend.calls) != 1 || backend.single.Load() != 0 {
				t.Fatalf("batch calls=%d, single calls=%d", len(backend.calls), backend.single.Load())
			}
			call := <-backend.calls
			if !call.authenticated || call.deadline.IsZero() || call.deadline.Sub(deadline).Abs() > 100*time.Millisecond {
				t.Errorf("authentication=%t, deadline=%v, want %v", call.authenticated, call.deadline, deadline)
			}
			if !proto.Equal(call.request, input.Proto()) {
				t.Errorf("input changed or split: got %v", call.request)
			}
		})
	}
}

func TestBatchCancelRejectsUnsafeScopeBeforeRPC(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	client, err := orderclient.New(t.Context(), "passthrough:///cancel-validation",
		orderclient.WithAuthToken(testUserToken),
		orderclient.WithDialOptions(grpc.WithChainUnaryInterceptor(func(context.Context, string, any, any, *grpc.ClientConn, grpc.UnaryInvoker, ...grpc.CallOption) error {
			calls.Add(1)
			return status.Error(codes.Internal, "unexpected RPC for invalid batch")
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	valid := orderclient.BatchCancelInput{
		UserID:   7,
		Symbol:   "BTCUSDT",
		OrderIDs: []uint64{42},
	}
	cases := []*pb.BatchCancelRequest{nil}
	for _, mutate := range []func(*pb.BatchCancelRequest){
		func(req *pb.BatchCancelRequest) { req.UserId = 0 },
		func(req *pb.BatchCancelRequest) { req.UserId = -1 },
		func(req *pb.BatchCancelRequest) { req.FundId = -1 },
		func(req *pb.BatchCancelRequest) { req.Symbol = " " },
		func(req *pb.BatchCancelRequest) { req.Symbol = "bad\x00symbol" },
		func(req *pb.BatchCancelRequest) { req.Symbol = string(make([]byte, 65)) },
		func(req *pb.BatchCancelRequest) { req.OrderIds = nil },
		func(req *pb.BatchCancelRequest) { req.OrderIds = []uint64{0} },
		func(req *pb.BatchCancelRequest) { req.OrderIds = []uint64{42, 42} },
		func(req *pb.BatchCancelRequest) { req.OrderIds = make([]uint64, orderclient.MaxBatchCancelOrders+1) },
	} {
		req := valid.Proto()
		mutate(req)
		cases = append(cases, req)
	}
	for index, req := range cases {
		if _, err := client.BatchCancel(t.Context(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("case %d error=%v, want InvalidArgument", index, err)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("invalid requests sent %d RPCs", calls.Load())
	}
}

func TestBatchCancelInputCopiesIDs(t *testing.T) {
	t.Parallel()
	input := orderclient.BatchCancelInput{
		UserID:   7,
		FundID:   9001,
		Symbol:   " btcusdt ",
		OrderIDs: []uint64{99, 41},
	}
	req := input.Proto()
	input.OrderIDs[0] = 0
	if req.GetOrderIds()[0] != 99 || req.GetOrderIds()[1] != 41 || req.GetSymbol() != input.Symbol || req.GetFundId() != input.FundID || req.GetUserId() != input.UserID {
		t.Errorf("Proto rewrote scope or retained mutable IDs: %v", req)
	}
}
