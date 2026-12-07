package domain

import (
	"testing"

	"github.com/shopspring/decimal"
)

func TestQuoteMarginCostRoundsMarginUpAndAddsFee(t *testing.T) {
	for _, test := range []struct {
		notional, fee, want string
		leverage            uint32
	}{
		{notional: "1000", fee: "0.0005", leverage: 10, want: "100.5"},
		{notional: "1", fee: "0", leverage: 3, want: "0.333333333333333334"},
		{notional: "0", fee: "0.001", leverage: 10, want: "0"},
		{notional: "940000", fee: "0.0002", leverage: 10, want: "94188"},
	} {
		got, ok := QuoteMarginCost(decimal.RequireFromString(test.notional), test.leverage, decimal.RequireFromString(test.fee))
		if !ok || !got.Equal(decimal.RequireFromString(test.want)) {
			t.Fatalf("%s at %dx fee %s: got %s %v, want %s", test.notional, test.leverage, test.fee, got, ok, test.want)
		}
	}
	if _, ok := QuoteMarginCost(decimal.NewFromInt(1), 0, decimal.Zero); ok {
		t.Fatal("zero leverage priced")
	}
}
