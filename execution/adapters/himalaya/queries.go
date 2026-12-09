package himalaya

import (
	"context"
	"math"
	"time"

	pb "gitlab.com/himalaya/lukla-go/pb"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// FindKnown seeks the native unique ID in durable terminal history. The SDK's
// cursor is an exclusive order-ID boundary; no client-ID uniqueness is assumed.
// A missing row leaves the outcome unknown and cannot release a reservation.
func (c *Client) FindKnown(ctx context.Context, scope Scope, id uint64, basePrecision int32) (*commonv1.VenueOrder, error) {
	if c == nil || c.sdk == nil || ctx == nil || id == 0 || id == math.MaxUint64 || basePrecision < 0 || basePrecision > 18 ||
		scope.UserID <= 0 || scope.FundID <= 0 || !validSymbol(scope.Symbol) {
		return nil, ErrInvalidSubmit
	}
	op, cancel := context.WithTimeout(ctx, c.operationTimeout())
	defer cancel()
	response, err := c.sdk.Raw().ListOrders(op, &pb.ListOrdersRequest{
		UserId:  scope.UserID,
		FundId:  scope.FundID,
		Symbol:  scope.Symbol,
		History: true,
		Limit:   1,
		Before:  &pb.OrderHistoryCursor{OrderId: id + 1},
	})
	if err != nil {
		return nil, err
	}
	if len(response.Orders) != 1 || response.Orders[0].OrderId != id {
		return nil, domain.ErrOutcomeUnknown
	}
	return normalizeOrder(response.Orders[0], scope, -basePrecision)
}

// SDKSnapshot retains the SDK's typed responses. Its separate upstream queries
// are observations, not an atomic exchange snapshot or reconciliation proof.
type SDKSnapshot struct {
	Account   *pb.GetAccountResponse
	Market    *pb.GetMarketResponse
	Positions []*pb.PositionRow
	Orders    []*pb.OrderRow
	StartedAt time.Time
	ReadAt    time.Time
}

// Ping checks the existing SDK endpoint with the configured bounded deadline.
func (c *Client) Ping(ctx context.Context) error {
	if c == nil || c.sdk == nil || ctx == nil {
		return ErrInvalidConfig
	}
	op, cancel := context.WithTimeout(ctx, c.operationTimeout())
	defer cancel()
	_, err := c.sdk.Ping(op)
	return err
}

// Read queries the supplied SDK only and verifies every returned fund identity.
func (c *Client) readSDK(ctx context.Context, scope Scope) (*SDKSnapshot, error) {
	if c == nil || c.sdk == nil || ctx == nil || scope.UserID <= 0 || scope.FundID <= 0 || !validSymbol(scope.Symbol) {
		return nil, ErrInvalidConfig
	}
	op, cancel := context.WithTimeout(ctx, c.operationTimeout())
	defer cancel()
	started := time.Now()
	market, reused := c.cachedMarket(scope.Symbol)
	var fund *pb.GetFundSnapshotResponse
	// One upstream call captures balances, active orders and positions under a
	// single fund admission and snapshot, so orders and positions come from
	// the same moment. Market rules are independent and share the deadline;
	// either failure cancels and joins the other.
	group, reads := errgroup.WithContext(op)
	if !reused {
		group.Go(func() error {
			requested := c.now()
			var err error
			if market, err = c.sdk.Raw().GetMarket(reads, &pb.GetMarketRequest{Symbol: scope.Symbol}); err == nil {
				c.rememberMarket(scope.Symbol, market, requested)
			}
			return err
		})
	}
	group.Go(func() error {
		var err error
		fund, err = c.sdk.GetFundSnapshotForFund(reads, scope.UserID, scope.FundID)
		return err
	})
	if err := group.Wait(); err != nil {
		return nil, err
	}
	account := fund.GetAccount()
	if market.GetMarket().GetSymbol() != scope.Symbol || account.GetUserId() != scope.UserID || account.GetFundId() != scope.FundID {
		return nil, ErrInvalidSnapshot
	}
	for _, position := range fund.GetPositions() {
		if position.GetUserId() != scope.UserID || position.GetFundId() != scope.FundID {
			return nil, ErrInvalidSnapshot
		}
	}
	for _, order := range fund.GetOrders() {
		if order.GetUserId() != scope.UserID || order.GetFundId() != scope.FundID || order.GetSymbol() != scope.Symbol {
			return nil, ErrInvalidSnapshot
		}
	}
	return &SDKSnapshot{
		Account:   account,
		Market:    market,
		Positions: fund.GetPositions(),
		Orders:    fund.GetOrders(),
		StartedAt: started,
		ReadAt:    time.Now(),
	}, nil
}

// Read returns normalized business values without exposing upstream SDK messages.
func (c *Client) Read(ctx context.Context, scope Scope) (*gateway.Observation, error) {
	raw, err := c.readSDK(ctx, scope)
	if err != nil {
		return nil, err
	}
	snapshot, err := Normalize(raw, scope)
	if err != nil {
		return nil, err
	}
	return &gateway.Observation{
		Snapshot:      snapshot,
		BasePrecision: int32(raw.Market.Market.EffectiveBasePrecision),
	}, nil
}

// ReadQuoteMarket returns the symbol's normalized rules, health and mark price
// without reading the fund. The direct maker reads these every round while it
// carries its account view from receipts instead of reading the account. It
// shares Read's one-second reuse of a healthy answer and refuses what Read
// refuses: an unhealthy, halted or untranslatable market.
func (c *Client) ReadQuoteMarket(ctx context.Context, scope Scope) (*commonv1.VenueMarket, error) {
	if c == nil || c.sdk == nil || ctx == nil || scope.UserID <= 0 || scope.FundID <= 0 || !validSymbol(scope.Symbol) {
		return nil, ErrInvalidConfig
	}
	market, reused := c.cachedMarket(scope.Symbol)
	if !reused {
		op, cancel := context.WithTimeout(ctx, c.operationTimeout())
		defer cancel()
		requested := c.now()
		var err error
		if market, err = c.sdk.Raw().GetMarket(op, &pb.GetMarketRequest{Symbol: scope.Symbol}); err != nil {
			return nil, err
		}
		c.rememberMarket(scope.Symbol, market, requested)
	}
	if err := checkNativeMarket(market, scope.Symbol); err != nil {
		return nil, err
	}
	return normalizeMarket(market), nil
}

// ReadOrders supports controlled cancellation even when mark-price health is invalid.
func (c *Client) ReadOrders(ctx context.Context, scope Scope) ([]*commonv1.VenueOrder, error) {
	if c == nil || c.sdk == nil || ctx == nil || scope.UserID <= 0 || scope.FundID <= 0 || !validSymbol(scope.Symbol) {
		return nil, ErrInvalidConfig
	}
	op, cancel := context.WithTimeout(ctx, c.operationTimeout())
	defer cancel()
	// Cancellation needs order identity and quantity scales, not a trading
	// balance/position snapshot. A failed risk read must not block this query.
	market, err := c.sdk.Raw().GetMarket(op, &pb.GetMarketRequest{Symbol: scope.Symbol})
	if err != nil {
		return nil, err
	}
	precision := market.GetMarket().GetEffectiveBasePrecision()
	if market.GetMarket().GetSymbol() != scope.Symbol || precision < 0 || precision > 18 {
		return nil, ErrInvalidSnapshot
	}
	response, err := c.sdk.ListOrdersForFund(op, scope.UserID, scope.FundID, "")
	if err != nil {
		return nil, err
	}
	orders := make([]*commonv1.VenueOrder, 0, len(response.GetOrders()))
	for _, row := range response.GetOrders() {
		order, err := normalizeOrder(row, scope, -int32(precision))
		if err != nil {
			return nil, err
		}
		orders = append(orders, order)
	}
	return orders, nil
}

// marketReuse bounds how long one healthy GetMarket answer (rules, health and
// mark price) serves later observations of the same symbol. The fund state
// (balance, orders, positions) is still read on every observation.
const marketReuse = time.Second

type marketRead struct {
	response  *pb.GetMarketResponse
	requested time.Time
}

func (c *Client) cachedMarket(symbol string) (*pb.GetMarketResponse, bool) {
	value, ok := c.markets.Load(symbol)
	if !ok {
		return nil, false
	}
	read := value.(*marketRead)
	if age := c.now().Sub(read.requested); age < 0 || age >= marketReuse {
		return nil, false
	}
	return proto.CloneOf(read.response), true
}

func (c *Client) now() time.Time {
	if c.marketNow == nil {
		return time.Now()
	}
	return c.marketNow()
}

// Only a healthy answer for the requested symbol is reused; an unhealthy or
// mismatched market is read again on the next observation.
func (c *Client) rememberMarket(symbol string, response *pb.GetMarketResponse, requested time.Time) {
	if response.GetMarket().GetSymbol() != symbol || !response.GetHealth().GetOk() {
		c.markets.Delete(symbol)
		return
	}
	c.markets.Store(symbol, &marketRead{response: proto.CloneOf(response), requested: requested})
}
