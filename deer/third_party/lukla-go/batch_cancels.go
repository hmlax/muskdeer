package orderclient

import (
	"strings"

	"gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// MaxBatchCancelOrders is the server's per-RPC explicit cancellation limit.
const MaxBatchCancelOrders = 64

const (
	batchCancelInvalidScope  = "batch cancel requires a positive user_id and nonnegative fund_id"
	batchCancelInvalidSize   = "batch cancel must contain 1..64 order IDs"
	batchCancelInvalidSymbol = "invalid batch cancel symbol"
	batchCancelInvalidIDs    = "batch cancel order IDs must be distinct and nonzero"
)

// BatchCancelInput identifies explicit orders in one user's fund and symbol.
// FundID zero selects the user's default fund. OrderIDs must contain 1..64
// distinct, nonzero IDs; an empty list never means cancel all orders.
type BatchCancelInput struct {
	UserID   int64
	FundID   int64
	Symbol   string
	OrderIDs []uint64
}

// Proto copies the IDs so subsequent changes to the input slice do not change
// the constructed request. It does not normalize the symbol or rewrite IDs.
func (in BatchCancelInput) Proto() *pb.BatchCancelRequest {
	return &pb.BatchCancelRequest{
		UserId:   in.UserID,
		FundId:   in.FundID,
		Symbol:   in.Symbol,
		OrderIds: append([]uint64(nil), in.OrderIDs...),
	}
}

func validateBatchCancel(req *pb.BatchCancelRequest) error {
	if req.GetUserId() <= 0 || req.GetFundId() < 0 {
		return status.Error(codes.InvalidArgument, batchCancelInvalidScope)
	}
	if len(req.GetOrderIds()) == 0 || len(req.GetOrderIds()) > MaxBatchCancelOrders {
		return status.Error(codes.InvalidArgument, batchCancelInvalidSize)
	}
	symbol := strings.TrimSpace(req.GetSymbol())
	if symbol == "" || len(symbol) > 64 || strings.ContainsRune(symbol, '\x00') {
		return status.Error(codes.InvalidArgument, batchCancelInvalidSymbol)
	}
	ids := make(map[uint64]struct{}, len(req.GetOrderIds()))
	for _, id := range req.GetOrderIds() {
		if _, duplicate := ids[id]; id == 0 || duplicate {
			return status.Error(codes.InvalidArgument, batchCancelInvalidIDs)
		}
		ids[id] = struct{}{}
	}
	return nil
}
