package instanceconfig

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/hmlax/muskdeer/deer/trading/domain"
)

// Only the four maker algorithm fields may change live; any other difference
// keeps the stopped-instance, new-revision and restart path.
func TestLiveMakerEditAcceptsOnlyMakerParameters(t *testing.T) {
	t.Parallel()
	current := parameterFixture(domain.StrategyTemplateMarketMaker)
	maker := string(domain.StrategyTemplateMarketMaker)
	if !LiveMakerEdit(maker, current, proto.CloneOf(current)) {
		t.Fatal("an unchanged maker edit was not live")
	}
	for _, change := range []string{"depth", "quantity_fraction", "replacement_fraction", "bridge_slots"} {
		next := proto.CloneOf(current)
		switch change {
		case "depth":
			next.MarketMaker.Depth = 5
		case "quantity_fraction":
			next.MarketMaker.QuantityFraction = "0.25"
		case "replacement_fraction":
			next.MarketMaker.ReplacementFraction = "0.5"
		case "bridge_slots":
			next.MarketMaker.BridgeSlots = 2
		}
		if !LiveMakerEdit(maker, current, next) {
			t.Fatalf("%s edit was not live", change)
		}
	}
	for _, change := range []string{"poll_interval", "operation_timeout", "lease_ttl", "leverage", "schema", "missing_maker", "other_algorithm"} {
		next := proto.CloneOf(current)
		switch change {
		case "poll_interval":
			next.Execution.PollIntervalMs++
		case "operation_timeout":
			next.Execution.OperationTimeoutMs++
		case "lease_ttl":
			next.Execution.LeaseTtlMs++
		case "leverage":
			next.Execution.Leverage++
		case "schema":
			next.SchemaVersion++
		case "missing_maker":
			next.MarketMaker = nil
		case "other_algorithm":
			next.Grid = parameterFixture(domain.StrategyTemplateGrid).Grid
		}
		if LiveMakerEdit(maker, current, next) {
			t.Fatalf("%s change was accepted as a live maker edit", change)
		}
	}
	if LiveMakerEdit(string(domain.StrategyTemplateGrid), current, proto.CloneOf(current)) {
		t.Fatal("a non-maker template took a live edit")
	}
}
