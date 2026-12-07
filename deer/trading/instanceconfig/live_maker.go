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

// LiveMakerEdit reports whether an update changes nothing but the market-maker
// algorithm parameters (depth, quantity fraction, replacement fraction and
// bridge slots). Running processes read those values on every control
// refresh, so such an edit keeps the revision and needs no restart. Execution
// parameters, schema and every other section still require a stopped
// instance, a new revision and an explicit restart.
func LiveMakerEdit(template string, current, next *commonv1.StrategyInstanceParameters) bool {
	if domain.StrategyTemplate(template) != domain.StrategyTemplateMarketMaker ||
		current.GetMarketMaker() == nil || next.GetMarketMaker() == nil {
		return false
	}
	others := proto.CloneOf(next)
	others.MarketMaker = current.MarketMaker
	return proto.Equal(others, current)
}

// CurrentMaker returns the current market-maker parameters of a running
// instance bound to revision. It returns nil when the instance is stopped,
// archived or no longer at that revision; callers treat that as inactive.
func CurrentMaker(ctx context.Context, db *gorm.DB, id, revision int64) (*commonv1.DepthMakerParameters, error) {
	if validContext(ctx) != nil || db == nil || id <= 0 {
		return nil, ErrInvalid
	}
	var row model.StrategyInstance
	err := fresh(ctx, db).Model(&model.StrategyInstance{}).Select("parameters").
		Where("id = ? AND revision = ? AND desired_running = ? AND delete_at IS NULL", id, revision, true).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	maker := row.Parameters.GetMarketMaker()
	if maker == nil || !validMaker(maker) {
		return nil, ErrInvalid
	}
	return maker, nil
}
