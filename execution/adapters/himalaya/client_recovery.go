package himalaya

import (
	"context"

	pb "gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

const (
	historyLookupPageSize = 200
	historyLookupPages    = 10
)

// FindClientOrders returns positive native facts only. Missing history is never
// a rejection or cancellation proof. Correlation does not imply SDK deduplication;
// conflicting native identities for a requested client remain invalid.
func (c *Client) FindClientOrders(ctx context.Context, scope Scope, clients []string, basePrecision int32) ([]*commonv1.VenueOrder, error) {
	if c == nil || c.sdk == nil || ctx == nil || !validClientRecoveryScope(scope, basePrecision) || len(clients) == 0 || len(clients) > 256 {
		return nil, ErrInvalidSubmit
	}
	wanted := make(map[string]bool, len(clients))
	for _, client := range clients {
		if !validIdentity(client) || wanted[client] {
			return nil, ErrInvalidSubmit
		}
		wanted[client] = true
	}
	found := make(map[string]*commonv1.VenueOrder)
	op, cancel := context.WithTimeout(ctx, c.operationTimeout())
	defer cancel()
	var cursor *pb.OrderHistoryCursor
	for range historyLookupPages {
		response, err := c.sdk.Raw().ListOrders(op, &pb.ListOrdersRequest{
			UserId:  scope.UserID,
			FundId:  scope.FundID,
			Symbol:  scope.Symbol,
			History: true,
			Limit:   historyLookupPageSize,
			Before:  cursor,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range response.GetOrders() {
			if row.GetUserId() != scope.UserID || row.GetFundId() != scope.FundID || row.GetSymbol() != scope.Symbol {
				return nil, ErrInvalidSnapshot
			}
			if !wanted[row.ClientId] {
				continue
			}
			order, err := normalizeOrder(row, scope, -basePrecision)
			if err != nil || !native.Terminal(order.GetStatus()) {
				return nil, ErrInvalidSnapshot
			}
			if previous := found[row.ClientId]; previous != nil && !proto.Equal(previous, order) {
				return nil, ErrInvalidSnapshot
			}
			found[row.ClientId] = order
		}
		if response.GetNext() == nil {
			break
		}
		if response.Next.OrderId == 0 || cursor != nil && response.Next.OrderId >= cursor.OrderId {
			return nil, ErrInvalidSnapshot
		}
		cursor = response.Next
	}
	orders := make([]*commonv1.VenueOrder, 0, len(found))
	for _, client := range clients {
		if order := found[client]; order != nil {
			orders = append(orders, order)
		}
	}
	return orders, nil
}

func validClientRecoveryScope(scope Scope, precision int32) bool {
	return scope.UserID > 0 && scope.FundID > 0 && validSymbol(scope.Symbol) && precision >= 0 && precision <= 18
}
