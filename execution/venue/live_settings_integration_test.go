//go:build integration

package venue

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	strategy "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/strategyregistry"
)

func TestRunningEditsReachExecutionWithinOneRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	setup := newCurrentStateTest(ctx, t)
	write := func(command instanceconfig.ManagementWrite) *strategy.StrategyInstance {
		t.Helper()
		command.Subject = "live-settings-test"
		row, err := instanceconfig.ManageConfigured(ctx, setup.db, command)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	wash := write(instanceconfig.ManagementWrite{
		Operation: instanceconfig.ManagementCreate,
		RequestID: "live-wash-create-request-1",
		Input: &common.StrategyInstanceInput{
			InstanceKey:      "live-wash",
			TemplateId:       strategyregistry.WashTradeTemplateID,
			TemplateRevision: 1,
			AccountId:        setup.instance.AccountId,
			InstrumentId:     setup.instance.InstrumentId,
			MarketDataSource: native.Source,
			Parameters: &common.StrategyInstanceParameters{
				SchemaVersion: 1,
				Execution:     proto.CloneOf(setup.instance.Parameters.Execution),
				WashTrade: &common.WashTradeParameters{
					DevelopmentOnly:  true,
					Mode:             common.WashTradeMode_WASH_TRADE_MODE_AGG_TRADE,
					IntervalMs:       100,
					Quantity:         "0.01",
					QuantityFraction: "0.1",
				},
			},
		},
	})
	control := func(row *strategy.StrategyInstance, operation, request string) *strategy.StrategyInstance {
		return write(instanceconfig.ManagementWrite{
			Operation:              operation,
			RequestID:              request,
			ID:                     row.Id,
			ExpectedRevision:       row.Revision,
			ExpectedControlVersion: row.RequestedConfigVersion,
		})
	}
	edit := func(row *strategy.StrategyInstance, request string, change func(*common.StrategyInstanceParameters)) *strategy.StrategyInstance {
		parameters := proto.CloneOf(row.Parameters)
		change(parameters)
		return write(instanceconfig.ManagementWrite{
			Operation:              instanceconfig.ManagementUpdate,
			RequestID:              request,
			ID:                     row.Id,
			ExpectedRevision:       row.Revision,
			ExpectedControlVersion: row.RequestedConfigVersion,
			Input:                  &common.StrategyInstanceInput{Parameters: parameters},
		})
	}
	wash = control(wash, instanceconfig.ManagementStart, "live-wash-start-request-1")
	loaded, err := instanceconfig.LoadConfigured(ctx, setup.db)
	if err != nil {
		t.Fatal(err)
	}
	runtimes := make(map[int64]*Runtime)
	var children []*Runtime
	for _, instance := range loaded {
		settings, err := instance.Settings()
		if err != nil {
			t.Fatal(err)
		}
		runtimes[instance.ID] = &Runtime{cfg: settings}
		children = append(children, runtimes[instance.ID])
	}
	maker, washer := runtimes[setup.instance.Id], runtimes[wash.Id]
	if maker == nil || washer == nil {
		t.Fatal("configured instances missing")
	}
	var current strategy.StrategyInstance
	if err := setup.db.WithContext(ctx).Model(&strategy.StrategyInstance{}).Where("id = ?", setup.instance.Id).Take(&current).Error; err != nil {
		t.Fatal(err)
	}
	// Timing alone is not a ladder change: no maker check is needed.
	makerRow := edit(&current, "live-maker-timing-request-1", func(p *common.StrategyInstanceParameters) {
		p.Execution.OperationTimeoutMs, p.Execution.PollIntervalMs = 1500, 300
	})
	wash = edit(wash, "live-wash-quantity-request-1", func(p *common.StrategyInstanceParameters) {
		p.WashTrade.Quantity, p.WashTrade.IntervalMs, p.Execution.LeaseTtlMs = "0.02", 250, 12000
	})
	if makerRow.Revision != current.Revision || wash.Revision != washer.cfg.Revision {
		t.Fatalf("running edits changed revisions: maker %d→%d, wash %d→%d", current.Revision, makerRow.Revision, washer.cfg.Revision, wash.Revision)
	}
	if err := refreshLiveSettings(ctx, setup.db, children); err != nil {
		t.Fatal(err)
	}
	if got := maker.settings(); got.OperationTimeout != 1500*time.Millisecond || got.PollInterval != 300*time.Millisecond || maker.cfg.OperationTimeout != 2*time.Second {
		t.Fatalf("maker timing = %v/%v, startup %v", got.OperationTimeout, got.PollInterval, maker.cfg.OperationTimeout)
	}
	got := washer.settings()
	if got.Venue.SyntheticTape.Profiles[0].Quantity != "0.02" || got.Venue.SyntheticTape.Interval.AsDuration() != 250*time.Millisecond || got.Venue.LeaseTtl.AsDuration() != 12*time.Second {
		t.Fatalf("wash settings = %v", got.Venue.SyntheticTape)
	}
	if washer.cfg.Venue.SyntheticTape.Profiles[0].Quantity != "0.01" {
		t.Fatal("startup settings modified")
	}
	if err := refreshWashControls(ctx, setup.db, []*Runtime{washer}); err != nil || !washer.washControl.Load().active {
		t.Fatalf("running edit deactivated WashTrade: %v", err)
	}
	// A structural edit (the mode) takes the next revision while stopped;
	// this process keeps what it held until a restart loads that revision.
	wash = control(wash, instanceconfig.ManagementStop, "live-wash-stop-request-1")
	wash = edit(wash, "live-wash-stopped-request-1", func(p *common.StrategyInstanceParameters) {
		p.WashTrade.Mode, p.WashTrade.Quantity = common.WashTradeMode_WASH_TRADE_MODE_BOOK, "0.03"
	})
	wash = control(wash, instanceconfig.ManagementStart, "live-wash-start-request-2")
	if wash.Revision != washer.cfg.Revision+1 {
		t.Fatalf("stopped edit revision = %d", wash.Revision)
	}
	if err := refreshLiveSettings(ctx, setup.db, children); err != nil {
		t.Fatal(err)
	}
	if washer.settings().Venue.SyntheticTape.Profiles[0].Quantity != "0.02" {
		t.Fatal("a new revision reached the old process")
	}
}
