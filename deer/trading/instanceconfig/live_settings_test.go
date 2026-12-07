package instanceconfig

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
)

func liveFixture(t *testing.T, kind domain.StrategyTemplate, long bool) (*venueconfig.RuntimeConfig, *commonv1.StrategyInstanceParameters) {
	t.Helper()
	p := parameterFixture(kind)
	implementation := map[domain.StrategyTemplate]string{
		domain.StrategyTemplateMarketMaker: ImplementationMaker,
		domain.StrategyTemplateGrid:        ImplementationGrid,
		domain.StrategyTemplateWashTrade:   ImplementationWashTrade,
	}[kind]
	if long {
		implementation = ImplementationLongGrid
		p.Grid, p.LongGrid = nil, &commonv1.LongGridParameters{
			SpacingFraction: "0.01", StopLossFraction: "0.005", OrderNotional: "100", MaximumPositionNotional: "100", OpenOnStart: true, HaltAfterStopLoss: true,
		}
	}
	instance := &Instance{
		ID: 7, Revision: 3, Type: kind, Implementation: implementation, Parameters: p,
		Profile: &commonv1.VenueProfilePolicy{UserId: 1, FundId: 1, Symbol: "BTCUSDT", MaximumNotional: "1000", MaximumOrderNotional: "100", Leverage: 10},
	}
	settings, err := instance.Settings()
	if err != nil {
		t.Fatal(err)
	}
	return settings, p
}

// applyLive edits the timing and, through change, the strategy values of a
// fixture, applies them and checks what every strategy type shares: timing
// applied, identity kept and the startup snapshot untouched.
func applyLive(t *testing.T, template domain.StrategyTemplate, longGrid bool, change func(*commonv1.StrategyInstanceParameters)) (startup, live *venueconfig.RuntimeConfig, p *commonv1.StrategyInstanceParameters) {
	t.Helper()
	startup, p = liveFixture(t, template, longGrid)
	before := *startup
	before.Venue = proto.CloneOf(startup.Venue)
	p.Execution.PollIntervalMs, p.Execution.OperationTimeoutMs, p.Execution.LeaseTtlMs = 500, 3000, 15000
	change(p)
	live, err := LiveSettings(startup, p)
	if err != nil {
		t.Fatal(err)
	}
	if live.PollInterval != 500*time.Millisecond || live.OperationTimeout != 3*time.Second || live.Venue.LeaseTtl.AsDuration() != 15*time.Second {
		t.Fatalf("timing not applied: %v %v %v", live.PollInterval, live.OperationTimeout, live.Venue.LeaseTtl.AsDuration())
	}
	if live.InstanceID != startup.InstanceID || live.Revision != startup.Revision || live.Template != startup.Template || !proto.Equal(live.Venue.Profiles[0], startup.Venue.Profiles[0]) {
		t.Fatal("live settings changed the instance identity")
	}
	if startup.PollInterval != before.PollInterval || !proto.Equal(startup.Venue, before.Venue) || startup.BridgeSlots != before.BridgeSlots {
		t.Fatal("live settings modified the startup snapshot")
	}
	return startup, live, p
}

// Running processes apply every live value to a copy of their startup
// settings; identity and the startup snapshot itself never change.
func TestLiveSettingsAppliesCurrentValues(t *testing.T) {
	t.Parallel()
	t.Run("maker", func(t *testing.T) {
		_, live, _ := applyLive(t, domain.StrategyTemplateMarketMaker, false, func(p *commonv1.StrategyInstanceParameters) {
			p.MarketMaker.Depth, p.MarketMaker.QuantityFraction, p.MarketMaker.ReplacementFraction, p.MarketMaker.BridgeSlots = 5, "0.3", "0.5", 2
		})
		if live.Venue.Depth != 5 || live.Venue.QuantityFraction != "0.3" || live.ReplacementFraction.String() != "0.5" || live.BridgeSlots != 2 {
			t.Fatalf("maker values not applied: %v", live)
		}
	})
	t.Run("grid", func(t *testing.T) {
		startup, live, _ := applyLive(t, domain.StrategyTemplateGrid, false, func(p *commonv1.StrategyInstanceParameters) {
			p.Grid.GridCount, p.Grid.LowerPrice = 8, "80"
		})
		if live.Venue.Depth != 8 || live.Grid.GridCount != 8 || live.Grid.LowerPrice != "80" || startup.Grid.GridCount != 5 {
			t.Fatalf("grid values not applied: %v", live.Grid)
		}
	})
	t.Run("long_grid", func(t *testing.T) {
		startup, live, _ := applyLive(t, domain.StrategyTemplateGrid, true, func(p *commonv1.StrategyInstanceParameters) {
			p.LongGrid.SpacingFraction, p.LongGrid.OrderNotional = "0.02", "50"
		})
		if live.LongGrid.SpacingFraction != "0.02" || live.LongGrid.OrderNotional != "50" || startup.LongGrid.SpacingFraction != "0.01" {
			t.Fatalf("long grid values not applied: %v", live.LongGrid)
		}
	})
	t.Run("wash", func(t *testing.T) {
		startup, live, p := applyLive(t, domain.StrategyTemplateWashTrade, false, func(p *commonv1.StrategyInstanceParameters) {
			p.WashTrade.Quantity, p.WashTrade.QuantityFraction, p.WashTrade.IntervalMs = "0.05", "0.5", 0
		})
		tape := live.Venue.SyntheticTape
		if tape.Profiles[0].Quantity != "0.05" || live.Venue.QuantityFraction != "0.5" || tape.Interval.AsDuration() != 0 || tape.Mode != startup.Venue.SyntheticTape.Mode {
			t.Fatalf("wash values not applied: %v", tape)
		}
		mode := proto.CloneOf(p)
		mode.WashTrade.Mode = commonv1.WashTradeMode_WASH_TRADE_MODE_BOOK
		mode.WashTrade.IntervalMs = 1000
		if _, err := LiveSettings(startup, mode); err == nil {
			t.Fatal("a WashTrade mode change was applied without a restart")
		}
	})
	startup, p := liveFixture(t, domain.StrategyTemplateMarketMaker, false)
	other := parameterFixture(domain.StrategyTemplateWashTrade)
	for _, invalid := range []*commonv1.StrategyInstanceParameters{nil, other, {SchemaVersion: p.SchemaVersion, MarketMaker: p.MarketMaker}} {
		if _, err := LiveSettings(startup, invalid); err == nil {
			t.Fatalf("invalid live parameters were applied: %v", invalid)
		}
	}
	if _, err := LiveSettings(nil, p); err == nil {
		t.Fatal("live parameters were applied without startup settings")
	}
}
