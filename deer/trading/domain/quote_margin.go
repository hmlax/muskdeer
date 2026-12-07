package domain

import "github.com/shopspring/decimal"

// QuoteMarginCost is what the venue holds for resting quote orders of the
// given total notional: initial margin (notional divided by leverage, rounded
// up at 18 decimal places) plus the worst-case fee on the notional. Execution
// admits new quotes only while this fits the fund's available balance; the
// console start and live-edit checks use the same amount. Leverage zero has
// no defined cost and reports false.
func QuoteMarginCost(notional decimal.Decimal, leverage uint32, feeRate decimal.Decimal) (decimal.Decimal, bool) {
	if leverage == 0 {
		return decimal.Zero, false
	}
	margin, remainder := notional.QuoRem(decimal.NewFromInt(int64(leverage)), 18)
	if !remainder.IsZero() {
		margin = margin.Add(decimal.New(1, -18))
	}
	return margin.Add(notional.Mul(feeRate)), true
}
