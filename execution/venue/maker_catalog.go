package venue

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"github.com/hmlax/muskdeer/deer/logging"
	commonmodel "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	model "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/strategyregistry"
)

const (
	makerCatalogInterval   = 250 * time.Millisecond
	makerCatalogReadTime   = time.Second
	makerCatalogMaxAge     = 2 * time.Second
	makerCatalogPayloadAge = time.Minute
	makerCatalogComponent  = "maker_catalog"
)

// These are read DTOs over the generated models, never persistence models.
// xmin identifies the observed PostgreSQL row version even when an offline
// writer changes a field without incrementing its business revision.
type catalogVersion struct {
	ID         int64  `gorm:"column:id"`
	Generation string `gorm:"column:row_generation"`
}

type catalogTemplate struct {
	*model.StrategyTemplate `gorm:"embedded"`
	Generation              string `gorm:"column:row_generation"`
}

type catalogInstrument struct {
	*commonmodel.Instrument `gorm:"embedded"`
	Generation              string `gorm:"column:row_generation"`
}

type makerCatalogSnapshot struct {
	bindings    map[int64]*model.StrategyInstance
	templates   map[int64]*catalogTemplate
	instruments map[int64]*catalogInstrument
	validUntil  time.Time
	loadedAt    time.Time
}

// One execution lifecycle owns refresh. Published maps and model values are
// immutable; SDK authorization still checks live row generations per wave.
type makerCatalog struct {
	db        *gorm.DB
	ids       []int64
	refreshMu sync.Mutex
	current   atomic.Pointer[makerCatalogSnapshot]
}

func newMakerCatalog(db *gorm.DB, ids []int64) *makerCatalog {
	return &makerCatalog{
		db:  db,
		ids: append([]int64(nil), ids...),
	}
}

func (c *makerCatalog) refresh(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	started := time.Now()
	var next *makerCatalogSnapshot
	err := c.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		next, err = c.readSnapshot(ctx, tx)
		return err
	}, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		c.current.Store(nil)
		return err
	}
	next.validUntil = started.Add(makerCatalogMaxAge)
	c.current.Store(next)
	return nil
}

func (c *makerCatalog) readSnapshot(ctx context.Context, tx *gorm.DB) (*makerCatalogSnapshot, error) {
	previous := c.current.Load()
	bindings := make(map[int64]*model.StrategyInstance)
	if previous != nil {
		bindings = previous.bindings
	} else {
		var rows []*model.StrategyInstance
		if err := tx.WithContext(ctx).Model(&model.StrategyInstance{}).Where("id IN ? AND delete_at IS NULL", c.ids).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			bindings[row.Id] = row
		}
	}
	templateIDs, instrumentIDs := catalogIDs(bindings)
	var templateVersions, instrumentVersions []catalogVersion
	if err := tx.WithContext(ctx).Model(&model.StrategyTemplate{}).Select("id, xmin::text AS row_generation").Where("id IN ? AND delete_at IS NULL", templateIDs).Find(&templateVersions).Error; err != nil {
		return nil, err
	}
	if err := tx.WithContext(ctx).Model(&commonmodel.Instrument{}).Select("id, xmin::text AS row_generation").Where("id IN ? AND delete_at IS NULL", instrumentIDs).Find(&instrumentVersions).Error; err != nil {
		return nil, err
	}
	if previous != nil && time.Since(previous.loadedAt) < makerCatalogPayloadAge && sameCatalogVersions(previous, templateVersions, instrumentVersions) {
		return &makerCatalogSnapshot{
			bindings:    bindings,
			templates:   previous.templates,
			instruments: previous.instruments,
			loadedAt:    previous.loadedAt,
		}, nil
	}
	return loadCatalogSnapshot(ctx, tx, bindings, templateIDs, instrumentIDs)
}

func catalogIDs(bindings map[int64]*model.StrategyInstance) ([]int64, []int64) {
	templates, instruments := make(map[int64]bool), make(map[int64]bool)
	var templateIDs, instrumentIDs []int64
	for _, row := range bindings {
		if !templates[row.TemplateId] {
			templateIDs = append(templateIDs, row.TemplateId)
			templates[row.TemplateId] = true
		}
		if !instruments[row.InstrumentId] {
			instrumentIDs = append(instrumentIDs, row.InstrumentId)
			instruments[row.InstrumentId] = true
		}
	}
	return templateIDs, instrumentIDs
}

