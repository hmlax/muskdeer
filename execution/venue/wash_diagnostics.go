package venue

import (
	"context"
	"log/slog"

	"google.golang.org/grpc/status"

	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

const (
	washReceiptOK               = "ok"
	washReceiptMissing          = "missing_response"
	washReceiptTradeIDMissing   = "missing_trade_id"
	washReceiptTimestampMissing = "missing_timestamp"
	washReceiptPriceInvalid     = "invalid_price"
	washReceiptQuantityInvalid  = "invalid_quantity"
	washRequestPriceInvalid     = "invalid_request_price"
	washRequestQuantityInvalid  = "invalid_request_quantity"
	washReceiptPriceMismatch    = "price_mismatch"
	washReceiptQuantityMismatch = "quantity_mismatch"

	washUnknownNone     = "none"
	washUnknownSDKError = "sdk_error"
	washUnknownReceipt  = "receipt_invalid"
)

type washLogOutcome struct {
	input           *pb.WashTradeRequest
	state           string
	minimumAdjusted bool
	failure         error
	receiptReason   string
	observation     *gateway.WashObservation
	timing          washRuntimeTiming
}

// One existing outcome event carries diagnostics. It does not log raw SDK
// messages/receipts, introduce another ledger, or decide whether to send again.
func (r *Runtime) logWashOutcome(ctx context.Context, outcome washLogOutcome) error {
	call, observed := outcome.observation.Load()
	unknown := washUnknownNone
	if outcome.failure != nil {
		unknown = washUnknownSDKError
	} else if outcome.receiptReason != washReceiptOK {
		unknown = washUnknownReceipt
	}
	code := call.GRPCCode
	if !observed {
		code = status.Code(outcome.failure).String()
	}
	input := outcome.input
	until := input.GetBook().GetValidUntilMs()
	if input.GetTrade() != nil {
		until = input.GetTrade().GetValidUntilMs()
	}
	attrs := []slog.Attr{
		slog.String("symbol", input.Symbol),
		slog.String("price", input.Price),
		slog.String("quantity", input.Quantity),
		slog.Bool("minimum_adjusted", outcome.minimumAdjusted),
		slog.Int("diagnostic_version", 1),
		slog.Int64("strategy_instance_id", input.StrategyInstanceId),
		slog.Int64("strategy_revision", input.StrategyRevision),
		slog.String("source_event_id", input.GetTrade().GetEventId()),
		slog.Int64("source_sequence", input.GetBook().GetSequence()),
		slog.Int64("source_valid_until_ms", until),
		slog.Bool("sdk_observed", observed),
		slog.String("sdk_grpc_code", code),
		slog.Uint64("sdk_business_code", uint64(call.BusinessCode)),
		slog.Int64("sdk_elapsed_ms", call.CompletedAt.Sub(call.StartedAt).Milliseconds()),
		slog.Bool("sdk_deadline_set", call.DeadlineSet),
		slog.Int64("sdk_remaining_ms", call.DeadlineRemaining.Milliseconds()),
		slog.Bool("sdk_body_attempted", call.BodyAttempted),
		slog.Bool("sdk_send_deadline_set", call.BodyDeadlineSet),
		slog.Int64("sdk_send_remaining_ms", call.BodyDeadlineRemaining.Milliseconds()),
		slog.String("sdk_phase", call.Phase),
		slog.String("receipt_reason", outcome.receiptReason),
		slog.String("unknown_reason", unknown),
	}
	attrs = append(attrs, washFlowAttrs(ctx, input, outcome.timing, call.StartedAt)...)
	level := slog.LevelInfo
	if outcome.state == native.SyntheticUnknown {
		level = slog.LevelWarn
		var startedAt int64
		if observed {
			startedAt = call.StartedAt.UnixNano()
		}
		attrs = append(attrs,
			slog.Int64("sdk_started_at_ns", startedAt),
			slog.Int64("sdk_body_started_at_ns", call.BodyStartedAtUnixNano),
			slog.Bool("sdk_transport_entered", call.TransportEntered),
			slog.String("sdk_context_code", call.ContextCode),
			slog.Int64("source_received_at_ms", input.GetTrade().GetReceivedAtMs()),
		)
	}
	return r.logger.LogAttrs(ctx, level, outcome.state, attrs...)
}

func washReceiptReason(input *pb.WashTradeRequest, response *gateway.SyntheticResult) string {
	if response == nil {
		return washReceiptMissing
	}
	if response.GetTradeID() == "" {
		return washReceiptTradeIDMissing
	}
	if response.GetTimestampMS() == 0 {
		return washReceiptTimestampMissing
	}
	price, err := native.Value(response.Price, false, false)
	if err != nil {
		return washReceiptPriceInvalid
	}
	quantity, err := native.Value(response.Quantity, false, false)
	if err != nil {
		return washReceiptQuantityInvalid
	}
	expectedPrice, err := native.Value(input.Price, false, false)
	if err != nil {
		return washRequestPriceInvalid
	}
	expectedQuantity, err := native.Value(input.Quantity, false, false)
	if err != nil {
		return washRequestQuantityInvalid
	}
	if !price.Equal(expectedPrice) {
		return washReceiptPriceMismatch
	}
	if !quantity.Equal(expectedQuantity) {
		return washReceiptQuantityMismatch
	}
	return washReceiptOK
}
