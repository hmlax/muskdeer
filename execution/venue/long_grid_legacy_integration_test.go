//go:build integration

package venue

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	execution "github.com/hmlax/muskdeer/deer/pb/execution/model/v1"
	strategy "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
	"github.com/hmlax/muskdeer/deer/trading/longgrid"
)

// legacyGridRows is everything the reset may touch, for before/after checks.
type legacyGridRows struct {
	runtime  *execution.LongGridRuntime
	control  *strategy.StrategyInstance
	actions  []*execution.LongGridAction
	versions int64
}

func readLegacyGridRows(ctx context.Context, t *testing.T, fixture *longGridFixture) legacyGridRows {
	t.Helper()
	db := fixture.setup.db.WithContext(ctx)
	rows := legacyGridRows{runtime: &execution.LongGridRuntime{}, control: &strategy.StrategyInstance{}}
	if err := db.Model(&execution.LongGridRuntime{}).Where("instance_id = ?", fixture.row.Id).Take(rows.runtime).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&strategy.StrategyInstance{}).Where("id = ?", fixture.row.Id).Take(rows.control).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&execution.LongGridAction{}).Where("instance_id = ?", fixture.row.Id).Order("sequence").Find(&rows.actions).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&strategy.StrategyConfigVersion{}).Where("instance_id = ?", fixture.row.Id).Count(&rows.versions).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func (rows legacyGridRows) equal(other legacyGridRows) bool {
	if !proto.Equal(rows.runtime, other.runtime) || !proto.Equal(rows.control, other.control) || rows.versions != other.versions || len(rows.actions) != len(other.actions) {
		return false
	}
	for i := range rows.actions {
		if !proto.Equal(rows.actions[i], other.actions[i]) {
			return false
		}
	}
	return true
}

