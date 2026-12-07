package instanceconfig

import (
	"time"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	configv1 "github.com/hmlax/muskdeer/deer/pb/common/config/v1"
	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
)

// LiveSettings returns a copy of an instance's startup settings with every
// value that LiveEdit allows to change applied from the current parameters:
// the execution timing, the maker, grid and long-grid sections, and the
// WashTrade cap, fraction and interval. Identity, profiles, template and the
// WashTrade mode stay those loaded at startup; the startup value is never
// modified. Parameters of another strategy type, or a WashTrade mode change,
// are rejected: those need the next revision and a restart.
func LiveSettings(startup *venueconfig.RuntimeConfig, p *commonv1.StrategyInstanceParameters) (*venueconfig.RuntimeConfig, error) {
	if startup == nil || startup.Venue == nil || p.GetExecution() == nil {
		return nil, ErrInvalid
	}
	current := *startup
	venue := proto.CloneOf(startup.Venue)
	current.Venue = venue
	current.PollInterval = time.Duration(p.Execution.PollIntervalMs) * time.Millisecond
	current.OperationTimeout = time.Duration(p.Execution.OperationTimeoutMs) * time.Millisecond
	venue.LeaseTtl = durationpb.New(time.Duration(p.Execution.LeaseTtlMs) * time.Millisecond)
	switch startup.Template {
	case domain.StrategyTemplateMarketMaker:
		maker := p.MarketMaker
		if maker == nil || p.Grid != nil || p.LongGrid != nil || p.WashTrade != nil {
			return nil, ErrInvalid
		}
		replacement, err := decimal.NewFromString(maker.ReplacementFraction)
		if err != nil {
			return nil, ErrInvalid
		}
		venue.Depth, venue.QuantityFraction = maker.Depth, maker.QuantityFraction
		current.ReplacementFraction, current.BridgeSlots = replacement, maker.BridgeSlots
	case domain.StrategyTemplateGrid:
		if p.MarketMaker != nil || p.WashTrade != nil {
			return nil, ErrInvalid
		}
		if startup.LongGrid != nil {
			if p.LongGrid == nil || p.Grid != nil {
				return nil, ErrInvalid
			}
			current.LongGrid = proto.CloneOf(p.LongGrid)
			break
		}
		if p.Grid == nil || p.LongGrid != nil {
			return nil, ErrInvalid
		}
		current.Grid = proto.CloneOf(p.Grid)
		venue.Depth = uint32(p.Grid.GridCount)
	case domain.StrategyTemplateWashTrade:
		wash, tape := p.WashTrade, venue.SyntheticTape
		if wash == nil || p.MarketMaker != nil || p.Grid != nil || p.LongGrid != nil || tape == nil || len(tape.Profiles) != 1 {
			return nil, ErrInvalid
		}
		mode := configv1.SyntheticTapeMode_SYNTHETIC_TAPE_MODE_BOOK
		if wash.Mode == commonv1.WashTradeMode_WASH_TRADE_MODE_AGG_TRADE {
			mode = configv1.SyntheticTapeMode_SYNTHETIC_TAPE_MODE_AGG_TRADE
		}
		if mode != tape.Mode || !wash.DevelopmentOnly {
			return nil, ErrInvalid
		}
		venue.QuantityFraction = wash.QuantityFraction
		tape.Interval = durationpb.New(time.Duration(wash.IntervalMs) * time.Millisecond)
		tape.Profiles[0].Quantity = wash.Quantity
	default:
		return nil, ErrInvalid
	}
	return &current, nil
}
