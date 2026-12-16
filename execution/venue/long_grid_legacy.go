package venue

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	commonmodel "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	model "github.com/hmlax/muskdeer/deer/pb/execution/model/v1"
	strategy "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
	"github.com/hmlax/muskdeer/deer/trading/longgrid"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/strategyregistry"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

var (
	// ErrLegacyGridMismatch means the stored grid is not exactly the approved one.
	ErrLegacyGridMismatch = errors.New("legacy grid state does not match the approval")
	// ErrLegacyGridVenue means the venue is not flat or still knows the stop order.
	ErrLegacyGridVenue = errors.New("legacy grid venue is not flat or knows the stop")
)

// LegacyGridResetSubject marks the instance history entry a reset appends.
const LegacyGridResetSubject = "LEGACY_GRID_RESET"

const maximumLegacyGridLots = 64

// LegacyGridLot is one recorded lot the approval expects, exactly as stored.
type LegacyGridLot struct {
	Sequence   int64  `json:"sequence"`
	Quantity   string `json:"quantity"`
	EntryPrice string `json:"entry_price"`
}

// LegacyGridReset approves releasing one long grid stuck STOPPING on a
// stop-loss whose outcome this venue can never report: the action was sent on
// another venue (data copied between environments), so it is absent here and
// absence is never proof of a terminal outcome. StopOrderID is empty when the
// acknowledgement was lost. Every field must equal the stored grid, or nothing
// is written.
type LegacyGridReset struct {
	RequestID      string          `json:"request_id"`
	InstanceID     int64           `json:"instance_id"`
	InstanceKey    string          `json:"instance_key"`
	Revision       int64           `json:"revision"`
	ControlVersion int64           `json:"control_version"`
	UserID         int64           `json:"user_id"`
	FundID         int64           `json:"fund_id"`
	Symbol         string          `json:"symbol"`
	NextSequence   int64           `json:"next_sequence"`
	StopActionID   int64           `json:"stop_action_id"`
	StopClientID   string          `json:"stop_client_id"`
	StopOrderID    string          `json:"stop_order_id"`
	Lots           []LegacyGridLot `json:"lots"`
}

// LegacyGridResult reports a preview or an applied reset.
type LegacyGridResult struct {
	Applied        bool
	DesiredRunning bool
	ControlVersion int64
}

func (r LegacyGridReset) valid() bool {
	if len(r.RequestID) < 16 || len(r.RequestID) > 128 || r.InstanceID <= 0 || r.InstanceKey == "" || r.Revision <= 0 || r.ControlVersion <= 0 ||
		r.UserID <= 0 || r.FundID <= 0 || !native.Symbol(r.Symbol) || r.NextSequence <= 0 || r.StopActionID <= 0 || r.StopClientID == "" ||
		len(r.Lots) == 0 || len(r.Lots) > maximumLegacyGridLots {
		return false
	}
	if r.StopOrderID != "" {
		if id, err := strconv.ParseUint(r.StopOrderID, 10, 64); err != nil || id == 0 || strconv.FormatUint(id, 10) != r.StopOrderID {
			return false
		}
	}
	for _, lot := range r.Lots {
		if _, err := domain.ParseLedgerDecimal(lot.Quantity, false, false); err != nil {
			return false
		}
		if _, err := domain.ParseLedgerDecimal(lot.EntryPrice, false, false); err != nil {
			return false
		}
	}
	return true
}

// VerifyLegacyGridVenue requires two observations, pause apart, with no
// position and no open order, and an order history that knows neither the
// stop's order ID nor its client ID. It reads only.
func VerifyLegacyGridVenue(ctx context.Context, client gateway.LongGridClient, reset LegacyGridReset, pause time.Duration) error {
	if client == nil || !reset.valid() {
		return ErrInvalidConfig
	}
	scope := gateway.Scope{UserID: reset.UserID, FundID: reset.FundID, Symbol: reset.Symbol}
	var precision int32
	for read := range 2 {
		if read > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pause):
			}
		}
		observation, err := client.ReadGrid(ctx, scope)
		if err != nil {
			return err
		}
		if observation == nil || observation.Snapshot == nil {
			return ErrInvalidSnapshot
		}
		snapshot := observation.Snapshot
		if snapshot.GetScope().GetUserId() != reset.UserID || snapshot.GetScope().GetFundId() != reset.FundID || snapshot.GetScope().GetSymbol() != reset.Symbol {
			return ErrInvalidSnapshot
		}
		quantity, _, _, err := longgrid.Position(snapshot)
		if err != nil {
			return err
		}
		if !quantity.IsZero() || len(snapshot.GetOrders()) != 0 {
			return ErrLegacyGridVenue
		}
		precision = observation.BasePrecision
	}
	// A lost acknowledgement leaves no order ID; the client ID search is the
	// venue's own bounded history lookup for that case.
	lookups := []uint64{0}
	if reset.StopOrderID != "" {
		orderID, _ := strconv.ParseUint(reset.StopOrderID, 10, 64)
		lookups = append(lookups, orderID)
	}
	for _, id := range lookups {
		order, err := client.FindGridOrder(ctx, scope, reset.StopClientID, id, precision)
		if err == nil || order != nil {
			return ErrLegacyGridVenue
		}
		if !errors.Is(err, domain.ErrOutcomeUnknown) {
			return err
		}
	}
	return nil
}

