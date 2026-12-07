package venue

import (
	"errors"
	"strconv"
	"testing"

	"github.com/shopspring/decimal"

	commonmodelv1 "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	executionvenuev1 "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// Only a margin shortage marks the refusal as one that retiring stale quotes
// can cure. Every other refusal stays a plain risk-limit refusal.
func TestLiveBudgetMarksOnlyMarginShortageAsMarginRefusal(t *testing.T) {
	t.Parallel()
	budget := func(available string, leverage uint32) *commonmodelv1.TradingAccountPolicy {
		return &commonmodelv1.TradingAccountPolicy{
			AvailableQuote:       available,
			MaximumOrderNotional: "100",
			WorstFeeRate:         "0.001",
			Leverage:             leverage,
		}
	}
	request := SubmitRequest{Price: decimal.RequireFromString("100"), Quantity: decimal.RequireFromString("0.1"), Leverage: 10}
	// 10 notional at 10x costs 1 margin plus 0.01 worst-case fee.
	if err := checkLiveBudget(budget("1.01", 10), request, request.Price.Mul(request.Quantity)); err != nil {
		t.Fatalf("exact margin cover refused: %v", err)
	}
	err := checkLiveBudget(budget("1.009", 10), request, request.Price.Mul(request.Quantity))
	if !errors.Is(err, errQuoteMargin) || !errors.Is(err, ErrRiskLimit) || safeReason(err) != "RISK_LIMIT" {
		t.Fatalf("margin shortage err=%v reason=%q, want a margin refusal still reported as RISK_LIMIT", err, safeReason(err))
	}
	for name, check := range map[string]func() error{
		"per-order limit": func() error {
			large := request
			large.Quantity = decimal.RequireFromString("2")
			return checkLiveBudget(budget("1000", 10), large, large.Price.Mul(large.Quantity))
		},
		"leverage mismatch": func() error {
			return checkLiveBudget(budget("1000", 5), request, request.Price.Mul(request.Quantity))
		},
		"zero leverage": func() error {
			zero := request
			zero.Leverage = 0
			return checkLiveBudget(budget("1000", 0), zero, zero.Price.Mul(zero.Quantity))
		},
		"unreadable balance": func() error {
			return checkLiveBudget(budget("-1", 10), request, request.Price.Mul(request.Quantity))
		},
	} {
		if err := check(); !errors.Is(err, ErrRiskLimit) || errors.Is(err, errQuoteMargin) {
			t.Fatalf("%s err=%v, want a plain risk-limit refusal", name, err)
		}
	}
}

// staleLadderCycle is a full-replacement cycle whose whole visible ladder sits
// far from the targets: every own order is stale but safe.
func staleLadderCycle() *quoteCycle {
	cycle := fullQuoteTouchCycle(20)
	cycle.fullReplacement = true
	cycle.result = &executionvenuev1.QuoteResult{}
	for _, order := range cycle.snapshot.Orders {
		price := decimal.RequireFromString(order.Price)
		if order.Side == string(domain.SideBuy) {
			order.Price = price.Sub(decimal.NewFromInt(4)).String()
		} else {
			order.Price = price.Add(decimal.NewFromInt(4)).String()
		}
	}
	return cycle
}

// On dw a maker whose margin held only one ladder stopped both placing and
// cancelling: the replacement was refused and the old ladder was the depth
// floor. A margin-refused round that placed nothing now retires stale orders
// farthest from the touch first, keeping half of each side's levels visible.
func TestMarginRefusedRoundRetiresFarthestStaleOrdersDownToHalfDepth(t *testing.T) {
	t.Parallel()
	cycle := staleLadderCycle()
	wanted := fullReplacementWanted(cycle)
	retained, err := retainQuoteOrders(cycle.profile, cycle.snapshot, wanted, true, fullReplacementFraction)
	if err != nil {
		t.Fatal(err)
	}
	cycle.retained = retained
	if retiring := depthRetirements(cycle, wanted, fullReplacementFraction); len(retiring) != 0 {
		t.Fatalf("without a margin refusal the old ladder is the depth floor, retired %d", len(retiring))
	}

	cycle.marginShort = true
	retiring := depthRetirements(cycle, wanted, fullReplacementFraction)
	if len(retiring) != 20 {
		t.Fatalf("retired %d stale orders, want 10 per side", len(retiring))
	}
	gone := make(map[string]bool)
	for _, order := range retiring {
		if wanted[order.Side+"/"+order.Price] != nil {
			t.Fatalf("retired a current target level %s/%s", order.Side, order.Price)
		}
		gone[order.OrderId] = true
	}
	// Old bids sit at 94.9 down to 93.0 and old asks at 105.1 up to 107.0:
	// the ten nearest each side stay, the ten farthest go.
	for _, order := range cycle.snapshot.Orders {
		price := decimal.RequireFromString(order.Price)
		far := order.Side == string(domain.SideBuy) && price.LessThan(decimal.RequireFromString("94")) ||
			order.Side == string(domain.SideSell) && price.GreaterThan(decimal.RequireFromString("106"))
		if gone[order.OrderId] != far {
			t.Fatalf("%s %s retired=%v, want only the ten farthest per side retired", order.Side, order.Price, gone[order.OrderId])
		}
	}

	cycle.result.Placed = 1
	if retiring := depthRetirements(cycle, wanted, fullReplacementFraction); len(retiring) != 0 {
		t.Fatalf("a round that placed replacements keeps the full floor, retired %d", len(retiring))
	}
}

// The half-depth floor counts levels the targets still want: a side already
// holding target levels retires fewer stale orders, and never a target level.
func TestMarginRefusedRetirementKeepsTargetLevelsAndCountsThemTowardHalfDepth(t *testing.T) {
	t.Parallel()
	cycle := staleLadderCycle()
	// Six bids already rest at the six best target prices.
	for level := range 6 {
		target := cycle.targets[level]
		if target.Side != string(domain.SideBuy) {
			t.Fatal("fixture no longer lists the buy targets first")
		}
		cycle.snapshot.Orders = append(cycle.snapshot.Orders, &common.VenueOrder{
			OrderId:          "kept" + strconv.Itoa(level),
			ClientId:         native.InstanceClientPrefix(cycle.profile) + "kept" + strconv.Itoa(level),
			Side:             target.Side,
			Price:            target.Price,
			Quantity:         target.Quantity,
			ExecutedQuantity: "0",
			Status:           native.StatusOpen,
		})
	}
	wanted := fullReplacementWanted(cycle)
	retained, err := retainQuoteOrders(cycle.profile, cycle.snapshot, wanted, true, fullReplacementFraction)
	if err != nil {
		t.Fatal(err)
	}
	cycle.retained = retained
	cycle.marginShort = true
	sides := make(map[string]int)
	for _, order := range depthRetirements(cycle, wanted, fullReplacementFraction) {
		if wanted[order.Side+"/"+order.Price] != nil {
			t.Fatalf("retired a current target level %s/%s", order.Side, order.Price)
		}
		sides[order.Side]++
	}
	// 26 visible bids keep 10: 16 stale retire. 20 visible asks keep 10.
	if sides[string(domain.SideBuy)] != 16 || sides[string(domain.SideSell)] != 10 {
		t.Fatalf("retired %v, want 16 stale bids and 10 stale asks", sides)
	}
}
