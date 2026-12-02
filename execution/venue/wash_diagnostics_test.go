package venue

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/hmlax/muskdeer/deer/logging"
	config "github.com/hmlax/muskdeer/deer/pb/common/config/v1"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

func TestWashReceiptReasonsKeepExactDecimalAcceptance(t *testing.T) {
	input := &pb.WashTradeRequest{
		Price:    "101",
		Quantity: "0.01",
	}
	valid := func() *gateway.SyntheticResult {
		return &gateway.SyntheticResult{
			TradeID:     "receipt",
			TimestampMS: 1,
			Price:       "101.000",
			Quantity:    "0.0100",
		}
	}
	for _, test := range []struct {
		name   string
		edit   func(*gateway.SyntheticResult)
		want   string
		absent bool
	}{
		{
			name: "valid canonical decimals",
			want: washReceiptOK,
		},
		{
			name:   "missing response",
			absent: true,
			want:   washReceiptMissing,
		},
		{
			name: "missing identity",
			edit: func(r *gateway.SyntheticResult) { r.TradeID = "" },
			want: washReceiptTradeIDMissing,
		},
		{
			name: "missing timestamp",
			edit: func(r *gateway.SyntheticResult) { r.TimestampMS = 0 },
			want: washReceiptTimestampMissing,
		},
		{
			name: "bad price",
			edit: func(r *gateway.SyntheticResult) { r.Price = "sensitive receipt payload" },
			want: washReceiptPriceInvalid,
		},
		{
			name: "bad quantity",
			edit: func(r *gateway.SyntheticResult) { r.Quantity = "invalid" },
			want: washReceiptQuantityInvalid,
		},
		{
			name: "price mismatch",
			edit: func(r *gateway.SyntheticResult) { r.Price = "102" },
			want: washReceiptPriceMismatch,
		},
		{
			name: "quantity mismatch",
			edit: func(r *gateway.SyntheticResult) { r.Quantity = "0.02" },
			want: washReceiptQuantityMismatch,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := valid()
			if test.absent {
				response = nil
			} else if test.edit != nil {
				test.edit(response)
			}
			if got := washReceiptReason(input, response); got != test.want {
				t.Fatalf("receipt reason = %s, want %s", got, test.want)
			}
		})
	}
}

type diagnosticWashClient struct {
	*washTestClient
	response *gateway.SyntheticResult
	err      error
}

func (c *diagnosticWashClient) WashTrade(ctx context.Context, _ *gateway.SyntheticRequest) (*gateway.SyntheticResult, error) {
	c.calls++
	started := time.Now()
	gateway.RecordWashCall(ctx, gateway.WashCallObservation{
		StartedAt:             started,
		CompletedAt:           started.Add(time.Millisecond),
		DeadlineSet:           true,
		DeadlineRemaining:     73 * time.Millisecond,
		TransportEntered:      true,
		BodyAttempted:         true,
		BodyDeadlineSet:       true,
		BodyDeadlineRemaining: 51 * time.Millisecond,
		Phase:                 "receive_response",
		GRPCCode:              status.Code(c.err).String(),
		ContextCode:           codes.OK.String(),
	})
	return c.response, c.err
}

type washDiagnosticRecord struct {
	Message     string `json:"msg"`
	SDKCode     string `json:"sdk_grpc_code"`
	SDKObserved bool   `json:"sdk_observed"`
	RemainingMS int64  `json:"sdk_remaining_ms"`
	SendLeftMS  int64  `json:"sdk_send_remaining_ms"`
	Receipt     string `json:"receipt_reason"`
	Unknown     string `json:"unknown_reason"`
	SourceID    string `json:"source_event_id"`
	InstanceID  int64  `json:"strategy_instance_id"`
	BodyAttempt bool   `json:"sdk_body_attempted"`
}

