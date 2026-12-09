package venue

import (
	"context"
	"time"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	execution "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// The direct maker carries its account view across rounds instead of reading
// the account every round: its accounts are well funded, and the read was most
// of an otherwise empty round. The single fund writer reads the account only
// when it has no usable view: at start, after a round that failed or ran
// protection, after any write outside its rounds, after anything a receipt
// cannot account for, when the account policy changed, and when the carried
// balance no longer covers twice the round's ladder margin.
//
// Between reads a round starts from the previous round's view: placements
// whose receipts show them resting unchanged are added with their margin
// taken from the available balance, acknowledged cancellations are removed,
// and the balance never grows back. Positions stay as read, so a fill of a
// resting order by someone else stays unseen until the next read, which the
// failed cancellation of that order forces. The view's age bounds no send;
// the source book's window still does. Market rules, health and mark price
// are read every round, sharing the adapter's one-second reuse.

// quoteView is what one round leaves for the next. epoch is the writes-outside
// count the round started under; any later outside write makes it unusable.
type quoteView struct {
	snapshot *common.VenueSnapshot
	profile  *common.VenueProfilePolicy
	epoch    uint64
}

// quoteViewMarginCover is how many times the round's whole target ladder
// margin a carried balance must still hold. Below it the round reads the
// account: the carried balance only shrinks, and a margin refusal on it would
// stop placements that the real balance allows.
const quoteViewMarginCover = 2

// quoteRoundView is the account view a direct maker round starts from.
type quoteRoundView struct {
	snapshot *common.VenueSnapshot
	// carried reports a view kept by the previous round rather than read now.
	carried bool
	// epoch is the writes-outside count the round started under.
	epoch uint64
}

// roundSnapshot is the account view a round starts from: the direct maker's
// kept view when it can, otherwise an account read.
func (r *Runtime) roundSnapshot(ctx context.Context, profile *common.VenueProfilePolicy, lease domain.LeaseToken, plan *execution.QuotePlan, book *common.VenueBook) (quoteRoundView, error) {
	if r.directMaker() {
		return r.quoteRoundSnapshot(ctx, profile, lease, plan, book)
	}
	snapshot, err := r.refresh(ctx, profile, lease, book)
	return quoteRoundView{snapshot: snapshot}, err
}

// quoteRoundSnapshot takes the kept view, so a round that fails leaves none,
// and starts from it when it is still usable; otherwise it reads the account.
func (r *Runtime) quoteRoundSnapshot(ctx context.Context, profile *common.VenueProfilePolicy, lease domain.LeaseToken, plan *execution.QuotePlan, book *common.VenueBook) (quoteRoundView, error) {
	epoch := r.quoteViewEpoch.Load()
	held := r.quoteView.Swap(nil)
	if held != nil && held.epoch == epoch && proto.Equal(held.profile, profile) {
		if client, ok := r.client.Load().Client.(gateway.QuoteMarketClient); ok {
			snapshot, err := r.carryQuoteView(ctx, client, profile, held)
			if err != nil {
				return quoteRoundView{}, err
			}
			if quoteViewCovers(snapshot, plan, profile.Leverage) {
				r.noteQuoteObservation(time.Now().UnixMilli())
				return quoteRoundView{snapshot: snapshot, carried: true, epoch: epoch}, nil
			}
		}
	}
	snapshot, err := r.refresh(ctx, profile, lease, book)
	return quoteRoundView{snapshot: snapshot, epoch: epoch}, err
}

// carryQuoteView copies the kept view with the symbol's current market. Like
// the account read it replaces, it returns the round's preparation slot.
func (r *Runtime) carryQuoteView(ctx context.Context, client gateway.QuoteMarketClient, profile *common.VenueProfilePolicy, held *quoteView) (*common.VenueSnapshot, error) {
	defer releaseQuotePreparation(ctx)
	market, err := client.ReadQuoteMarket(ctx, Scope{UserID: profile.UserId, FundID: profile.FundId, Symbol: profile.Symbol})
	if err != nil {
		return nil, err
	}
	if market.GetPriceTick() != profile.PriceTick || market.GetQuantityStep() != profile.QuantityStep || profile.Leverage > market.GetMaximumLeverage() {
		return nil, native.ErrInvalid
	}
	snapshot := proto.CloneOf(held.snapshot)
	snapshot.Market = market
	return snapshot, nil
}

// quoteViewCovers reports whether the view's available balance holds
// quoteViewMarginCover times the margin of every target in the plan.
func quoteViewCovers(view *common.VenueSnapshot, plan *execution.QuotePlan, leverage uint32) bool {
	available, e1 := domain.ParseLedgerDecimal(view.GetAvailable(), false, true)
	fee, e2 := domain.ParseLedgerDecimal(view.GetMarket().GetWorstFeeRate(), false, true)
	if e1 != nil || e2 != nil {
		return false
	}
	notional := decimal.Zero
	for _, target := range plan.GetTargets() {
		price, e1 := native.Value(target.GetPrice(), false, false)
		quantity, e2 := native.Value(target.GetQuantity(), false, false)
		if e1 != nil || e2 != nil {
			return false
		}
		notional = notional.Add(price.Mul(quantity))
	}
	cost, ok := domain.QuoteMarginCost(notional, leverage, fee)
	return ok && available.GreaterThanOrEqual(cost.Mul(decimal.NewFromInt(quoteViewMarginCover)))
}

// keepQuoteView leaves a cleanly finished round's view for the next round:
// its view plus the placements it has not absorbed, less every cancellation
// it had acknowledged since its last account read. It keeps nothing when a
// placement's receipt does not show it resting unchanged, when a cancellation
// it counted is not accounted for, when the balance refused a placement, or
// while any cancellation outcome is still unconfirmed.
func (r *Runtime) keepQuoteView(cycle *quoteCycle) {
	if !r.directMaker() || cycle.marginShort || cycle.result.GetCancelled()-cycle.viewCancelled != uint32(len(cycle.cancelled)) {
		return
	}
	view := cycle.snapshot
	if cycle.result.GetPlaced() > cycle.viewPlaced {
		placed, ok := placedQuoteSnapshot(cycle)
		if !ok {
			return
		}
		view = placed
	}
	view = withoutOrders(view, cycle.cancelled)
	// An acknowledged cancellation is gone from the view; its depth hint
	// would otherwise wait for a read that may not come.
	for _, order := range cycle.cancelled {
		r.quoteCancellations.Delete(order.OrderId)
	}
	unconfirmed := false
	r.quoteCancellations.Range(func(any, any) bool {
		unconfirmed = true
		return false
	})
	if unconfirmed {
		return
	}
	r.quoteView.Store(&quoteView{snapshot: view, profile: proto.CloneOf(cycle.profile), epoch: cycle.viewEpoch})
}

// dropQuoteView makes any kept view unusable. Every write outside the maker's
// rounds (protection, a stop's cleanup, a console cancel) calls it first.
func (r *Runtime) dropQuoteView() {
	r.quoteViewEpoch.Add(1)
	r.quoteView.Store(nil)
}

// noteQuoteObservation records that the writer observed the account as of
// startedAtMs, for admission's check that the writer is observing.
func (r *Runtime) noteQuoteObservation(startedAtMs int64) {
	for seen := r.lastObservation.Load(); startedAtMs > seen; seen = r.lastObservation.Load() {
		if r.lastObservation.CompareAndSwap(seen, startedAtMs) {
			return
		}
	}
}

// sendUntilMs is when this round's observations stop authorizing sends: the
// source book's window and, unless the round carries its account view across
// rounds, the account observation's own.
func (cycle *quoteCycle) sendUntilMs() int64 {
	until := cycle.authority.Book.GetValidUntilMs()
	if !cycle.viewUntimed {
		until = min(until, cycle.snapshot.GetValidUntilMs())
	}
	return until
}
