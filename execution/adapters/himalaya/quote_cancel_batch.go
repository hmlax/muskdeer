package himalaya

import (
	"context"
	"errors"

	sdk "gitlab.com/himalaya/lukla-go"
	pb "gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc/codes"

	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

func quoteCancelBatchFailure(count int, err error) []error {
	results := make([]error, count)
	for i := range results {
		results[i] = err
	}
	return results
}

func quoteCancelBatchInput(requests []gateway.CancelRequest) (*pb.BatchCancelRequest, error) {
	if len(requests) == 0 || len(requests) > sdk.MaxBatchCancelOrders {
		return nil, ErrInvalidSubmit
	}
	first := requests[0].Scope
	input := &pb.BatchCancelRequest{
		UserId: first.UserID,
		FundId: first.FundID,
		Symbol: first.Symbol,
	}
	seen := make(map[uint64]bool, len(requests))
	for _, request := range requests {
		if request.Scope != first || seen[request.OrderID] {
			return nil, ErrInvalidSubmit
		}
		if _, _, err := cancelInput(request); err != nil {
			return nil, err
		}
		seen[request.OrderID] = true
		input.OrderIds = append(input.OrderIds, request.OrderID)
	}
	return input, nil
}

// CancelQuoteBatch sends explicit IDs once. An admitted upstream owner may
// continue after the caller deadline; neither the batch nor its items replay.
func (c *Client) CancelQuoteBatch(ctx context.Context, requests []gateway.CancelRequest) []error {
	if c == nil || c.sdk == nil || ctx == nil {
		return quoteCancelBatchFailure(len(requests), errors.Join(errSDKNotDispatched, ErrInvalidSubmit))
	}
	input, err := quoteCancelBatchInput(requests)
	if err != nil {
		return quoteCancelBatchFailure(len(requests), errors.Join(errSDKNotDispatched, err))
	}
	op, cancel := context.WithTimeout(ctx, c.operationTimeout())
	defer cancel()
	if err := op.Err(); err != nil {
		return quoteCancelBatchFailure(len(requests), errors.Join(errSDKNotDispatched, err))
	}
	sent, observed, call := beginWashObservation(op)
	trace := observed
	if trace == nil {
		trace = &sdkDispatchTrace{}
		sent = context.WithValue(op, sdkDispatchContextKey{}, trace)
	}
	reply, err := c.sdk.BatchCancel(sent, input)
	finishWashObservation(sent, observed, call, err)
	if err != nil {
		if trace.entered.Load() && !trace.body.Load() {
			return quoteCancelBatchFailure(len(requests), errors.Join(errSDKNotDispatched, err))
		}
		return quoteCancelBatchFailure(len(requests), &outcomeFailure{cause: err})
	}
	return quoteCancelBatchOutcomes(requests, reply)
}

func quoteCancelBatchOutcomes(requests []gateway.CancelRequest, reply *pb.BatchCancelResponse) []error {
	results := quoteCancelBatchFailure(len(requests), &outcomeFailure{cause: ErrInvalidSubmit})
	rows := make([]*pb.BatchCancelResult, len(requests))
	counts := make([]int, len(requests))
	for _, row := range reply.GetResults() {
		if row == nil || uint64(row.Index) >= uint64(len(requests)) {
			return results
		}
		rows[row.Index] = row
		counts[row.Index]++
	}
	for i, row := range rows {
		if row == nil || counts[i] != 1 || row.OrderId != requests[i].OrderID {
			continue
		}
		if failure := row.GetError(); failure != nil {
			results[i] = &outcomeFailure{cause: &batchItemFailure{
				code:     codes.Code(failure.GrpcCode),
				business: failure.ErrorCode,
			}}
			continue
		}
		response := row.GetResponse()
		if row.OutcomeUnknown || !response.GetSuccess() || response.GetErrorCode() != 0 || response.GetError() != "" {
			continue
		}
		results[i] = nil
	}
	return results
}

var _ gateway.QuoteCancelBatchClient = (*Client)(nil)