// ResetLegacyGrid checks the approval against the stored grid under the same
// locks the grid takes and, with apply, stops the instance through the audited
// management path and releases the grid as a completed stop-loss would: state
// STOPPED, no lots, halted at the new control version. The unresolved stop
// keeps its original identity and UNKNOWN outcome. Without apply it only
// checks. Any difference returns ErrLegacyGridMismatch and writes nothing.
func ResetLegacyGrid(ctx context.Context, db *gorm.DB, reset LegacyGridReset, apply bool) (*LegacyGridResult, error) {
	if db == nil || ctx == nil || !reset.valid() {
		return nil, ErrInvalidConfig
	}
	result := &LegacyGridResult{}
	err := gridDB(ctx, db).Model(&model.LongGridRuntime{}).Transaction(func(tx *gorm.DB) error {
		control := &strategy.StrategyInstance{}
		if err := gridDB(ctx, tx).Model(&strategy.StrategyInstance{}).Where("id = ? AND delete_at IS NULL", reset.InstanceID).Clauses(clause.Locking{Strength: "UPDATE"}).Take(control).Error; err != nil {
			return errors.Join(ErrLegacyGridMismatch, err)
		}
		if control.InstanceKey != reset.InstanceKey || control.Implementation != strategyregistry.ImplementationLongGrid || control.Revision != reset.Revision ||
			control.RequestedConfigVersion != reset.ControlVersion || control.AccountId != AccountID(reset.UserID, reset.FundID) {
			return ErrLegacyGridMismatch
		}
		instrument := &commonmodel.Instrument{}
		if err := gridDB(ctx, tx).Model(&commonmodel.Instrument{}).Where("id = ? AND delete_at IS NULL", control.InstrumentId).Take(instrument).Error; err != nil {
			return err
		}
		if instrument.Symbol != reset.Symbol {
			return ErrLegacyGridMismatch
		}
		state, err := lockGridCursor(ctx, tx, reset.InstanceID)
		if err != nil {
			return errors.Join(ErrLegacyGridMismatch, err)
		}
		if state.State != longgrid.Stopping || state.PendingActionId != nil || state.StopActionId == nil || *state.StopActionId != reset.StopActionID ||
			state.NextSequence != reset.NextSequence || state.Revision != reset.Revision || !sameLegacyLots(state.GetLots(), reset.Lots) {
			return ErrLegacyGridMismatch
		}
		if err := checkLegacyStop(ctx, tx, reset); err != nil {
			return err
		}
		result.DesiredRunning, result.ControlVersion = control.DesiredRunning, control.RequestedConfigVersion
		if !apply {
			return nil
		}
		if control.DesiredRunning {
			control, err = instanceconfig.ManageConfigured(ctx, tx, instanceconfig.ManagementWrite{
				Operation:              instanceconfig.ManagementStop,
				Subject:                LegacyGridResetSubject,
				RequestID:              reset.RequestID,
				ID:                     control.Id,
				ExpectedRevision:       control.Revision,
				ExpectedControlVersion: control.RequestedConfigVersion,
			})
			if err != nil {
				return err
			}
		}
		state.State = longgrid.Stopped
		state.Lots = &common.LongGridLots{}
		state.StopActionId = nil
		state.HaltedControlVersion = control.RequestedConfigVersion
		if err := saveGridCursor(ctx, tx, state); err != nil {
			return err
		}
		result.Applied, result.DesiredRunning, result.ControlVersion = true, control.DesiredRunning, control.RequestedConfigVersion
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// checkLegacyStop requires the approved stop to be the grid's only open
// action: an UNKNOWN full stop-loss sell with the approved identity, sent at
// the sequence just before the cursor's next one, for the recorded lots.
func checkLegacyStop(ctx context.Context, tx *gorm.DB, reset LegacyGridReset) error {
	var stop model.LongGridAction
	if err := gridDB(ctx, tx).Model(&model.LongGridAction{}).Where("id = ? AND instance_id = ? AND delete_at IS NULL", reset.StopActionID, reset.InstanceID).Take(&stop).Error; err != nil {
		return errors.Join(ErrLegacyGridMismatch, err)
	}
	quantity, err := domain.ParseLedgerDecimal(stop.Quantity, false, false)
	if err != nil {
		return ErrLegacyGridMismatch
	}
	total := decimal.Zero
	for _, lot := range reset.Lots {
		value, _ := domain.ParseLedgerDecimal(lot.Quantity, false, false)
		total = total.Add(value)
	}
	if stop.Kind != longgrid.StopLoss || stop.Side != string(domain.SideSell) || stop.State != longgrid.Unknown || stop.ClientId != reset.StopClientID ||
		stop.OrderId != reset.StopOrderID || stop.Sequence != reset.NextSequence-1 || stop.Revision != reset.Revision || !quantity.Equal(total) {
		return ErrLegacyGridMismatch
	}
	var open int64
	if err := gridDB(ctx, tx).Model(&model.LongGridAction{}).Where("instance_id = ? AND delete_at IS NULL AND state IN ?", reset.InstanceID,
		[]string{longgrid.Dispatched, longgrid.Acknowledged, longgrid.Unknown}).Count(&open).Error; err != nil {
		return err
	}
	if open != 1 {
		return ErrLegacyGridMismatch
	}
	return nil
}

func sameLegacyLots(lots *common.LongGridLots, expected []LegacyGridLot) bool {
	items := lots.GetItems()
	if len(items) != len(expected) {
		return false
	}
	for i, lot := range items {
		quantity, e1 := domain.ParseLedgerDecimal(lot.Quantity, false, false)
		entry, e2 := domain.ParseLedgerDecimal(lot.EntryPrice, false, false)
		wantQuantity, e3 := domain.ParseLedgerDecimal(expected[i].Quantity, false, false)
		wantEntry, e4 := domain.ParseLedgerDecimal(expected[i].EntryPrice, false, false)
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || lot.Sequence != expected[i].Sequence || !quantity.Equal(wantQuantity) || !entry.Equal(wantEntry) {
			return false
		}
	}
	return true
}
