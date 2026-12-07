package venue

import (
	"context"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// WashTrade checks memory settings/source, then requests one SDK publication.
// The adapter filters events that do not satisfy current venue market rules.
// There are deliberately no database, batch, sequence, or receipt operations.
func (r *Runtime) WashTrade(ctx context.Context, input *pb.WashTradeRequest) (*common.SyntheticTapeResult, error) {
	timing := washRuntimeTiming{entered: time.Now()}
	client, err := r.currentWashClient(ctx, input.GetStrategyInstanceId(), input.GetStrategyRevision(), input.GetSymbol())
	if err != nil {
		return nil, err
	}
	// One settings read checks this event; an edit applies to the next one.
	cfg := r.settings()
	base, err := native.WashTarget(cfg.Venue, input)
	if err != nil || base.GetPrice() != input.GetPrice() || base.GetSide() != input.GetSide() {
		return nil, status.Error(codes.InvalidArgument, native.MessageInvalid)
	}
	until := input.GetBook().GetValidUntilMs()
	if input.GetTrade() != nil {
		until = input.GetTrade().GetValidUntilMs()
	}
	left := min(time.Until(time.UnixMilli(until))-50*time.Millisecond, cfg.OperationTimeout)
	if left <= 0 {
		return nil, status.Error(codes.InvalidArgument, native.MessageInvalid)
	}
	op, cancel := context.WithTimeout(ctx, left)
	defer cancel()
	timing.control = time.Now()
	rules, err := client.WashMarket(op, input.Symbol)
	if err != nil || rules == nil || !time.Now().Before(rules.ValidUntil) {
		return nil, status.Error(codes.FailedPrecondition, native.MessageInvalid)
	}
	timing.rules = time.Now()
	target, err := native.WashTargetForMarket(cfg.Venue, input, rules.Market)
	if errors.Is(err, native.ErrWashMinimumAboveLimit) {
		return nil, status.Error(codes.FailedPrecondition, native.MessageWashMinimumAboveLimit)
	}
	if err != nil || target.GetQuantity() != input.Quantity {
		return nil, status.Error(codes.InvalidArgument, native.MessageInvalid)
	}
	if err := op.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if err := r.admitWashFrequency(cfg, input, time.Now()); err != nil {
		return nil, err
	}
	timing.validated = time.Now()
	observed, observation := gateway.WithWashObservation(op)
	response, sendErr := client.WashTrade(observed, &gateway.SyntheticRequest{
		Symbol:   input.Symbol,
		Side:     domain.Side(input.Side),
		Price:    input.Price,
		Quantity: input.Quantity,
	})
	if errors.Is(sendErr, gateway.ErrBelowMarketMinimum) {
		return &common.SyntheticTapeResult{
			State:       native.SyntheticSkippedMinimum,
			SourceTrade: proto.CloneOf(input.GetTrade()),
		}, nil
	}
	if errors.Is(sendErr, gateway.ErrNotDispatched) {
		return nil, status.Error(codes.FailedPrecondition, native.MessageInvalid)
	}
	state := native.SyntheticPublished
	receiptReason := washReceiptReason(input, response)
	if sendErr != nil || receiptReason != washReceiptOK {
		state = native.SyntheticUnknown
	}
	result := &common.SyntheticTapeResult{
		State:       state,
		SourceTrade: proto.CloneOf(input.GetTrade()),
	}
	if response != nil {
		result.TradeId, result.Price, result.Quantity, result.TimestampMs = response.TradeID, response.Price, response.Quantity, response.TimestampMS
	}
	if err := r.logWashOutcome(ctx, washLogOutcome{
		input:           input,
		state:           state,
		minimumAdjusted: target.Quantity != base.Quantity,
		failure:         sendErr,
		receiptReason:   receiptReason,
		observation:     observation,
		timing:          timing,
	}); err != nil {
		return nil, err
	}
	return result, nil
}
