//go:build integration

package venue

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	commonmodel "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	model "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
)

func warmMakerCatalog(ctx context.Context, t *testing.T, setup *currentStateTest) *makerCatalog {
	t.Helper()
	catalog := newMakerCatalog(setup.db, []int64{setup.instance.Id})
	if err := catalog.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	setup.runtime.catalog = catalog
	return catalog
}

func TestMakerCatalogAdmissionUsesSnapshotAndWaveChecksCurrentGeneration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	setup := makerAdmissionSetup(ctx, t)
	warmMakerCatalog(ctx, t, setup)
	var catalogSQL atomic.Int64
	if err := setup.db.Callback().Query().After("gorm:query").Register("observe_catalog_admission", func(tx *gorm.DB) {
		sql := tx.Statement.SQL.String()
		if strings.Contains(sql, "strategy_templates") || strings.Contains(sql, "instruments") {
			catalogSQL.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := setup.runtime.checkMakerAdmissionConfig(ctx, setup.profile); err != nil {
		t.Fatal(err)
	}
	if catalogSQL.Load() != 0 {
		t.Fatal("admission reread catalog metadata instead of its versioned snapshot")
	}
	if err := setup.runtime.checkDirectQuoteConfig(ctx, setup.profile); err != nil || catalogSQL.Load() != 1 {
		t.Fatalf("wave skipped its authoritative generation probe: reads=%d err=%v", catalogSQL.Load(), err)
	}
}

func TestMakerOldCatalogCannotAuthorizeNextSDKWave(t *testing.T) {
	for _, change := range []string{"template_disable", "instrument_halt", "template_revision", "instrument_version", "unversioned_metadata_write", "instance_stop"} {
		t.Run(change, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			runtime, cycle, client, setup := batchQuoteSetup(ctx, t, 8)
			warmMakerCatalog(ctx, t, setup)
			var err error
			switch change {
			case "template_disable":
				err = advanceCatalogTestTemplate(ctx, setup, true)
			case "instrument_halt":
				err = setup.db.WithContext(ctx).Model(&commonmodel.Instrument{}).Where("id = ?", setup.instance.InstrumentId).UpdateColumn("status", domain.InstrumentStatusHalted).Error
			case "template_revision":
				err = advanceCatalogTestTemplate(ctx, setup, false)
			case "instrument_version":
				err = setup.db.WithContext(ctx).Model(&commonmodel.Instrument{}).Where("id = ?", setup.instance.InstrumentId).UpdateColumn("metadata_version", 2).Error
			case "unversioned_metadata_write":
				err = setup.db.WithContext(ctx).Model(&commonmodel.Instrument{}).Where("id = ?", setup.instance.InstrumentId).UpdateColumn("base_asset", "CHANGED").Error
			case "instance_stop":
				_, err = instanceconfig.ManageConfigured(ctx, setup.db, instanceconfig.ManagementWrite{
					Operation:              instanceconfig.ManagementStop,
					Subject:                "catalog-stop-test",
					RequestID:              "catalog-stop-test-request",
					ID:                     setup.instance.Id,
					ExpectedRevision:       setup.instance.Revision,
					ExpectedControlVersion: setup.instance.RequestedConfigVersion,
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			cycle.budget = setup.budget
			close(client.release)
			if err := runtime.fillQuoteDepth(ctx, cycle); err == nil || client.calls.Load() != 0 {
				t.Fatalf("old catalog sent after %s: SDK calls=%d err=%v", change, client.calls.Load(), err)
			}
		})
	}
}

// The real schema requires template revision changes and instance rebinding in
// one transaction. Tests retain that constraint instead of disabling its guard.
func advanceCatalogTestTemplate(ctx context.Context, setup *currentStateTest, disable bool) error {
	return setup.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		updates := map[string]any{"revision": setup.instance.TemplateRevision + 1}
		if disable {
			updates["enabled"] = false
		}
		if err := tx.Model(&model.StrategyTemplate{}).Where("id = ?", setup.instance.TemplateId).Updates(updates).Error; err != nil {
			return err
		}
		return tx.Model(&model.StrategyInstance{}).Where("id = ?", setup.instance.Id).Updates(map[string]any{
			"template_revision": setup.instance.TemplateRevision + 1,
			"revision":          setup.instance.Revision + 1,
		}).Error
	})
}

func TestMakerCatalogRefreshFailureWithdrawsSnapshotAndRecovers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	setup := makerAdmissionSetup(ctx, t)
	catalog := warmMakerCatalog(ctx, t, setup)
	failure := errors.New("catalog database read unavailable")
	name := "fail_catalog_refresh"
	if err := setup.db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		_ = tx.AddError(failure)
	}); err != nil {
		t.Fatal(err)
	}
	if err := catalog.refresh(ctx); !errors.Is(err, failure) {
		t.Fatalf("refresh did not report database failure: %v", err)
	}
	if err := setup.runtime.checkMakerAdmissionConfig(ctx, setup.profile); err == nil {
		t.Fatal("failed refresh retained a usable snapshot")
	}
	if err := setup.db.Callback().Query().Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := catalog.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := setup.runtime.checkDirectQuoteConfig(ctx, setup.profile); err != nil {
		t.Fatal(err)
	}
}

