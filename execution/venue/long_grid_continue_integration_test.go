//go:build integration

package venue

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	execution "github.com/hmlax/muskdeer/deer/pb/execution/model/v1"
	strategy "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/longgrid"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

func continueAfterStop(p *common.LongGridParameters) { p.HaltAfterStopLoss = false }

func samePrice(t *testing.T, stored, want string) bool {
	t.Helper()
	return decimal.RequireFromString(stored).Equal(decimal.RequireFromString(want))
}

func (f *longGridFixture) cursor(ctx context.Context, t *testing.T) *execution.LongGridRuntime {
	t.Helper()
	state := &execution.LongGridRuntime{}
	if err := f.setup.db.WithContext(ctx).Model(&execution.LongGridRuntime{}).Where("instance_id = ?", f.row.Id).Take(state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func (f *longGridFixture) control(ctx context.Context, t *testing.T) (*strategy.StrategyInstance, int64) {
	t.Helper()
	row := &strategy.StrategyInstance{}
	if err := f.setup.db.WithContext(ctx).Model(&strategy.StrategyInstance{}).Where("id = ?", f.row.Id).Take(row).Error; err != nil {
		t.Fatal(err)
	}
	var versions int64
	if err := f.setup.db.WithContext(ctx).Model(&strategy.StrategyConfigVersion{}).Where("instance_id = ?", f.row.Id).Count(&versions).Error; err != nil {
		t.Fatal(err)
	}
	return row, versions
}

func (f *longGridFixture) action(ctx context.Context, t *testing.T, id int64) *execution.LongGridAction {
	t.Helper()
	action := &execution.LongGridAction{}
	if err := f.setup.db.WithContext(ctx).Model(&execution.LongGridAction{}).Where("id = ?", id).Take(action).Error; err != nil {
		t.Fatal(err)
	}
	return action
}

// age moves an action's creation back, as if the wait had already passed.
func (f *longGridFixture) age(ctx context.Context, t *testing.T, id int64, by time.Duration) *execution.LongGridAction {
	t.Helper()
	action := f.action(ctx, t, id)
	if err := f.setup.db.WithContext(ctx).Model(&execution.LongGridAction{}).Where("id = ?", id).UpdateColumn("create_at", action.CreateAt-by.Milliseconds()).Error; err != nil {
		t.Fatal(err)
	}
	return f.action(ctx, t, id)
}

func (f *longGridFixture) evaluate(ctx context.Context, t *testing.T, runtime *Runtime, open bool, times int) {
	t.Helper()
	for range times {
		var book *common.VenueBook
		if open {
			book = f.book()
		}
		if _, err := runtime.evaluateLongGrid(ctx, book, open); err != nil {
			t.Fatal(err)
		}
	}
}

// openFirstLot opens and resolves the first 100-notional lot at 100.
func (f *longGridFixture) openFirstLot(ctx context.Context, t *testing.T, runtime *Runtime) {
	t.Helper()
	f.evaluate(ctx, t, runtime, true, 2)
	if f.client.count() != 1 || len(f.cursor(ctx, t).GetLots().GetItems()) != 1 {
		t.Fatal("first lot not opened")
	}
}

func TestLongGridStartsNewRoundAfterStopLossWhenNotHalting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t, continueAfterStop)
	runtime := fixture.runtime()
	fixture.openFirstLot(ctx, t, runtime)
	before, versions := fixture.control(ctx, t)

	fixture.client.setPrice("99.5", "99.6", "99.5")
	fixture.evaluate(ctx, t, runtime, false, 2)
	if fixture.client.count() != 2 || !fixture.client.requests[1].ReduceOnly || !fixture.client.requests[1].Market {
		t.Fatal("stop loss did not close the position")
	}
	state := fixture.cursor(ctx, t)
	if state.State != longgrid.Running || state.Started || state.StopActionId != nil || state.PendingActionId != nil || len(state.GetLots().GetItems()) != 0 || !samePrice(t, state.NextBuyPrice, "0") {
		t.Fatalf("cursor after stop = %v", state)
	}
	after, afterVersions := fixture.control(ctx, t)
	if !after.DesiredRunning || after.RequestedConfigVersion != before.RequestedConfigVersion || afterVersions != versions {
		t.Fatalf("continuing grid touched its switch: %v, versions %d -> %d", after, versions, afterVersions)
	}

	// The next opening tick buys a new first lot at the current price.
	fixture.evaluate(ctx, t, runtime, true, 2)
	if fixture.client.count() != 3 || fixture.client.requests[2].ReduceOnly || fixture.client.requests[2].Side != "BUY" {
		t.Fatal("new round did not open a first lot")
	}
	if lots := fixture.cursor(ctx, t).GetLots().GetItems(); len(lots) != 1 || lots[0].EntryPrice != "99.6" {
		t.Fatalf("new round lots = %v", lots)
	}
}

