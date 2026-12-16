//go:build integration

package venue

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	execution "github.com/hmlax/muskdeer/deer/pb/execution/model/v1"
	strategy "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
)

func TestLongGridAppliesARunningEditToTheNextActionOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t)
	db := fixture.setup.db
	runtime := fixture.runtime()
	evaluate := func() {
		t.Helper()
		for range 2 {
			if _, err := runtime.evaluateLongGrid(ctx, fixture.book(), true); err != nil {
				t.Fatal(err)
			}
		}
	}
	cursor := func() *execution.LongGridRuntime {
		t.Helper()
		var state execution.LongGridRuntime
		if err := db.WithContext(ctx).Model(&execution.LongGridRuntime{}).Where("instance_id = ?", fixture.row.Id).Take(&state).Error; err != nil {
			t.Fatal(err)
		}
		return &state
	}
	update := func(request string, change func(*common.StrategyInstanceParameters)) (*strategy.StrategyInstance, error) {
		var row strategy.StrategyInstance
		if err := db.WithContext(ctx).Model(&strategy.StrategyInstance{}).Where("id = ?", fixture.row.Id).Take(&row).Error; err != nil {
			t.Fatal(err)
		}
		parameters := proto.CloneOf(row.Parameters)
		change(parameters)
		return instanceconfig.ManageConfigured(ctx, db, instanceconfig.ManagementWrite{
			Operation:              instanceconfig.ManagementUpdate,
			Subject:                "long-grid-live-test",
			RequestID:              request,
			ID:                     row.Id,
			ExpectedRevision:       row.Revision,
			ExpectedControlVersion: row.RequestedConfigVersion,
			Input:                  &common.StrategyInstanceInput{Parameters: parameters},
		})
	}
	evaluate()
	if fixture.client.count() != 1 {
		t.Fatal("first lot missing")
	}
	opened := cursor()
	// The leverage snapshot still needs a stopped instance and a new revision.
	if _, err := update("long-grid-live-leverage", func(p *common.StrategyInstanceParameters) { p.Execution.Leverage = 5 }); !errors.Is(err, instanceconfig.ErrConflict) {
		t.Fatalf("running leverage edit = %v", err)
	}
	// A wider spacing while a lot is open keeps the revision and the lot.
	edited, err := update("long-grid-live-spacing", func(p *common.StrategyInstanceParameters) { p.LongGrid.SpacingFraction = "0.02" })
	if err != nil || edited.Revision != fixture.row.Revision || !edited.DesiredRunning {
		t.Fatalf("running spacing edit = %v, %v", edited, err)
	}
	if err := refreshLiveSettings(ctx, db, []*Runtime{runtime}); err != nil {
		t.Fatal(err)
	}
	if held := cursor(); !proto.Equal(held.GetLots(), opened.GetLots()) || held.NextBuyPrice != opened.NextBuyPrice {
		t.Fatalf("edit changed the open lot: %v → %v", opened.GetLots(), held.GetLots())
	}
	fixture.client.setPrice("101", "101.1", "101")
	evaluate()
	if fixture.client.count() != 1 {
		t.Fatal("the replaced one percent spacing took profit")
	}
	fixture.client.setPrice("102", "102.1", "102")
	evaluate()
	if fixture.client.count() != 3 || !fixture.client.requests[1].ReduceOnly || fixture.client.requests[1].Quantity.String() != "1" {
		t.Fatal("the live two percent spacing did not take profit")
	}
	if fixture.client.requests[2].ReduceOnly || fixture.client.requests[2].Price.String() != "102.1" {
		t.Fatal("selling the last lot did not start a new round")
	}
	if fixture.cfg.LongGrid.SpacingFraction != "0.01" {
		t.Fatal("startup settings modified")
	}
}