func TestMakerCatalogHaltBetweenWavesBlocksRemainingSiblings(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	runtime, cycle, client, setup := batchQuoteSetup(ctx, t, 16)
	warmMakerCatalog(ctx, t, setup)
	runtime.quoteBudget = newQuoteSendBudget(16)
	cycle.budget = setup.budget
	reads := countTableReads(t, setup.db, "count_catalog_waves")
	var release sync.Once
	defer release.Do(func() { close(client.release) })
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		result <- runtime.fillQuoteDepth(ctx, cycle)
	}()
	defer func() {
		cancel()
		release.Do(func() { close(client.release) })
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("quote wave owner did not exit")
		}
	}()
	for range 8 {
		select {
		case <-client.started:
		case <-ctx.Done():
			t.Fatal("first wave did not reach the SDK")
		}
	}
	if err := setup.db.WithContext(ctx).Model(&commonmodel.Instrument{}).Where("id = ?", setup.instance.InstrumentId).UpdateColumn("status", domain.InstrumentStatusHalted).Error; err != nil {
		t.Fatal(err)
	}
	release.Do(func() { close(client.release) })
	select {
	case err := <-result:
		if err == nil || client.calls.Load() != 8 || reads["strategy_instances"].Load() != 2 {
			t.Fatalf("halt failed to stop the next checked wave: calls=%d checks=%d err=%v", client.calls.Load(), reads["strategy_instances"].Load(), err)
		}
	case <-ctx.Done():
		t.Fatal("SDK wave did not join")
	}
}

func TestMakerCatalogDoesNotReloadUnchangedPayloadOrMutatePublishedRows(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	setup := makerAdmissionSetup(ctx, t)
	catalog := warmMakerCatalog(ctx, t, setup)
	old := catalog.current.Load()
	var payloadReads atomic.Int64
	if err := setup.db.Callback().Query().After("gorm:query").Register("count_catalog_payload", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), ".*") {
			payloadReads.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := catalog.refresh(ctx); err != nil || payloadReads.Load() != 0 {
		t.Fatalf("unchanged generation reloaded payload: reads=%d err=%v", payloadReads.Load(), err)
	}
	if err := setup.db.WithContext(ctx).Model(&commonmodel.Instrument{}).Where("id = ?", setup.instance.InstrumentId).UpdateColumn("status", domain.InstrumentStatusHalted).Error; err != nil {
		t.Fatal(err)
	}
	if err := catalog.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	next := catalog.current.Load()
	if old.instruments[setup.instance.InstrumentId].Status != domain.InstrumentStatusTrading || next.instruments[setup.instance.InstrumentId].Status != domain.InstrumentStatusHalted || payloadReads.Load() != 2 {
		t.Fatal("catalog refresh mutated an already published row or skipped changed metadata")
	}
}

func TestMakerCatalogAuthorityFailureNeverFallsBackToCachedPermission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	runtime, cycle, client, setup := batchQuoteSetup(ctx, t, 8)
	warmMakerCatalog(ctx, t, setup)
	cycle.budget = setup.budget
	failure := errors.New("authoritative version read failed")
	if err := setup.db.Callback().Query().Before("gorm:query").Register("fail_catalog_wave", func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Table == "strategy_instances" {
			_ = tx.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	close(client.release)
	if err := runtime.fillQuoteDepth(ctx, cycle); !errors.Is(err, failure) || client.calls.Load() != 0 {
		t.Fatalf("cache authorized SDK calls after failed authority read: calls=%d err=%v", client.calls.Load(), err)
	}
}
