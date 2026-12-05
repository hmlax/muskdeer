package orderclient

import (
	"gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// MaxBatchPlaceOrders is the server's per-RPC batch limit.
const MaxBatchPlaceOrders = 64

const batchLimitOrdersOnly = "batch supports only LIMIT and POST_ONLY limit orders"

func validateBatchOrderKinds(req *pb.BatchPlaceRequest) error {
	for index, order := range req.GetOrders() {
		switch order.GetOrderKind() {
		case pb.OrderKind_ORDER_KIND_LIMIT, pb.OrderKind_ORDER_KIND_POST_ONLY:
		default:
			return status.Errorf(codes.InvalidArgument, "%s (index %d)", batchLimitOrdersOnly, index)
		}
	}
	return nil
}

// BatchPlaceInput shares scope and direction across all orders. ReduceOnly
// selects explicit reductions of PositionID; otherwise ordinary open rules apply.
type BatchPlaceInput struct {
	UserID       int64
	FundID       int64
	Symbol       string
	Side         pb.Side
	ReduceOnly   bool
	Leverage     int32
	PositionType pb.PositionType
	PositionID   string
	MarginRate   *string
	Orders       []BatchPlaceOrderInput
}

// BatchPlaceOrderInput accepts LIMIT or POST_ONLY; decimal strings stay exact.
type BatchPlaceOrderInput struct {
	OrderKind   pb.OrderKind
	Price       string
	Quantity    string
	TimeInForce pb.TimeInForce
	GtdExpiry   uint64
	ClientID    string
	RequestID   string
	ExtraType   pb.OrderExtraType
}

// Proto constructs the canonical batch without generating or rewriting identities.
func (in BatchPlaceInput) Proto() *pb.BatchPlaceRequest {
	orders := make([]*pb.BatchPlaceOrder, 0, len(in.Orders))
	for _, order := range in.Orders {
		orders = append(orders, &pb.BatchPlaceOrder{
			OrderKind:   order.OrderKind,
			Price:       order.Price,
			Quantity:    order.Quantity,
			TimeInForce: order.TimeInForce,
			GtdExpiry:   order.GtdExpiry,
			ClientId:    order.ClientID,
			RequestId:   order.RequestID,
			ExtraType:   order.ExtraType,
		})
	}
	return &pb.BatchPlaceRequest{
		UserId:       in.UserID,
		FundId:       in.FundID,
		Symbol:       in.Symbol,
		Side:         in.Side,
		ReduceOnly:   in.ReduceOnly,
		Leverage:     in.Leverage,
		PositionType: in.PositionType,
		PositionId:   in.PositionID,
		MarginRate:   in.MarginRate,
		Orders:       orders,
	}
}
