package venue

import (
	"context"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// receiptViewMinimumValidity is how much of the round's own account
// observation must remain for receipts to stand in for the re-read: one cancel
// call plus a same-round refill's minimumLiveSDKWindow. A slower round
// re-reads as before, so neither retirement nor its refill loses a valid
// observation. A round that carries its view across rounds (the direct maker,
// see quote_view.go) has no such window.
const receiptViewMinimumValidity = time.Second

// retirementSnapshot returns the venue view that retirement counts against
// once this round has placed, and whether it re-read the account for it.
func (r *Runtime) retirementSnapshot(ctx context.Context, cycle *quoteCycle) (*common.VenueSnapshot, bool, error) {
	if r.directMaker() {
		if view, ok := placedQuoteSnapshot(cycle); ok {
			return view, false, nil
		}
	}
	snapshot, err := r.refresh(ctx, cycle.profile, cycle.lease, cycle.authority.Book)
	return snapshot, true, err
}

// placedQuoteSnapshot is the round's view plus the placements it has not yet
// absorbed (a slice's), when every receipt shows its order resting unchanged: open,
// nothing executed, the request's own client ID and a new order ID. The
// placements' margin comes off the observed available balance, never below
// zero; positions and the observation times stay the round's own. Fills of
// older orders since the observation stay unseen until the account is read.
func placedQuoteSnapshot(cycle *quoteCycle) (*common.VenueSnapshot, bool) {
	observed := cycle.snapshot
	if len(cycle.placed) == 0 || len(cycle.placed) != int(cycle.result.GetPlaced()-cycle.viewPlaced) || observed.GetMarket() == nil ||
		!cycle.viewUntimed && time.Until(time.UnixMilli(observed.GetValidUntilMs())) < receiptViewMinimumValidity {
		return nil, false
	}
	available, e1 := domain.ParseLedgerDecimal(observed.GetAvailable(), false, true)
	fee, e2 := domain.ParseLedgerDecimal(observed.GetMarket().GetWorstFeeRate(), false, true)
	if e1 != nil || e2 != nil {
		return nil, false
	}
	view := proto.CloneOf(observed)
	known := make(map[string]bool, len(view.Orders)+len(cycle.placed))
	for _, order := range view.Orders {
		known[order.OrderId] = true
	}
	notional := decimal.Zero
	for _, placed := range cycle.placed {
		request, receipt := placed.request, placed.receipt
		id := strconv.FormatUint(receipt.GetOrderID(), 10)
		if receipt.GetOrderID() == 0 || receipt.ClientID != request.ClientID || receipt.Status != native.StatusOpen || receipt.Executed ||
			request.Leverage != cycle.profile.GetLeverage() || known[id] {
			return nil, false
		}
		known[id] = true
		view.Orders = append(view.Orders, &common.VenueOrder{
			OrderId:          id,
			ClientId:         receipt.ClientID,
			Side:             string(request.Side),
			Price:            request.Price.String(),
			Quantity:         request.Quantity.String(),
			ExecutedQuantity: "0",
			Status:           native.StatusOpen,
		})
		notional = notional.Add(request.Price.Mul(request.Quantity))
	}
	cost, ok := domain.QuoteMarginCost(notional, cycle.profile.GetLeverage(), fee)
	if !ok {
		return nil, false
	}
	view.Available = decimal.Max(decimal.Zero, available.Sub(cost)).String()
	return view, true
}
