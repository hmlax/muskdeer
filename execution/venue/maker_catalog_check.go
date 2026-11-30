package venue

import (
	"context"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	model "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/strategyregistry"
)

func (r *Runtime) checkMakerAdmissionConfig(ctx context.Context, profile *common.VenueProfilePolicy) error {
	if r.catalog == nil {
		return r.checkDirectQuoteConfig(ctx, profile)
	}
	return r.checkCatalogConfig(ctx, profile, false)
}

func (r *Runtime) checkCatalogConfig(ctx context.Context, profile *common.VenueProfilePolicy, sending bool) error {
	row, template, instrument, err := r.catalog.selection(r.cfg.InstanceID, r.cfg.Revision, profile)
	if err != nil {
		return err
	}
	query := r.db.WithContext(ctx).Model(&model.StrategyInstance{}).
		Where("id = ? AND revision = ? AND desired_running AND delete_at IS NULL", r.cfg.InstanceID, r.cfg.Revision).
		Where("account_id = ? AND market_data_source = ? AND template = ? AND implementation = ?", AccountID(profile.UserId, profile.FundId), native.Source, domain.StrategyTemplateMarketMaker, strategyregistry.ImplementationMaker).
		Where("template_id = ? AND template_revision = ? AND instrument_id = ?", row.TemplateId, row.TemplateRevision, row.InstrumentId)
	if sending {
		// Cache values alone never authorize a wave. These narrow, current
		// generation/state probes also reject writes without a revision bump.
		query = query.Where("EXISTS (SELECT 1 FROM strategy_templates WHERE id = ? AND xmin::text = ? AND revision = ? AND enabled AND delete_at IS NULL)", template.Id, template.Generation, row.TemplateRevision).
			Where("EXISTS (SELECT 1 FROM instruments WHERE id = ? AND xmin::text = ? AND status = ? AND delete_at IS NULL)", instrument.Id, instrument.Generation, domain.InstrumentStatusTrading)
	}
	var active int64
	if err := query.Count(&active).Error; err != nil {
		return err
	}
	if active != 1 {
		return native.ErrInvalid
	}
	return nil
}
