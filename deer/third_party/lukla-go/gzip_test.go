package orderclient_test

import (
	"context"
	"net"
	"testing"
	"time"

	orderclient "gitlab.com/himalaya/lukla-go"
	"gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

func TestSDKReadsNegotiatedGzipAndLegacyReplies(t *testing.T) {
	t.Parallel()
	for _, compressed := range []bool{true, false} {
		name := "legacy"
		if compressed {
			name = "gzip"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			listener := bufconn.Listen(1024 * 1024)
			server := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				if compressed {
					if err := grpc.SetSendCompressor(ctx, "gzip"); err != nil {
						return nil, err
					}
				}
				return handler(ctx, req)
			}))
			pb.RegisterOrderServer(server, &fundServer{})
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			t.Cleanup(func() { _ = listener.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client, err := orderclient.New(ctx, "passthrough:///gzip-test", orderclient.WithAuthToken(testUserToken), orderclient.WithDialOptions(grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() })))
			if err != nil {
				t.Fatalf("New(bufconn) = %v, want nil", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			account, err := client.GetAccountForFund(ctx, 7, 9001)
			if err != nil {
				t.Fatalf("GetAccountForFund(7, 9001) = %v, want decoded reply", err)
			}
			if account.UserId != 7 || account.FundId != 9001 {
				t.Errorf("GetAccountForFund(7, 9001) = user %d fund %d, want user 7 fund 9001", account.UserId, account.FundId)
			}
		})
	}
}
