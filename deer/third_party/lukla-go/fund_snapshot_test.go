package orderclient_test

import (
	"context"
	"net"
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

type fundSnapshotCall struct {
	request       *pb.GetFundSnapshotRequest
	authenticated bool
	deadline      time.Time
}

type fundSnapshotServer struct {
	pb.UnimplementedOrderServer
	calls    chan<- fundSnapshotCall
	reply    *pb.GetFundSnapshotResponse
	failure  error
	compress bool
}

func (s *fundSnapshotServer) GetFundSnapshot(ctx context.Context, req *pb.GetFundSnapshotRequest) (*pb.GetFundSnapshotResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	deadline, _ := ctx.Deadline()
	call := fundSnapshotCall{
		request: req,
		authenticated: len(md.Get("authorization")) == 1 && md.Get("authorization")[0] == "Bearer "+testUserToken &&
			len(md.Get("x-orderbook-protocol")) == 1 && md.Get("x-orderbook-protocol")[0] == "2",
		deadline: deadline,
	}
	select {
	case s.calls <- call:
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if s.compress {
		if err := grpc.SetSendCompressor(ctx, "gzip"); err != nil {
			return nil, err
		}
	}
	return s.reply, s.failure
}

func TestGetFundSnapshotForFundUsesOneAuthenticatedRPCAndPreservesAmountsAndErrors(t *testing.T) {
	t.Parallel()
	want := &pb.GetFundSnapshotResponse{
		Account: &pb.GetAccountResponse{
			UserId:    7,
			FundId:    9001,
			Coin:      "USDT",
			Balance:   "1234.0000000001",
			Frozen:    "1.0000000001",
			Available: "1233.0000000000",
		},
		Orders: []*pb.OrderRow{
			{
				UserId:  7,
				FundId:  9001,
				OrderId: 42,
				Symbol:  "BTCUSDT",
			},
		},
		Positions: []*pb.PositionRow{
			{
				UserId:     7,
				FundId:     9001,
				PositionId: "live-position",
				Size:       "0.00000001",
			},
		},
	}
	for _, test := range []struct {
		name     string
		fundID   int64
		compress bool
		failure  error
	}{
		{
			name:   "plain reply",
			fundID: 9001,
		},
		{
			name:     "gzip reply",
			fundID:   9001,
			compress: true,
		},
		{
			name: "zero fund forwarded to server",
		},
		{
			name:    "overload without automatic retry",
			fundID:  9001,
			failure: status.Error(codes.ResourceExhausted, "financial executor admission budget full"),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			// One call is expected; retain unexpected repeats so the assertion can report them.
			calls := make(chan fundSnapshotCall, 4)
			backend := &fundSnapshotServer{
				calls:    calls,
				reply:    want,
				failure:  test.failure,
				compress: test.compress,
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
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			client, err := orderclient.New(ctx, "passthrough:///fund-snapshot-test",
				orderclient.WithAuthToken(testUserToken),
				orderclient.WithDialOptions(grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
					return listener.Dial()
				})),
			)
			if err != nil {
				t.Fatalf("New(bufconn) = %v, want nil", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			got, err := client.GetFundSnapshotForFund(ctx, 7, test.fundID)
			if status.Code(err) != status.Code(test.failure) {
				t.Fatalf("GetFundSnapshotForFund(7, %d) error = %v, want %v", test.fundID, err, test.failure)
			}
			if test.failure == nil && !proto.Equal(got, want) {
				t.Errorf("GetFundSnapshotForFund(7, %d) = %v, want %v", test.fundID, got, want)
			}
			if count := len(calls); count != 1 {
				t.Fatalf("GetFundSnapshotForFund RPC count = %d, want 1", count)
			}
			call := <-calls
			if !call.authenticated || call.request.UserId != 7 || call.request.FundId != test.fundID {
				t.Errorf("GetFundSnapshotForFund request = %+v, authenticated=%t, want user 7, fund %d, authenticated", call.request, call.authenticated, test.fundID)
			}
			if call.deadline.IsZero() || call.deadline.After(deadline.Add(10*time.Millisecond)) {
				t.Errorf("GetFundSnapshotForFund deadline = %v, want caller deadline %v or earlier", call.deadline, deadline)
			}
		})
	}
}