func sameCatalogVersions(previous *makerCatalogSnapshot, templates, instruments []catalogVersion) bool {
	if len(templates) != len(previous.templates) || len(instruments) != len(previous.instruments) {
		return false
	}
	for _, row := range templates {
		if old := previous.templates[row.ID]; old == nil || old.Generation != row.Generation {
			return false
		}
	}
	for _, row := range instruments {
		if old := previous.instruments[row.ID]; old == nil || old.Generation != row.Generation {
			return false
		}
	}
	return true
}

func loadCatalogSnapshot(ctx context.Context, tx *gorm.DB, bindings map[int64]*model.StrategyInstance, templateIDs, instrumentIDs []int64) (*makerCatalogSnapshot, error) {
	var templates []*catalogTemplate
	var instruments []*catalogInstrument
	if err := tx.WithContext(ctx).Model(&model.StrategyTemplate{}).Select("strategy_templates.*, xmin::text AS row_generation").Where("id IN ? AND delete_at IS NULL", templateIDs).Find(&templates).Error; err != nil {
		return nil, err
	}
	if err := tx.WithContext(ctx).Model(&commonmodel.Instrument{}).Select("instruments.*, xmin::text AS row_generation").Where("id IN ? AND delete_at IS NULL", instrumentIDs).Find(&instruments).Error; err != nil {
		return nil, err
	}
	result := &makerCatalogSnapshot{
		bindings:    bindings,
		templates:   make(map[int64]*catalogTemplate, len(templates)),
		instruments: make(map[int64]*catalogInstrument, len(instruments)),
		loadedAt:    time.Now(),
	}
	for _, row := range templates {
		result.templates[row.Id] = row
	}
	for _, row := range instruments {
		result.instruments[row.Id] = row
	}
	return result, nil
}

func (c *makerCatalog) selection(id, revision int64, profile *common.VenueProfilePolicy) (*model.StrategyInstance, *catalogTemplate, *catalogInstrument, error) {
	snapshot := c.current.Load()
	if snapshot == nil || !time.Now().Before(snapshot.validUntil) {
		return nil, nil, nil, native.ErrInvalid
	}
	row := snapshot.bindings[id]
	if row == nil || row.Revision != revision {
		return nil, nil, nil, native.ErrInvalid
	}
	template, instrument := snapshot.templates[row.TemplateId], snapshot.instruments[row.InstrumentId]
	if template == nil || instrument == nil || template.StrategyTemplate == nil || instrument.Instrument == nil ||
		!template.Enabled || template.Revision != row.TemplateRevision || template.StrategyType != string(domain.StrategyTemplateMarketMaker) || template.Implementation != strategyregistry.ImplementationMaker ||
		instrument.Symbol != profile.Symbol || instrument.Status != domain.InstrumentStatusTrading || template.Generation == "" || instrument.Generation == "" {
		return nil, nil, nil, native.ErrInvalid
	}
	if !sameCatalogRule(instrument.PriceTick, profile.PriceTick) || !sameCatalogRule(instrument.QuantityStep, profile.QuantityStep) {
		return nil, nil, nil, native.ErrInvalid
	}
	return row, template, instrument, nil
}

func sameCatalogRule(left, right string) bool {
	a, e1 := native.Value(left, false, false)
	b, e2 := native.Value(right, false, false)
	return e1 == nil && e2 == nil && a.Equal(b)
}

func (c *makerCatalog) watch(ctx context.Context, logger *logging.Logger) error {
	failed := false
	for native.Wait(ctx, makerCatalogInterval) == nil {
		work, cancel := context.WithTimeout(ctx, makerCatalogReadTime)
		err := c.refresh(work)
		cancel()
		if err != nil && !failed && ctx.Err() == nil && logger != nil {
			if logErr := logger.LogAttrs(ctx, slog.LevelWarn, native.StateRecovering, slog.String("component", makerCatalogComponent)); logErr != nil {
				return logErr
			}
		}
		failed = err != nil
	}
	return ctx.Err()
}
