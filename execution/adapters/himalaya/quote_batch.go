package himalaya

import (
	"context"
	"errors"
	"fmt"

	sdk "gitlab.com/himalaya/lukla-go"
	pb "gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

const (
	batchQuoteRejectedStatus = "REJECTED"
	messageBatchItemFailure  = "venue batch item failed"
)

type batchItemFailure struct {
	code     codes.Code
	business uint32
}

func (e *batchItemFailure) Error() string {
	return fmt.Sprintf("%s (grpc=%d business=%d)", messageBatchItemFailure, e.code, e.business)
}

func (e *batchItemFailure) GRPCStatus() *status.Status {
	return status.New(e.code, e.Error())
}

func quoteBatchFailure(count int, err error) []gateway.QuoteOutcome {
	results := make([]gateway.QuoteOutcome, count)
	for i := range results {
		results[i].Err = err
	}
	return results
}

func quoteBatchInput(requests []gateway.QuoteRequest) (*pb.BatchPlaceRequest, error) {
	if len(requests) == 0 || len(requests) > sdk.MaxBatchPlaceOrders {
		return nil, ErrInvalidSubmit
	}
	first := requests[0]
	seen := make(map[string]bool, len(requests))
	var batch *pb.BatchPlaceRequest
	for _, request := range requests {
		if request.Scope != first.Scope || request.Side != first.Side || request.Leverage != first.Leverage || len(request.ClientID) > 64 || seen[request.ClientID] {
			return nil, ErrInvalidSubmit
		}
		seen[request.ClientID] = true
		input, err := sdkOrderInput(SubmitRequest{
			UserID:   request.Scope.UserID,
			FundID:   request.Scope.FundID,
			Symbol:   request.Scope.Symbol,
			ClientID: request.ClientID,
			Side:     request.Side,
			Price:    request.Price,
			Quantity: request.Quantity,
			Leverage: request.Leverage,
		}, pb.OrderKind_ORDER_KIND_LIMIT)
		if err != nil {
			return nil, err
		}
		if batch == nil {
			batch = &pb.BatchPlaceRequest{
				UserId:       input.UserId,
				FundId:       input.FundId,
				Symbol:       input.Symbol,
				Side:         input.Side,
				Leverage:     input.Leverage,
				PositionType: input.PositionType,
			}
		}
		// Zoe's deployed batch accepts leverage but not margin_rate/request_id.
		// Client IDs are unchanged correlation IDs, never idempotency keys.
		batch.Orders = append(batch.Orders, &pb.BatchPlaceOrder{
			OrderKind:   input.OrderKind,
			Price:       input.Price,
			Quantity:    input.Quantity,
			TimeInForce: input.TimeInForce,
			ClientId:    input.ClientId,
		})
	}
	return batch, nil
}

// SubmitQuoteBatch sends one SDK RPC. Even items not yet executed by the remote
// owner remain ambiguous after cancellation; never replay any part of a batch.
func (c *Client) SubmitQuoteBatch(ctx context.Context, requests []gateway.QuoteRequest) []gateway.QuoteOutcome {
	if c == nil || c.sdk == nil || ctx == nil {
		return quoteBatchFailure(len(requests), errors.Join(errSDKNotDispatched, ErrInvalidSubmit))
	}
	input, err := quoteBatchInput(requests)
	if err != nil {
		return quoteBatchFailure(len(requests), errors.Join(errSDKNotDispatched, err))
	}
	op, cancel := context.WithTimeout(ctx, c.operationTimeout())
	defer cancel()
	if err := op.Err(); err != nil {
		return quoteBatchFailure(len(requests), errors.Join(errSDKNotDispatched, err))
	}
	// An observed call reuses the observation's dispatch trace, so the
	// not-dispatched classification below is unchanged.
	sent, observed, call := beginWashObservation(op)
	trace := observed
	if trace == nil {
		trace = &sdkDispatchTrace{}
		sent = context.WithValue(op, sdkDispatchContextKey{}, trace)
	}
	reply, err := c.sdk.BatchPlace(sent, input)
	finishWashObservation(sent, observed, call, err)
	if err != nil {
		if trace.entered.Load() && !trace.body.Load() {
			return quoteBatchFailure(len(requests), errors.Join(errSDKNotDispatched, err))
		}
		return quoteBatchFailure(len(requests), &outcomeFailure{cause: err})
	}
	return quoteBatchOutcomes(requests, reply)
}

func quoteBatchOutcomes(requests []gateway.QuoteRequest, reply *pb.BatchPlaceResponse) []gateway.QuoteOutcome {
	unknown := &outcomeFailure{cause: ErrInvalidSubmit}
	results := quoteBatchFailure(len(requests), unknown)
	rows := make([]*pb.BatchPlaceResult, len(requests))
	counts := make([]int, len(requests))
	for _, row := range reply.GetResults() {
		if row == nil || uint64(row.Index) >= uint64(len(requests)) {
			return results // Foreign envelope: no trustworthy complete mapping.
		}
		counts[row.Index]++
		rows[row.Index] = row
	}
	for i, row := range rows {
		if row == nil || counts[i] != 1 || row.ClientId != requests[i].ClientID || row.RequestId != "" {
			continue
		}
		if failure := row.GetError(); failure != nil {
			// An item error can follow effects. Preserve typed numeric codes,
			// without retaining an arbitrary upstream message or guessing finality.
			results[i].Err = &outcomeFailure{cause: &batchItemFailure{
				code:     codes.Code(failure.GrpcCode),
				business: failure.ErrorCode,
			}}
			continue
		}
		response := row.GetResponse()
		if response == nil || response.ClientId != requests[i].ClientID {
			continue
		}
		if response.Status == batchQuoteRejectedStatus {
			results[i] = gateway.QuoteOutcome{
				Result: submitResult(response),
				Err:    gateway.ErrQuoteRejected,
			}
			continue
		}
		if response.OrderId == 0 || response.ErrorCode != 0 || response.Error != "" {
			continue
		}
		switch response.Status {
		case native.StatusOpen, native.StatusPartial, native.StatusFilled, native.StatusCanceled, native.StatusPartCancel:
			results[i] = gateway.QuoteOutcome{Result: submitResult(response)}
		}
	}
	return results
}

var _ gateway.QuoteBatchClient = (*Client)(nil)