func TestWashDiagnosticLogSeparatesSDKErrorFromInvalidReceiptWithoutReplay(t *testing.T) {
	for _, test := range []struct {
		name    string
		failure error
		reply   *gateway.SyntheticResult
		reason  string
		receipt string
		state   string
	}{
		{
			name:    "SDK error",
			failure: status.Error(codes.DeadlineExceeded, "sdk-test-token secret request body"),
			reason:  washUnknownSDKError,
			receipt: washReceiptMissing,
			state:   native.SyntheticUnknown,
		},
		{
			name:    "missing successful reply",
			reason:  washUnknownReceipt,
			receipt: washReceiptMissing,
			state:   native.SyntheticUnknown,
		},
		{
			name: "mismatched reply",
			reply: &gateway.SyntheticResult{
				TradeID:     "receipt",
				TimestampMS: 1,
				Price:       "999",
				Quantity:    "0.001",
			},
			reason:  washUnknownReceipt,
			receipt: washReceiptPriceMismatch,
			state:   native.SyntheticUnknown,
		},
		{
			name: "valid receipt with SDK error stays unknown",
			reply: &gateway.SyntheticResult{
				TradeID:     "receipt",
				TimestampMS: 1,
				Price:       "101",
				Quantity:    "0.001",
			},
			failure: status.Error(codes.DeadlineExceeded, "sdk-test-token secret request body"),
			reason:  washUnknownSDKError,
			receipt: washReceiptOK,
			state:   native.SyntheticUnknown,
		},
		{
			name: "valid successful receipt",
			reply: &gateway.SyntheticResult{
				TradeID:     "receipt",
				TimestampMS: 1,
				Price:       "101",
				Quantity:    "0.001",
			},
			reason:  washUnknownNone,
			receipt: washReceiptOK,
			state:   native.SyntheticPublished,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			client := &diagnosticWashClient{
				washTestClient: &washTestClient{},
				response:       test.reply,
				err:            test.failure,
			}
			r, input := diagnosticWashRuntime(t, &output, client)
			ctx := washTestContext(t.Context())
			response, err := r.WashTrade(ctx, input)
			if err != nil || response.GetState() != test.state || client.calls != 1 {
				t.Fatalf("logging changed UNKNOWN result: %v %v sends=%d", response, err, client.calls)
			}
			var record washDiagnosticRecord
			if err := json.Unmarshal(output.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			if record.Message != test.state || record.Unknown != test.reason || !record.SDKObserved || !record.BodyAttempt || record.RemainingMS != 73 || record.SendLeftMS != 51 || record.SourceID != "42" || record.InstanceID != 7 || record.Receipt != test.receipt {
				t.Fatalf("incomplete or inaccurate diagnostic: %+v", record)
			}
			if bytes.Contains(output.Bytes(), []byte("sdk-test-token")) || bytes.Contains(output.Bytes(), []byte("secret request body")) {
				t.Fatal("diagnostic leaked an upstream error message")
			}
			if _, err := r.WashTrade(ctx, input); status.Code(err) != codes.AlreadyExists || client.calls != 1 {
				t.Fatalf("diagnostic replayed UNKNOWN source: %v sends=%d", err, client.calls)
			}
		})
	}
}

func diagnosticWashRuntime(t *testing.T, writer io.Writer, client gateway.Client) (*Runtime, *pb.WashTradeRequest) {
	t.Helper()
	logger, err := logging.New(t.Context(), nil, logging.Identity{
		Service:  "execution",
		Instance: "wash-diagnostics-test",
	}, writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := logger.Close(); err != nil {
			t.Error(err)
		}
	})
	r := &Runtime{
		cfg: &venueconfig.RuntimeConfig{
			InstanceID:       7,
			Revision:         3,
			Template:         domain.StrategyTemplateWashTrade,
			OperationTimeout: time.Second,
			Venue: &common.VenuePolicy{
				QuantityFraction: "0.1",
				Profiles: []*common.VenueProfilePolicy{{
					Symbol:       "BTCUSDT",
					PriceTick:    "0.1",
					QuantityStep: "0.001",
				}},
				SyntheticTape: &config.SyntheticTape{
					Enabled:         true,
					DevelopmentOnly: true,
					Mode:            config.SyntheticTapeMode_SYNTHETIC_TAPE_MODE_AGG_TRADE,
					Interval:        durationpb.New(0),
					Profiles: []*config.SyntheticTapeProfile{{
						Symbol:   "BTCUSDT",
						Quantity: "0.01",
					}},
				},
			},
		},
		logger:  logger,
		client:  &atomic.Pointer[gatewaySession]{},
		closing: &atomic.Bool{},
	}
	r.client.Store(&gatewaySession{Client: client})
	r.washControl.Store(&washControl{
		active:   true,
		observed: time.Now(),
	})
	now := time.Now().UnixMilli()
	return r, &pb.WashTradeRequest{
		StrategyInstanceId: 7,
		StrategyRevision:   3,
		Symbol:             "BTCUSDT",
		Side:               string(domain.SideBuy),
		Price:              "101",
		Quantity:           "0.001",
		Source: &pb.WashTradeRequest_Trade{Trade: &common.VenueTrade{
			Symbol:       "BTCUSDT",
			Source:       native.Source,
			Segment:      native.Segment,
			Side:         string(domain.SideBuy),
			Price:        "101",
			Quantity:     "0.01",
			EventId:      "42",
			EventAtMs:    now,
			TradeAtMs:    now,
			ReceivedAtMs: now,
			ValidUntilMs: now + native.TradeAge.Milliseconds(),
			Publisher:    &common.VenueAuthority{AccountId: native.TradeKey("BTCUSDT")},
		}},
	}
}