// stuckLongGrid reproduces the dw state: a lot is recorded, its stop-loss
// reply was lost, the venue is flat and cannot find the stop order, so the
// grid stays STOPPING with a stop action it can never resolve.
func stuckLongGrid(ctx context.Context, t *testing.T) (*longGridFixture, *Runtime, LegacyGridReset) {
	t.Helper()
	fixture := newLongGridFixture(ctx, t)
	runtime := fixture.runtime()
	for range 2 { // Open, then resolve the opening buy.
		if _, err := runtime.evaluateLongGrid(ctx, fixture.book(), true); err != nil {
			t.Fatal(err)
		}
	}
	fixture.client.lostReply = true
	fixture.client.hideHistory = true
	fixture.client.setPrice("99.4", "99.5", "99.4")
	if _, err := runtime.evaluateLongGrid(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := runtime.evaluateLongGrid(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	if fixture.client.count() != 2 {
		t.Fatalf("requests = %d, want the opening buy and one stop", fixture.client.count())
	}
	rows := readLegacyGridRows(ctx, t, fixture)
	if rows.runtime.State != longgrid.Stopping || rows.runtime.StopActionId == nil || len(rows.runtime.GetLots().GetItems()) != 1 {
		t.Fatalf("grid not stuck: %v", rows.runtime)
	}
	stop := rows.actions[len(rows.actions)-1]
	if stop.Id != *rows.runtime.StopActionId || stop.State != longgrid.Unknown || stop.Kind != longgrid.StopLoss || stop.OrderId != "" {
		t.Fatalf("stop action = %v", stop)
	}
	profile := fixture.cfg.Venue.Profiles[0]
	reset := LegacyGridReset{
		RequestID:      "legacy-grid-reset-test-0001",
		InstanceID:     rows.control.Id,
		InstanceKey:    rows.control.InstanceKey,
		Revision:       rows.control.Revision,
		ControlVersion: rows.control.RequestedConfigVersion,
		UserID:         profile.UserId,
		FundID:         profile.FundId,
		Symbol:         profile.Symbol,
		NextSequence:   rows.runtime.NextSequence,
		StopActionID:   stop.Id,
		StopClientID:   stop.ClientId,
		StopOrderID:    stop.OrderId,
	}
	for _, lot := range rows.runtime.GetLots().GetItems() {
		reset.Lots = append(reset.Lots, LegacyGridLot{Sequence: lot.Sequence, Quantity: lot.Quantity, EntryPrice: lot.EntryPrice})
	}
	return fixture, runtime, reset
}

func TestLegacyGridResetReleasesUnresolvableStopAndKeepsItsAudit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture, runtime, reset := stuckLongGrid(ctx, t)
	if err := VerifyLegacyGridVenue(ctx, fixture.client, reset, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	before := readLegacyGridRows(ctx, t, fixture)

	preview, err := ResetLegacyGrid(ctx, fixture.setup.db, reset, false)
	if err != nil || preview.Applied {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	if !before.equal(readLegacyGridRows(ctx, t, fixture)) {
		t.Fatal("preview wrote")
	}

	result, err := ResetLegacyGrid(ctx, fixture.setup.db, reset, true)
	if err != nil || !result.Applied || result.DesiredRunning {
		t.Fatalf("reset = %+v, %v", result, err)
	}
	after := readLegacyGridRows(ctx, t, fixture)
	state := after.runtime
	if state.State != longgrid.Stopped || state.StopActionId != nil || state.PendingActionId != nil || len(state.GetLots().GetItems()) != 0 {
		t.Fatalf("runtime after reset = %v", state)
	}
	if state.NextSequence != before.runtime.NextSequence || state.HaltedControlVersion != after.control.RequestedConfigVersion || result.ControlVersion != after.control.RequestedConfigVersion {
		t.Fatalf("runtime cursor = %v, control version = %d", state, after.control.RequestedConfigVersion)
	}
	if after.control.DesiredRunning || after.control.RequestedConfigVersion != before.control.RequestedConfigVersion+1 || after.versions != before.versions+1 {
		t.Fatalf("control = %v, versions %d -> %d", after.control, before.versions, after.versions)
	}
	// The unresolved stop keeps its original identity and UNKNOWN outcome.
	if len(after.actions) != len(before.actions) {
		t.Fatal("actions added or removed")
	}
	for i := range before.actions {
		if !proto.Equal(before.actions[i], after.actions[i]) {
			t.Fatalf("action %d changed: %v -> %v", before.actions[i].Id, before.actions[i], after.actions[i])
		}
	}

	// Stopped stays stopped; nothing is sent until an explicit start.
	if _, err := runtime.evaluateLongGrid(ctx, fixture.book(), true); err != nil {
		t.Fatal(err)
	}
	if fixture.client.count() != 2 {
		t.Fatal("reset grid traded before an explicit start")
	}
	// A second run no longer matches and changes nothing.
	settled := readLegacyGridRows(ctx, t, fixture)
	if _, err := ResetLegacyGrid(ctx, fixture.setup.db, reset, true); !errors.Is(err, ErrLegacyGridMismatch) {
		t.Fatalf("rerun = %v", err)
	}
	if !settled.equal(readLegacyGridRows(ctx, t, fixture)) {
		t.Fatal("rerun wrote")
	}

	// An explicit start rearms the grid and opens a new first lot.
	fixture.client.setPrice("99.9", "100", "100")
	if _, err := instanceconfig.ManageConfigured(ctx, fixture.setup.db, instanceconfig.ManagementWrite{
		Operation:              instanceconfig.ManagementStart,
		Subject:                "long-grid-test",
		RequestID:              "restart-after-legacy-reset",
		ID:                     settled.control.Id,
		ExpectedRevision:       settled.control.Revision,
		ExpectedControlVersion: settled.control.RequestedConfigVersion,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.evaluateLongGrid(ctx, fixture.book(), true); err != nil {
		t.Fatal(err)
	}
	if fixture.client.count() != 3 || fixture.client.requests[2].ReduceOnly {
		t.Fatal("explicit start did not open a new first lot")
	}
}

func TestLegacyGridResetRefusesAnyMismatchWithoutWriting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture, _, reset := stuckLongGrid(ctx, t)
	before := readLegacyGridRows(ctx, t, fixture)
	cases := map[string]func(*LegacyGridReset){
		"control version":   func(r *LegacyGridReset) { r.ControlVersion++ },
		"revision":          func(r *LegacyGridReset) { r.Revision++ },
		"instance key":      func(r *LegacyGridReset) { r.InstanceKey = "another-grid" },
		"account":           func(r *LegacyGridReset) { r.FundID++ },
		"symbol":            func(r *LegacyGridReset) { r.Symbol = "ETHUSDT" },
		"next sequence":     func(r *LegacyGridReset) { r.NextSequence++ },
		"stop action":       func(r *LegacyGridReset) { r.StopActionID-- },
		"stop client":       func(r *LegacyGridReset) { r.StopClientID = "deer_other" },
		"stop order":        func(r *LegacyGridReset) { r.StopOrderID = "1" },
		"malformed order":   func(r *LegacyGridReset) { r.StopOrderID = "01" },
		"lot quantity":      func(r *LegacyGridReset) { r.Lots[0].Quantity = "2" },
		"lot entry price":   func(r *LegacyGridReset) { r.Lots[0].EntryPrice = "1" },
		"lot sequence":      func(r *LegacyGridReset) { r.Lots[0].Sequence++ },
		"extra lot":         func(r *LegacyGridReset) { r.Lots = append(r.Lots, r.Lots[0]) },
		"missing lots":      func(r *LegacyGridReset) { r.Lots = nil },
		"short request id":  func(r *LegacyGridReset) { r.RequestID = "short" },
		"missing instance":  func(r *LegacyGridReset) { r.InstanceID = 0 },
		"malformed decimal": func(r *LegacyGridReset) { r.Lots[0].Quantity = "1e3" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			changed := reset
			changed.Lots = append([]LegacyGridLot(nil), reset.Lots...)
			mutate(&changed)
			if _, err := ResetLegacyGrid(ctx, fixture.setup.db, changed, true); err == nil {
				t.Fatal("mismatched approval applied")
			}
			if !before.equal(readLegacyGridRows(ctx, t, fixture)) {
				t.Fatal("refused reset wrote")
			}
		})
	}
	// A grid that is not stuck on this stop is refused too.
	if err := fixture.setup.db.WithContext(ctx).Model(&execution.LongGridRuntime{}).Where("id = ?", before.runtime.Id).Update("State", longgrid.Running).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := ResetLegacyGrid(ctx, fixture.setup.db, reset, true); !errors.Is(err, ErrLegacyGridMismatch) {
		t.Fatalf("running grid reset = %v", err)
	}
	if err := fixture.setup.db.WithContext(ctx).Model(&execution.LongGridRuntime{}).Where("id = ?", before.runtime.Id).Update("State", longgrid.Stopping).Error; err != nil {
		t.Fatal(err)
	}
	restored := readLegacyGridRows(ctx, t, fixture)
	// Another open action besides the approved stop is refused.
	other := proto.CloneOf(before.actions[0])
	other.Id, other.Sequence, other.ClientId, other.State = 0, before.runtime.NextSequence, "deer_legacy_extra_action", longgrid.Dispatched
	if err := fixture.setup.db.WithContext(ctx).Model(&execution.LongGridAction{}).Create(other).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := ResetLegacyGrid(ctx, fixture.setup.db, reset, true); !errors.Is(err, ErrLegacyGridMismatch) {
		t.Fatalf("reset with another open action = %v", err)
	}
	after := readLegacyGridRows(ctx, t, fixture)
	if !proto.Equal(restored.runtime, after.runtime) || !proto.Equal(restored.control, after.control) || restored.versions != after.versions {
		t.Fatal("refused reset wrote")
	}
}

func TestLegacyGridVenueCheckRequiresFlatVenueWithoutTheStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture, _, reset := stuckLongGrid(ctx, t)
	if err := VerifyLegacyGridVenue(ctx, fixture.client, reset, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	check := func(name string, mutate, restore func()) {
		t.Helper()
		fixture.client.mu.Lock()
		mutate()
		fixture.client.mu.Unlock()
		if err := VerifyLegacyGridVenue(ctx, fixture.client, reset, time.Millisecond); !errors.Is(err, ErrLegacyGridVenue) {
			t.Fatalf("%s: %v", name, err)
		}
		fixture.client.mu.Lock()
		restore()
		fixture.client.mu.Unlock()
	}
	check("position", func() {
		fixture.client.snapshot.Positions = []*common.VenuePosition{{Symbol: reset.Symbol, PositionId: "actual-long-position", SignedQuantity: "1", EntryPrice: "100", Leverage: "10"}}
	}, func() { fixture.client.snapshot.Positions = nil })
	check("open order", func() {
		fixture.client.snapshot.Orders = []*common.VenueOrder{{OrderId: "7", ClientId: "deer_open", Side: "BUY", Price: "90", Quantity: "1", ExecutedQuantity: "0", Status: "NEW"}}
	}, func() { fixture.client.snapshot.Orders = nil })
	check("venue knows the stop", func() { fixture.client.hideHistory = false }, func() { fixture.client.hideHistory = true })
	if err := VerifyLegacyGridVenue(ctx, fixture.client, reset, time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyGridResetSerializesWithTheRunningGrid(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture, runtime, reset := stuckLongGrid(ctx, t)
	// The live grid loop keeps evaluating while the one-off command resets.
	var group sync.WaitGroup
	errs := make(chan error, 64)
	started := make(chan struct{})
	group.Go(func() {
		close(started)
		for range 32 {
			if _, err := runtime.evaluateLongGrid(ctx, fixture.book(), true); err != nil && !errors.Is(err, longgrid.ErrInvalid) {
				errs <- err
			}
		}
	})
	<-started
	if _, err := ResetLegacyGrid(ctx, fixture.setup.db, reset, true); err != nil {
		t.Fatal(err)
	}
	group.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if fixture.client.count() != 2 {
		t.Fatal("grid traded around the reset")
	}
	state := readLegacyGridRows(ctx, t, fixture).runtime
	if state.State != longgrid.Stopped || state.StopActionId != nil || len(state.GetLots().GetItems()) != 0 {
		t.Fatalf("runtime = %v", state)
	}
}
