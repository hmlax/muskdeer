package venue

import (
	"io"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/hmlax/muskdeer/deer/logging"
	config "github.com/hmlax/muskdeer/deer/pb/common/config/v1"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	execution "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

type timeoutTestClient struct {
	gateway.Client
	timeout time.Duration
}

func (c *timeoutTestClient) SetOperationTimeout(timeout time.Duration) { c.timeout = timeout }

func liveTiming(r *Runtime, timeout time.Duration) {
	edited := *r.settings()
	edited.OperationTimeout = timeout
	r.live.Store(&edited)
}

func TestSharedSessionFollowsLongestCurrentOperationTimeout(t *testing.T) {
	short := &Runtime{cfg: &venueconfig.RuntimeConfig{OperationTimeout: 500 * time.Millisecond}}
	long := &Runtime{cfg: &venueconfig.RuntimeConfig{OperationTimeout: 2 * time.Second}}
	client := &timeoutTestClient{}
	instances := &Instances{ordered: []*Runtime{short, long}, client: &atomic.Pointer[gatewaySession]{}}
	instances.followOperationTimeouts() // No session yet: nothing to bound.
	instances.client.Store(&gatewaySession{Client: client})
	instances.followOperationTimeouts()
	if client.timeout != 2*time.Second {
		t.Fatalf("startup bound = %v", client.timeout)
	}
	liveTiming(short, 4*time.Second)
	instances.followOperationTimeouts()
	if client.timeout != 4*time.Second || short.cfg.OperationTimeout != 500*time.Millisecond {
		t.Fatalf("raised bound = %v, startup %v", client.timeout, short.cfg.OperationTimeout)
	}
	liveTiming(short, 300*time.Millisecond)
	liveTiming(long, 200*time.Millisecond)
	instances.followOperationTimeouts()
	if client.timeout != time.Second {
		t.Fatalf("lowered bound = %v, want the one second floor", client.timeout)
	}
}

func TestWashTradeChecksTheCurrentLiveQuantity(t *testing.T) {
	logger, err := logging.New(t.Context(), nil, logging.Identity{Service: "execution", Instance: "wash-live-test"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := logger.Close(); err != nil {
			t.Error(err)
		}
	})
	client := &washTestClient{}
	runtime := &Runtime{
		cfg: &venueconfig.RuntimeConfig{
			InstanceID:       7,
			Revision:         3,
			Template:         domain.StrategyTemplateWashTrade,
			OperationTimeout: time.Second,
			Venue: &common.VenuePolicy{
				Profiles: []*common.VenueProfilePolicy{{Symbol: "BTCUSDT", PriceTick: "0.1", QuantityStep: "0.001"}},
				SyntheticTape: &config.SyntheticTape{
					Enabled:         true,
					DevelopmentOnly: true,
					Mode:            config.SyntheticTapeMode_SYNTHETIC_TAPE_MODE_BOOK,
					Interval:        durationpb.New(time.Millisecond),
					Profiles:        []*config.SyntheticTapeProfile{{Symbol: "BTCUSDT", Quantity: "0.01"}},
				},
			},
		},
		client:  &atomic.Pointer[gatewaySession]{},
		closing: &atomic.Bool{},
		logger:  logger,
	}
	runtime.client.Store(&gatewaySession{Client: client})
	runtime.washControl.Store(&washControl{active: true, observed: time.Now()})
	request := func(quantity string) *execution.WashTradeRequest {
		return &execution.WashTradeRequest{
			StrategyInstanceId: 7,
			StrategyRevision:   3,
			Symbol:             "BTCUSDT",
			Side:               string(domain.SideBuy),
			Price:              "101",
			Quantity:           quantity,
			Source: &execution.WashTradeRequest_Book{Book: &common.VenueBook{
				Symbol:       "BTCUSDT",
				Source:       native.Source,
				Segment:      native.Segment,
				Sequence:     42,
				ValidUntilMs: time.Now().Add(native.BookAge).UnixMilli(),
				Publisher:    &common.VenueAuthority{AccountId: native.MarketKey("BTCUSDT")},
				Bids:         []*common.VenueLevel{{Price: "99"}},
				Asks:         []*common.VenueLevel{{Price: "101"}},
			}},
		}
	}
	ctx := washTestContext(t.Context())
	if reply, err := runtime.WashTrade(ctx, request("0.01")); err != nil || reply.GetState() != native.SyntheticPublished {
		t.Fatalf("startup quantity = %v, %v", reply, err)
	}
	edited := *runtime.cfg
	edited.Venue = proto.CloneOf(runtime.cfg.Venue)
	edited.Venue.SyntheticTape.Profiles[0].Quantity = "0.02"
	runtime.live.Store(&edited)
	time.Sleep(2 * time.Millisecond)
	if _, err := runtime.WashTrade(ctx, request("0.01")); status.Code(err) != codes.InvalidArgument || client.calls != 1 {
		t.Fatalf("replaced quantity = %v, calls %d", err, client.calls)
	}
	if reply, err := runtime.WashTrade(ctx, request("0.02")); err != nil || reply.GetState() != native.SyntheticPublished || client.calls != 2 {
		t.Fatalf("live quantity = %v, %v, calls %d", reply, err, client.calls)
	}
	if runtime.cfg.Venue.SyntheticTape.Profiles[0].Quantity != "0.01" {
		t.Fatal("startup settings modified")
	}
}