func TestLongGridStillHaltsAfterStopLossWhenHalting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t)
	runtime := fixture.runtime()
	fixture.openFirstLot(ctx, t, runtime)
	fixture.client.setPrice("99.5", "99.6", "99.5")
	fixture.evaluate(ctx, t, runtime, false, 2)
	fixture.client.setPrice("99.9", "100", "100")
	fixture.evaluate(ctx, t, runtime, true, 2)
	if state := fixture.cursor(ctx, t); state.State != longgrid.Stopped || fixture.client.count() != 2 {
		t.Fatalf("halting grid reopened: %v, requests %d", state, fixture.client.count())
	}
	if row, _ := fixture.control(ctx, t); row.DesiredRunning {
		t.Fatal("halting grid left running")
	}
}

func TestLongGridLostStopIsReleasedAfterWaitAndFlatVenueStartsNewRound(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t, continueAfterStop)
	runtime := fixture.runtime()
	fixture.openFirstLot(ctx, t, runtime)
	fixture.client.lostReply, fixture.client.hideHistory = true, true
	fixture.client.setPrice("99.5", "99.6", "99.5")
	fixture.evaluate(ctx, t, runtime, false, 3)
	state := fixture.cursor(ctx, t)
	if state.State != longgrid.Stopping || state.StopActionId == nil || fixture.client.count() != 2 {
		t.Fatalf("stop not lost: %v", state)
	}
	stopID := *state.StopActionId
	// Within the wait the lost stop still blocks everything.
	fixture.client.setPrice("99.9", "100", "100")
	fixture.evaluate(ctx, t, runtime, true, 2)
	if fixture.cursor(ctx, t).StopActionId == nil || fixture.client.count() != 2 {
		t.Fatal("lost stop released before the wait")
	}
	lost := fixture.age(ctx, t, stopID, 2*gridAbandonAfter)
	fixture.evaluate(ctx, t, runtime, true, 1)
	if state := fixture.cursor(ctx, t); state.State != longgrid.Running || state.StopActionId != nil || len(state.GetLots().GetItems()) != 0 {
		t.Fatalf("cursor after release = %v", state)
	}
	fixture.client.hideHistory = false
	fixture.evaluate(ctx, t, runtime, true, 2)
	if !proto.Equal(lost, fixture.action(ctx, t, stopID)) {
		t.Fatal("released stop action was rewritten")
	}
	if fixture.client.count() != 3 || fixture.client.requests[2].ReduceOnly {
		t.Fatalf("flat venue did not start a new round: requests %d", fixture.client.count())
	}
	if state := fixture.cursor(ctx, t); state.State != longgrid.Running || len(state.GetLots().GetItems()) != 1 {
		t.Fatalf("cursor = %v", state)
	}
}

func TestLongGridLostStopWithPositionLeftSendsNewReduceOnlyStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t, continueAfterStop)
	runtime := fixture.runtime()
	fixture.openFirstLot(ctx, t, runtime)
	fixture.client.dropRequest, fixture.client.hideHistory = true, true
	fixture.client.setPrice("99.5", "99.6", "99.5")
	fixture.evaluate(ctx, t, runtime, false, 3)
	state := fixture.cursor(ctx, t)
	if state.StopActionId == nil || fixture.client.count() != 2 {
		t.Fatalf("stop not lost: %v", state)
	}
	lost := fixture.age(ctx, t, *state.StopActionId, 2*gridAbandonAfter)
	fixture.client.hideHistory = false
	fixture.evaluate(ctx, t, runtime, false, 3)
	if fixture.client.count() != 3 {
		t.Fatalf("requests = %d, want one new stop", fixture.client.count())
	}
	retry := fixture.client.requests[2]
	if !retry.ReduceOnly || !retry.Market || retry.ClientID == lost.ClientId || retry.Quantity.String() != "1" {
		t.Fatalf("new stop = %+v", retry)
	}
	if !proto.Equal(lost, fixture.action(ctx, t, lost.Id)) {
		t.Fatal("lost stop action was rewritten")
	}
	if state := fixture.cursor(ctx, t); state.State != longgrid.Running || state.StopActionId != nil || len(state.GetLots().GetItems()) != 0 {
		t.Fatalf("cursor after new stop = %v", state)
	}
}

