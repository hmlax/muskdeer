package instanceconfig

import (
	"testing"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
)

// Running processes read the execution timing, every maker, grid and long
// grid value, and the WashTrade cap, fraction and interval on each control
// refresh, so those edits keep the revision. Anything else needs the next one.
func TestLiveEditAcceptsOnlyValuesReadLive(t *testing.T) {
	t.Parallel()
	longGrid := parameterFixture(domain.StrategyTemplateGrid)
	longGrid.Grid, longGrid.LongGrid = nil, &commonv1.LongGridParameters{
		SpacingFraction: "0.01", StopLossFraction: "0.005", OrderNotional: "100", MaximumPositionNotional: "100", OpenOnStart: true, HaltAfterStopLoss: true,
	}
	fixtures := map[string]*commonv1.StrategyInstanceParameters{
		"maker":     parameterFixture(domain.StrategyTemplateMarketMaker),
		"grid":      parameterFixture(domain.StrategyTemplateGrid),
		"long_grid": longGrid,
		"wash":      parameterFixture(domain.StrategyTemplateWashTrade),
	}
	live := map[string][]func(*commonv1.StrategyInstanceParameters){
		"maker": {
			func(p *commonv1.StrategyInstanceParameters) { p.MarketMaker.Depth = 5 },
			func(p *commonv1.StrategyInstanceParameters) { p.MarketMaker.QuantityFraction = "0.25" },
			func(p *commonv1.StrategyInstanceParameters) { p.MarketMaker.ReplacementFraction = "0.5" },
			func(p *commonv1.StrategyInstanceParameters) { p.MarketMaker.BridgeSlots = 2 },
		},
		"grid": {
			func(p *commonv1.StrategyInstanceParameters) { p.Grid.LowerPrice, p.Grid.UpperPrice = "80", "120" },
			func(p *commonv1.StrategyInstanceParameters) { p.Grid.GridCount = 8 },
			func(p *commonv1.StrategyInstanceParameters) {
				p.Grid.TotalBudget, p.Grid.PerOrderNotional = "400", "50"
			},
			func(p *commonv1.StrategyInstanceParameters) { p.Grid.InventoryLimit, p.Grid.MaxMarketAgeMs = "5", 2000 },
		},
		"long_grid": {
			func(p *commonv1.StrategyInstanceParameters) { p.LongGrid.SpacingFraction = "0.02" },
			func(p *commonv1.StrategyInstanceParameters) { p.LongGrid.StopLossFraction = "0.01" },
			func(p *commonv1.StrategyInstanceParameters) {
				p.LongGrid.OrderNotional, p.LongGrid.MaximumPositionNotional = "50", "200"
			},
			func(p *commonv1.StrategyInstanceParameters) {
				p.LongGrid.OpenOnStart, p.LongGrid.HaltAfterStopLoss = false, false
			},
		},
		"wash": {
			func(p *commonv1.StrategyInstanceParameters) { p.WashTrade.Quantity = "0.02" },
			func(p *commonv1.StrategyInstanceParameters) { p.WashTrade.QuantityFraction = "0.5" },
			func(p *commonv1.StrategyInstanceParameters) { p.WashTrade.IntervalMs = 0 },
		},
	}
	timing := []func(*commonv1.StrategyInstanceParameters){
		func(p *commonv1.StrategyInstanceParameters) { p.Execution.PollIntervalMs = 500 },
		func(p *commonv1.StrategyInstanceParameters) { p.Execution.OperationTimeoutMs = 3000 },
		func(p *commonv1.StrategyInstanceParameters) { p.Execution.LeaseTtlMs = 15000 },
	}
	fixed := []func(*commonv1.StrategyInstanceParameters){
		func(p *commonv1.StrategyInstanceParameters) { p.Execution.Leverage = 5 },
		func(p *commonv1.StrategyInstanceParameters) { p.SchemaVersion++ },
		func(p *commonv1.StrategyInstanceParameters) { p.Execution = nil },
		func(p *commonv1.StrategyInstanceParameters) {
			p.MarketMaker = parameterFixture(domain.StrategyTemplateMarketMaker).MarketMaker
		},
	}
	for kind, current := range fixtures {
		if !LiveEdit(current, proto.CloneOf(current)) {
			t.Fatalf("%s: an unchanged edit was not live", kind)
		}
		for index, change := range append(live[kind], timing...) {
			next := proto.CloneOf(current)
			change(next)
			if !LiveEdit(current, next) {
				t.Fatalf("%s: live change %d was refused", kind, index)
			}
		}
		for index, change := range fixed {
			next := proto.CloneOf(current)
			change(next)
			if proto.Equal(current, next) {
				continue // The maker fixture already has a maker section.
			}
			if LiveEdit(current, next) {
				t.Fatalf("%s: fixed change %d was accepted live", kind, index)
			}
		}
	}
	maker := fixtures["maker"]
	removed := proto.CloneOf(maker)
	removed.MarketMaker = nil
	if LiveEdit(maker, removed) {
		t.Fatal("removing the maker section was accepted live")
	}
	wash := fixtures["wash"]
	for index, change := range []func(*commonv1.StrategyInstanceParameters){
		func(p *commonv1.StrategyInstanceParameters) {
			p.WashTrade.Mode = commonv1.WashTradeMode_WASH_TRADE_MODE_BOOK
		},
		func(p *commonv1.StrategyInstanceParameters) { p.WashTrade.DevelopmentOnly = false },
		func(p *commonv1.StrategyInstanceParameters) { p.WashTrade.RunId = "other" },
		func(p *commonv1.StrategyInstanceParameters) { p.WashTrade.MaximumEvents = 0 },
		func(p *commonv1.StrategyInstanceParameters) { p.WashTrade.MaximumNotional = "0" },
	} {
		next := proto.CloneOf(wash)
		change(next)
		if LiveEdit(wash, next) {
			t.Fatalf("wash: fixed change %d was accepted live", index)
		}
	}
	if LiveEdit(nil, maker) || LiveEdit(maker, nil) {
		t.Fatal("a missing parameter set was accepted live")
	}
}
