package venue

import (
	"strings"

	"github.com/shopspring/decimal"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

type quoteRetention struct {
	orders  map[string]bool
	targets map[string]bool
	pending bool
}

// quoteSizeRefreshesPerSide bounds, per side and round, how many resting
// direct maker orders are replaced only because the target's size at their
// price changed. The source's sizes change on nearly every update; replacing
// each of them moved the whole ladder at once instead of the levels whose
// price changed.
const quoteSizeRefreshesPerSide = 2

// retainQuoteOrders keeps the configured rolling fraction, replacing a
// resting order whose size differs from the target like any obsolete level.
func retainQuoteOrders(profile *commonv1.VenueProfilePolicy, snapshot *commonv1.VenueSnapshot, wanted map[string]*SubmitRequest, cutover bool, replacement decimal.Decimal) (*quoteRetention, error) {
	return retainQuotes(profile, snapshot, wanted, cutover, replacement, -1)
}

// retainMakerQuotes is the direct maker's retention: every moved level is
// replaced in full, while an order at a price the target still wants stays
// when only its size differs. At most refreshes of those per side, nearest the
// best price first, are released to be replaced at the new size. A round
// chooses its refreshes before placing and passes zero afterwards, so a level
// that nothing replaced is never released.
func retainMakerQuotes(profile *commonv1.VenueProfilePolicy, snapshot *commonv1.VenueSnapshot, wanted map[string]*SubmitRequest, refreshes int) (*quoteRetention, error) {
	return retainQuotes(profile, snapshot, wanted, true, fullReplacementFraction, max(0, refreshes))
}

// retainCycleQuotes retains for this round's mode: the direct maker with the
// given size refreshes, any other round with its rolling fraction.
func (r *Runtime) retainCycleQuotes(cycle *quoteCycle, snapshot *commonv1.VenueSnapshot, wanted map[string]*SubmitRequest, refreshes int) (*quoteRetention, error) {
	if cycle.fullReplacement && r.directMaker() {
		return retainMakerQuotes(cycle.profile, snapshot, wanted, refreshes)
	}
	return retainQuoteOrders(cycle.profile, snapshot, wanted, true, r.cycleReplacementFraction(cycle))
}

// retainQuotes treats refreshes < 0 as no size-only limit.
func retainQuotes(profile *commonv1.VenueProfilePolicy, snapshot *commonv1.VenueSnapshot, wanted map[string]*SubmitRequest, cutover bool, replacement decimal.Decimal, refreshes int) (*quoteRetention, error) {
	retained := &quoteRetention{
		orders:  make(map[string]bool),
		targets: make(map[string]bool),
	}
	for _, order := range snapshot.Orders {
		if !native.Active(order.Status) {
			continue
		}
		if profile.StrategyInstanceId != 0 && !strings.HasPrefix(order.ClientId, native.InstanceClientPrefix(profile)) && strings.HasPrefix(order.ClientId, native.ClientPrefix+profile.Symbol+"_") {
			continue // Other instances remain in risk and crossing checks, never cancellation.
		}
		legacy := strings.HasPrefix(order.ClientId, native.LegacyPrefix+profile.Symbol+"_")
		if legacy && cutover || !legacy && !strings.HasPrefix(order.ClientId, native.InstanceClientPrefix(profile)) {
			return nil, native.ErrInvalid
		}
		key, quantity, err := orderKey(order)
		if err != nil {
			return nil, err
		}
		if target := wanted[key]; !legacy && target != nil && !retained.targets[key] && quantity.Equal(target.Quantity) {
			retained.orders[order.OrderId], retained.targets[key] = true, true
		}
	}
	if err := retainBridgeOrders(profile, snapshot, wanted, retained, refreshes >= 0); err != nil {
		return nil, err
	}
	if err := retainRollingOrders(profile, snapshot, wanted, retained, replacement, refreshes); err != nil {
		return nil, err
	}
	occupied := make(map[string]bool)
	for _, order := range snapshot.Orders {
		if !retained.orders[order.OrderId] {
			continue
		}
		key, quantity, err := orderKey(order)
		if err != nil {
			return nil, err
		}
		target := wanted[key]
		if occupied[key] || target == nil || !quantity.Equal(target.Quantity) {
			retained.pending = true
		}
		occupied[key] = true
		if target != nil {
			retained.targets[key] = true
		}
	}
	return retained, nil
}

// Keep one existing, non-crossing quote on a missing side until a replacement
// exists. Its original reservation remains held throughout cancellation proof.
// With sized, a safe own order at a price the target still wants already keeps
// the side quoted: it stays unless chosen as a size refresh, and the depth
// floor holds it until its replacement rests. A bridge there would pin the
// best level and keep it from ever taking the new size.
func retainBridgeOrders(profile *commonv1.VenueProfilePolicy, snapshot *commonv1.VenueSnapshot, wanted map[string]*SubmitRequest, retained *quoteRetention, sized bool) error {
	limit, err := native.Value(profile.MaximumOrderNotional, false, false)
	if err != nil {
		return err
	}
	best := make(map[domain.Side]decimal.Decimal)
	for _, target := range wanted {
		previous := best[target.Side]
		if previous.IsZero() || target.Side == domain.SideBuy && target.Price.GreaterThan(previous) || target.Side == domain.SideSell && target.Price.LessThan(previous) {
			best[target.Side] = target.Price
		}
	}
	fresh := make(map[domain.Side]bool)
	for _, order := range snapshot.Orders {
		if retained.orders[order.OrderId] {
			fresh[domain.Side(order.Side)] = true
			continue
		}
		if !sized || !native.Active(order.Status) || !strings.HasPrefix(order.ClientId, native.InstanceClientPrefix(profile)) {
			continue
		}
		if key, _, err := orderKey(order); err == nil && wanted[key] != nil {
			if _, safe := bridgePrice(order, best, limit); safe {
				fresh[domain.Side(order.Side)] = true
			}
		}
	}
	bridges := make(map[domain.Side]*commonv1.VenueOrder)
	for _, order := range snapshot.Orders {
		side := domain.Side(order.Side)
		if fresh[side] || best[side].IsZero() || !native.Active(order.Status) || !strings.HasPrefix(order.ClientId, native.InstanceClientPrefix(profile)) {
			continue
		}
		price, ok := bridgePrice(order, best, limit)
		if !ok {
			continue
		}
		if previous := bridges[side]; previous != nil {
			oldPrice, _ := native.Value(previous.Price, false, false)
			if side == domain.SideBuy && !price.GreaterThan(oldPrice) || side == domain.SideSell && !price.LessThan(oldPrice) {
				continue
			}
		}
		bridges[side] = order
	}
	for _, order := range bridges {
		retained.orders[order.OrderId] = true
	}
	return nil
}

func bridgePrice(order *commonv1.VenueOrder, best map[domain.Side]decimal.Decimal, limit decimal.Decimal) (decimal.Decimal, bool) {
	price, e1 := native.Value(order.Price, false, false)
	_, quantity, e2 := orderKey(order)
	if e1 != nil || e2 != nil || !quantity.IsPositive() || price.Mul(quantity).GreaterThan(limit) {
		return decimal.Zero, false
	}
	switch domain.Side(order.Side) {
	case domain.SideBuy:
		return price, !best[domain.SideSell].IsZero() && price.LessThan(best[domain.SideSell])
	case domain.SideSell:
		return price, !best[domain.SideBuy].IsZero() && price.GreaterThan(best[domain.SideBuy])
	default:
		return decimal.Zero, false
	}
}

func quoteSubmissionOrder(targets []*commonv1.VenueTarget) []*commonv1.VenueTarget {
	buys := make([]*commonv1.VenueTarget, 0, len(targets))
	sells := make([]*commonv1.VenueTarget, 0, len(targets))
	for _, target := range targets {
		if target.Side == string(domain.SideBuy) {
			buys = append(buys, target)
		} else {
			sells = append(sells, target)
		}
	}
	ordered := make([]*commonv1.VenueTarget, 0, len(targets))
	for i := 0; i < max(len(buys), len(sells)); i++ {
		if i < len(buys) {
			ordered = append(ordered, buys[i])
		}
		if i < len(sells) {
			ordered = append(ordered, sells[i])
		}
	}
	return ordered
}

// Only this instance's quotes, plus explicitly unfinished legacy cutover, may
// be cancelled. Other instances continue to count toward the shared fund risk.
func ownsCancellation(profile *commonv1.VenueProfilePolicy, clientID string, cutover bool) bool {
	return strings.HasPrefix(clientID, native.InstanceClientPrefix(profile)) || !cutover && strings.HasPrefix(clientID, native.LegacyPrefix+profile.Symbol+"_")
}