func TestLongGridLostBuyCarriesOnFromTheActualPosition(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t, continueAfterStop)
	runtime := fixture.runtime()
	fixture.client.lostReply, fixture.client.hideHistory = true, true
	fixture.evaluate(ctx, t, runtime, true, 3)
	state := fixture.cursor(ctx, t)
	if state.PendingActionId == nil || fixture.client.count() != 1 {
		t.Fatalf("buy not lost: %v", state)
	}
	lost := fixture.age(ctx, t, *state.PendingActionId, 2*gridAbandonAfter)
	fixture.evaluate(ctx, t, runtime, true, 1)
	state = fixture.cursor(ctx, t)
	lots := state.GetLots().GetItems()
	if state.PendingActionId != nil || !state.Started || len(lots) != 1 || lots[0].Quantity != "1" || lots[0].EntryPrice != "100" || lots[0].Sequence != lost.Sequence || !samePrice(t, state.NextBuyPrice, "99") {
		t.Fatalf("adopted cursor = %v", state)
	}
	if !proto.Equal(lost, fixture.action(ctx, t, lost.Id)) || fixture.client.count() != 1 {
		t.Fatal("lost buy rewritten or replayed")
	}
	// The adopted lot is managed normally: one percent up takes the profit.
	fixture.client.hideHistory = false
	fixture.client.setPrice("101", "101.1", "101")
	fixture.evaluate(ctx, t, runtime, true, 1)
	if fixture.client.count() != 2 || !fixture.client.requests[1].ReduceOnly || fixture.client.requests[1].Quantity.String() != "1" {
		t.Fatal("adopted lot not taken profit")
	}
	fixture.evaluate(ctx, t, runtime, true, 1)
	if fixture.client.count() != 3 || fixture.client.requests[2].ReduceOnly || fixture.client.requests[2].Side != "BUY" {
		t.Fatal("selling the adopted lot did not start a new round")
	}
}

func TestLongGridLostUnfilledBuyIsReleasedAndReopened(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t, continueAfterStop)
	runtime := fixture.runtime()
	fixture.client.dropRequest, fixture.client.hideHistory = true, true
	fixture.evaluate(ctx, t, runtime, true, 2)
	state := fixture.cursor(ctx, t)
	if state.PendingActionId == nil || fixture.client.count() != 1 {
		t.Fatalf("buy not lost: %v", state)
	}
	fixture.age(ctx, t, *state.PendingActionId, 2*gridAbandonAfter)
	fixture.client.hideHistory = false
	fixture.evaluate(ctx, t, runtime, true, 2)
	if fixture.client.count() != 2 || fixture.client.requests[1].ClientID == fixture.client.requests[0].ClientID {
		t.Fatal("released buy was not replaced by a new first buy")
	}
	if lots := fixture.cursor(ctx, t).GetLots().GetItems(); len(lots) != 1 {
		t.Fatalf("lots = %v", lots)
	}
}

func TestLongGridKeepsWaitingWhileTheVenueShowsTheOrderOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t, continueAfterStop)
	runtime := fixture.runtime()
	fixture.client.dropRequest, fixture.client.hideHistory = true, true
	fixture.evaluate(ctx, t, runtime, true, 2)
	state := fixture.cursor(ctx, t)
	lost := fixture.age(ctx, t, *state.PendingActionId, 2*gridAbandonAfter)
	fixture.client.mu.Lock()
	fixture.client.snapshot.Orders = []*common.VenueOrder{{OrderId: "77", ClientId: lost.ClientId, Side: "BUY", Price: "100", Quantity: "1", ExecutedQuantity: "0", Status: native.StatusOpen}}
	fixture.client.mu.Unlock()
	if _, err := runtime.evaluateLongGrid(ctx, fixture.book(), true); err != nil {
		t.Fatal(err)
	}
	if fixture.cursor(ctx, t).PendingActionId == nil || fixture.client.count() != 1 {
		t.Fatal("action released while the venue still shows it open")
	}
}

// The stored parameter guard admits a continuing grid (the false flag is
// stored by omitting it) but still rejects a non-boolean flag and a grid that
// does not open on start.
func TestLongGridParameterGuardAdmitsContinueOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := newLongGridFixture(ctx, t)
	edit := func(expression string) error {
		return fixture.setup.db.WithContext(ctx).Model(&strategy.StrategyInstance{}).Where("id = ?", fixture.row.Id).Updates(map[string]any{
			"parameters": gorm.Expr(expression),
			"revision":   gorm.Expr("revision + 1"),
		}).Error
	}
	for _, accepted := range []string{
		`parameters #- '{long_grid,halt_after_stop_loss}'`,
		`jsonb_set(parameters, '{long_grid,halt_after_stop_loss}', 'false')`,
		`jsonb_set(parameters, '{long_grid,halt_after_stop_loss}', 'true')`,
	} {
		if err := edit(accepted); err != nil {
			t.Fatalf("%s rejected: %v", accepted, err)
		}
	}
	for _, rejected := range []string{
		`jsonb_set(parameters, '{long_grid,halt_after_stop_loss}', '"false"')`,
		`jsonb_set(parameters, '{long_grid,halt_after_stop_loss}', '0')`,
		`parameters #- '{long_grid,open_on_start}'`,
	} {
		var databaseError *pgconn.PgError
		if err := edit(rejected); !errors.As(err, &databaseError) || databaseError.Code != "23514" {
			t.Fatalf("%s: %v, want check violation", rejected, err)
		}
	}
}
