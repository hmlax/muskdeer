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

type batchCall struct {
	request       *pb.BatchPlaceRequest
	authenticated bool
	deadline      time.Time
}

type batchServer struct {
	pb.UnimplementedOrderServer
	calls      chan batchCall
	reply      *pb.BatchPlaceResponse
	failure    error
	compressed bool
	single     atomic.Int32
}

func (s *batchServer) BatchPlace(ctx context.Context, req *pb.BatchPlaceRequest) (*pb.BatchPlaceResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	deadline, _ := ctx.Deadline()
	s.calls <- batchCall{
		request: proto.Clone(req).(*pb.BatchPlaceRequest),
		authenticated: len(md.Get("authorization")) == 1 && md.Get("authorization")[0] == "Bearer "+testUserToken &&
			len(md.Get("x-orderbook-protocol")) == 1 && md.Get("x-orderbook-protocol")[0] == "2",
		deadline: deadline,
	}
	if s.compressed {
		if err := grpc.SetSendCompressor(ctx, "gzip"); err != nil {
			return nil, err
		}
	}
	return s.reply, s.failure
}

func (s *batchServer) Place(context.Context, *pb.PlaceRequest) (*pb.PlaceOrderResponse, error) {
	s.single.Add(1)
	return nil, status.Error(codes.Internal, "unexpected single Place call")
}

func TestBatchPlaceWithUsesOneRPCAndPreservesPartialResultsAndExactInput(t *testing.T) {
	t.Parallel()
	marginRate := "0.030000000000000000"
	input := orderclient.BatchPlaceInput{
		UserID:       7,
		FundID:       9001,
		Symbol:       "BTCUSDT",
		Side:         pb.Side_SIDE_BUY,
		PositionType: pb.PositionType_POSITION_TYPE_ISOLATED,
		MarginRate:   &marginRate,
		Orders: []orderclient.BatchPlaceOrderInput{
			{
				OrderKind:   pb.OrderKind_ORDER_KIND_LIMIT,
				Price:       "95000.12345678",
				Quantity:    "0.00000001",
				ClientID:    "correlation",
				RequestID:   "stable-first",
				TimeInForce: pb.TimeInForce_TIME_IN_FORCE_GTD,
				GtdExpiry:   1999999999,
			},
			{
				OrderKind: pb.OrderKind_ORDER_KIND_POST_ONLY,
				Price:     "94999.00000001",
				Quantity:  "0.12345678",
				ClientID:  "correlation",
				RequestID: "stable-second",
			},
		},
	}
	want := &pb.BatchPlaceResponse{
		Results: []*pb.BatchPlaceResult{
			{
				Index:     0,
				ClientId:  "correlation",
				RequestId: "stable-first",
				Result: &pb.BatchPlaceResult_Response{
					Response: &pb.PlaceOrderResponse{
						OrderId:  42,
						Status:   "OPEN",
						ClientId: "correlation",
					},
				},
			},
			{
				Index:     1,
				ClientId:  "correlation",
				RequestId: "stable-second",
				Result: &pb.BatchPlaceResult_Error{
					Error: &pb.BatchPlaceError{
						GrpcCode:  int32(codes.FailedPrecondition),
						Message:   "[E1007] insufficient margin",
						ErrorCode: 1007,
					},
				},
			},
		},
	}
	for _, test := range []struct {
		name       string
		compressed bool
		failure    error
	}{
		{
			name: "partial success",
		},
		{
			name:       "gzip partial success",
			compressed: true,
		},
		{
			name:    "unavailable is not replayed despite configured retries",
			failure: status.Error(codes.Unavailable, "batch response unavailable"),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			backend := &batchServer{
				calls:      make(chan batchCall, 8),
				reply:      want,
				failure:    test.failure,
				compressed: test.compressed,
			}
			listener := bufconn.Listen(1024 * 1024)
			server := grpc.NewServer()
			pb.RegisterOrderServer(server, backend)
			serveDone := make(chan struct{})
			go func() {
				defer close(serveDone)
				_ = server.Serve(listener)
			}()
			t.Cleanup(func() {
				server.Stop()
				_ = listener.Close()
				<-serveDone
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			client, err := orderclient.New(ctx, "passthrough:///batch-place-test",
				orderclient.WithAuthToken(testUserToken),
				orderclient.WithDialOptions(
					grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
						return listener.Dial()
					}),
					grpc.WithDefaultServiceConfig(`{"methodConfig":[{"name":[{"service":"orderservice.Order","method":"BatchPlace"}],"retryPolicy":{"MaxAttempts":4,"InitialBackoff":"0.001s","MaxBackoff":"0.001s","BackoffMultiplier":1,"RetryableStatusCodes":["UNAVAILABLE"]}}]}`),
				),
			)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			got, err := client.BatchPlaceWith(ctx, input)
			if status.Code(err) != status.Code(test.failure) {
				t.Fatalf("BatchPlaceWith error = %v, want %v", err, test.failure)
			}
			if test.failure == nil && !proto.Equal(got, want) {
				t.Errorf("BatchPlaceWith = %v, want ordered partial results %v", got, want)
			}
			if len(backend.calls) != 1 || backend.single.Load() != 0 {
				t.Fatalf("batch calls=%d, single calls=%d; want one batch RPC", len(backend.calls), backend.single.Load())
			}
			call := <-backend.calls
			// grpc-timeout carries a rounded relative duration. Server decoding
			// includes transport time, so compare with a small scheduling margin.
			if !call.authenticated || call.deadline.IsZero() || call.deadline.Sub(deadline).Abs() > 100*time.Millisecond {
				t.Errorf("batch authentication=%t, deadline=%v, caller deadline=%v", call.authenticated, call.deadline, deadline)
			}
			if !proto.Equal(call.request, input.Proto()) {
				t.Errorf("batch input changed: %v", call.request)
			}
			if call.request.Orders[0].Price != "95000.12345678" || call.request.GetMarginRate() != marginRate {
				t.Errorf("exact decimal strings changed: %v", call.request)
			}
		})
	}
}

