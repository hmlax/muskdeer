package venue

import (
	"context"
	"time"

	"gorm.io/gorm"

	model "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
)

const washControlAge = 2 * time.Second

type washControl struct {
	active   bool
	observed time.Time
}

// refreshWashControls reads all current WashTrade enable/revision flags in
// one query; the trade path only reads the stored flags.
func refreshWashControls(ctx context.Context, db *gorm.DB, children []*Runtime) error {
	ids := make([]int64, 0, len(children))
	for _, child := range children {
		ids = append(ids, child.cfg.InstanceID)
	}
	var rows []*model.StrategyInstance
	err := db.WithContext(ctx).Model(&model.StrategyInstance{}).
		Select("strategy_instances.id, strategy_instances.revision").
		Joins("JOIN strategy_templates AS template ON template.id = strategy_instances.template_id AND template.revision = strategy_instances.template_revision AND template.enabled AND template.delete_at IS NULL").
		Joins("JOIN instruments AS instrument ON instrument.id = strategy_instances.instrument_id AND instrument.delete_at IS NULL").
		Where("strategy_instances.id IN ? AND strategy_instances.desired_running AND strategy_instances.delete_at IS NULL", ids).
		Where("strategy_instances.template = ? AND template.strategy_type = strategy_instances.template AND template.implementation = strategy_instances.implementation AND instrument.status = ?", domain.StrategyTemplateWashTrade, domain.InstrumentStatusTrading).
		Find(&rows).Error
	current := make(map[int64]int64, len(rows))
	if err == nil {
		for _, row := range rows {
			current[row.Id] = row.Revision
		}
	}
	now := time.Now()
	for _, child := range children {
		child.washControl.Store(&washControl{
			active:   err == nil && current[child.cfg.InstanceID] == child.cfg.Revision,
			observed: now,
		})
	}
	return err
}
