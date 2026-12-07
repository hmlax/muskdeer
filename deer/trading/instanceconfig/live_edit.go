package instanceconfig

import (
	"context"
	"errors"

	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	model "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
)

// LiveEdit reports whether an update changes only values that running
// processes read on every control refresh: the execution timing (poll
// interval, operation timeout, lease TTL), the whole market-maker, grid and
// long-grid sections, and the WashTrade quantity cap, quantity fraction and
// interval. Such an edit keeps the revision and needs no restart. Adding or
// removing a section, the leverage snapshot, the schema version and the
// WashTrade mode, development flag, run and quotas still need a new revision.
func LiveEdit(current, next *commonv1.StrategyInstanceParameters) bool {
	if current == nil || next == nil ||
		(current.Execution == nil) != (next.Execution == nil) ||
		(current.MarketMaker == nil) != (next.MarketMaker == nil) ||
		(current.Grid == nil) != (next.Grid == nil) ||
		(current.LongGrid == nil) != (next.LongGrid == nil) ||
		(current.WashTrade == nil) != (next.WashTrade == nil) {
		return false
	}
	fixed := proto.CloneOf(next)
	fixed.MarketMaker, fixed.Grid, fixed.LongGrid = current.MarketMaker, current.Grid, current.LongGrid
	if fixed.Execution != nil {
		fixed.Execution.PollIntervalMs = current.Execution.PollIntervalMs
		fixed.Execution.OperationTimeoutMs = current.Execution.OperationTimeoutMs
		fixed.Execution.LeaseTtlMs = current.Execution.LeaseTtlMs
	}
	if fixed.WashTrade != nil {
		fixed.WashTrade.Quantity = current.WashTrade.Quantity
		fixed.WashTrade.QuantityFraction = current.WashTrade.QuantityFraction
		fixed.WashTrade.IntervalMs = current.WashTrade.IntervalMs
	}
	return proto.Equal(fixed, current)
}

// MakerLadderEdit reports whether an update changes a market maker's ladder
// parameters, which must pass the same ladder check as a start while running.
func MakerLadderEdit(template string, current, next *commonv1.StrategyInstanceParameters) bool {
	return domain.StrategyTemplate(template) == domain.StrategyTemplateMarketMaker && !proto.Equal(current.GetMarketMaker(), next.GetMarketMaker())
}

// CurrentParameters returns the current, validated parameters of a running
// instance bound to revision. It returns nil when the instance is stopped,
// archived or no longer at that revision; callers treat that as inactive and
// keep the values they already hold.
func CurrentParameters(ctx context.Context, db *gorm.DB, id, revision int64) (*commonv1.StrategyInstanceParameters, error) {
	if validContext(ctx) != nil || db == nil || id <= 0 {
		return nil, ErrInvalid
	}
	var row model.StrategyInstance
	err := fresh(ctx, db).Model(&model.StrategyInstance{}).Select("template", "implementation", "parameters").
		Where("id = ? AND revision = ? AND desired_running = ? AND delete_at IS NULL", id, revision, true).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if Validate(domain.StrategyTemplate(row.Template), row.Implementation, row.Parameters) != nil {
		return nil, ErrInvalid
	}
	return row.Parameters, nil
}

// CurrentMaker returns the current market-maker parameters of a running
// instance bound to revision, or nil when it is not running at that revision.
func CurrentMaker(ctx context.Context, db *gorm.DB, id, revision int64) (*commonv1.DepthMakerParameters, error) {
	parameters, err := CurrentParameters(ctx, db, id, revision)
	if err != nil || parameters == nil {
		return nil, err
	}
	if parameters.MarketMaker == nil {
		return nil, ErrInvalid
	}
	return parameters.MarketMaker, nil
}

// CurrentParametersFor reads, in one query, the current validated parameters
// of every listed instance that is running at its given revision. Instances
// that are stopped, archived, at another revision or invalid are omitted;
// callers keep the values they already hold for them.
func CurrentParametersFor(ctx context.Context, db *gorm.DB, revisions map[int64]int64) (map[int64]*commonv1.StrategyInstanceParameters, error) {
	if validContext(ctx) != nil || db == nil {
		return nil, ErrInvalid
	}
	ids := make([]int64, 0, len(revisions))
	for id := range revisions {
		ids = append(ids, id)
	}
	result := make(map[int64]*commonv1.StrategyInstanceParameters, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	var rows []*model.StrategyInstance
	if err := fresh(ctx, db).Model(&model.StrategyInstance{}).Select("id", "revision", "template", "implementation", "parameters").
		Where("id IN ? AND desired_running = ? AND delete_at IS NULL", ids, true).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		if revisions[row.Id] != row.Revision || Validate(domain.StrategyTemplate(row.Template), row.Implementation, row.Parameters) != nil {
			continue
		}
		result[row.Id] = row.Parameters
	}
	return result, nil
}