func TestBatchPlaceInputPreservesReduceAndOptionalMarginPresence(t *testing.T) {
	t.Parallel()
	input := orderclient.BatchPlaceInput{
		UserID:     7,
		FundID:     9001,
		Symbol:     "BTCUSDT",
		Side:       pb.Side_SIDE_SELL,
		ReduceOnly: true,
		Leverage:   10,
		PositionID: "original-position",
		Orders: []orderclient.BatchPlaceOrderInput{
			{
				OrderKind: pb.OrderKind_ORDER_KIND_LIMIT,
				Price:     "95000.00",
				Quantity:  "0.00000001",
				RequestID: "original-reduce",
			},
		},
	}
	encoded, err := proto.Marshal(input.Proto())
	if err != nil {
		t.Fatal(err)
	}
	var got pb.BatchPlaceRequest
	if err := proto.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if !got.ReduceOnly || got.Side != pb.Side_SIDE_SELL || got.PositionId != input.PositionID || got.MarginRate != nil || got.Orders[0].RequestId != "original-reduce" {
		t.Errorf("batch reduce protobuf round trip = %v", &got)
	}
}

func TestBatchPlaceRejectsNonLimitKindsBeforeAnyRPC(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	client, err := orderclient.New(ctx, "passthrough:///batch-kind-validation",
		orderclient.WithAuthToken(testUserToken),
		orderclient.WithDialOptions(grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			calls.Add(1)
			return status.Error(codes.Internal, "unexpected RPC for invalid batch kind")
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	for _, reduceOnly := range []bool{false, true} {
		for _, kind := range []pb.OrderKind{pb.OrderKind_ORDER_KIND_MARKET, -1, 999} {
			for index := range 3 {
				input := orderclient.BatchPlaceInput{
					UserID:     7,
					FundID:     9001,
					Symbol:     "BTCUSDT",
					ReduceOnly: reduceOnly,
					Orders: []orderclient.BatchPlaceOrderInput{
						{OrderKind: pb.OrderKind_ORDER_KIND_LIMIT},
						{OrderKind: pb.OrderKind_ORDER_KIND_POST_ONLY},
						{OrderKind: pb.OrderKind_ORDER_KIND_LIMIT},
					},
				}
				input.Orders[index].OrderKind = kind
				for _, typed := range []bool{false, true} {
					var err error
					if typed {
						_, err = client.BatchPlaceWith(ctx, input)
					} else {
						_, err = client.BatchPlace(ctx, input.Proto())
					}
					if status.Code(err) != codes.InvalidArgument {
						t.Fatalf("kind=%d index=%d reduce=%t typed=%t: %v", kind, index, reduceOnly, typed, err)
					}
				}
			}
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid batches made %d RPCs", calls.Load())
	}
}
