//go:build integration

package instancemove

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/hmlax/muskdeer/deer/migrate/schemaformat"
	model "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
)

// A database at the long-grid parameter ledger gains the live maker guard and
// its live instance successor; earlier ledger rows stay byte-for-byte unchanged.
func TestLiveMakerUpgradeAppendsOneLedgerRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db, _ := baselineDatabase(ctx, t)
	for i, name := range []string{"0002_unlimited_synthetic.sql", "0003_console_instance_identity.sql", "0004_current_reservation_index.sql",
		"0005_matching_authority.sql", "0006_long_grid.sql", "0007_long_grid_parameters.sql"} {
		data, err := os.ReadFile("../schemaformat/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Exec(string(data)).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Create(&model.SchemaMigration{
			Version:  int64(i + 2),
			Name:     name,
			Checksum: fmt.Sprintf("%x", sha256.Sum256(data)),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	var before []*model.SchemaMigration
	if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Order("version").Find(&before).Error; err != nil {
		t.Fatal(err)
	}
	if err := schemaformat.Check(ctx, db); err == nil {
		t.Fatal("a ledger without the live maker guard passed the current check")
	}
	for range 2 {
		if err := schemaformat.Upgrade(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if err := schemaformat.Check(ctx, db); err != nil {
		t.Fatal(err)
	}
	var after []*model.SchemaMigration
	if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Order("version").Find(&after).Error; err != nil {
		t.Fatal(err)
	}
	if len(before) != 7 || len(after) != 10 || after[7].Name != "0008_live_maker_parameters.sql" || after[8].Name != "0009_live_instance_parameters.sql" || after[9].Name != "0010_long_grid_continue.sql" {
		t.Fatalf("ledger %d -> %d", len(before), len(after))
	}
	for index, old := range before {
		if !proto.Equal(old, after[index]) {
			t.Fatal("old ledger rewritten")
		}
	}
}

// A database already at the live maker ledger gains only the live instance
// parameter guard; earlier ledger rows stay byte-for-byte unchanged.
func TestLiveInstanceUpgradeAppendsOneLedgerRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db, _ := baselineDatabase(ctx, t)
	for i, name := range []string{"0002_unlimited_synthetic.sql", "0003_console_instance_identity.sql", "0004_current_reservation_index.sql",
		"0005_matching_authority.sql", "0006_long_grid.sql", "0007_long_grid_parameters.sql", "0008_live_maker_parameters.sql"} {
		data, err := os.ReadFile("../schemaformat/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Exec(string(data)).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Create(&model.SchemaMigration{
			Version:  int64(i + 2),
			Name:     name,
			Checksum: fmt.Sprintf("%x", sha256.Sum256(data)),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	var before []*model.SchemaMigration
	if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Order("version").Find(&before).Error; err != nil {
		t.Fatal(err)
	}
	if err := schemaformat.Check(ctx, db); err == nil {
		t.Fatal("a ledger without the live instance guard passed the current check")
	}
	for range 2 {
		if err := schemaformat.Upgrade(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if err := schemaformat.Check(ctx, db); err != nil {
		t.Fatal(err)
	}
	var after []*model.SchemaMigration
	if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Order("version").Find(&after).Error; err != nil {
		t.Fatal(err)
	}
	if len(before) != 8 || len(after) != 10 || after[8].Name != "0009_live_instance_parameters.sql" || after[9].Name != "0010_long_grid_continue.sql" {
		t.Fatalf("ledger %d -> %d", len(before), len(after))
	}
	for index, old := range before {
		if !proto.Equal(old, after[index]) {
			t.Fatal("old ledger rewritten")
		}
	}
}

// A database already at the live instance ledger gains only the long-grid
// continue constraint; earlier ledger rows stay byte-for-byte unchanged.
func TestLongGridContinueUpgradeAppendsOneLedgerRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db, _ := baselineDatabase(ctx, t)
	for i, name := range []string{"0002_unlimited_synthetic.sql", "0003_console_instance_identity.sql", "0004_current_reservation_index.sql",
		"0005_matching_authority.sql", "0006_long_grid.sql", "0007_long_grid_parameters.sql", "0008_live_maker_parameters.sql", "0009_live_instance_parameters.sql"} {
		data, err := os.ReadFile("../schemaformat/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Exec(string(data)).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Create(&model.SchemaMigration{
			Version:  int64(i + 2),
			Name:     name,
			Checksum: fmt.Sprintf("%x", sha256.Sum256(data)),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	var before []*model.SchemaMigration
	if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Order("version").Find(&before).Error; err != nil {
		t.Fatal(err)
	}
	if err := schemaformat.Check(ctx, db); err == nil {
		t.Fatal("a ledger without the long-grid continue constraint passed the current check")
	}
	for range 2 {
		if err := schemaformat.Upgrade(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if err := schemaformat.Check(ctx, db); err != nil {
		t.Fatal(err)
	}
	var after []*model.SchemaMigration
	if err := db.WithContext(ctx).Model(&model.SchemaMigration{}).Order("version").Find(&after).Error; err != nil {
		t.Fatal(err)
	}
	if len(before) != 9 || len(after) != 10 || after[9].Name != "0010_long_grid_continue.sql" {
		t.Fatalf("ledger %d -> %d", len(before), len(after))
	}
	for index, old := range before {
		if !proto.Equal(old, after[index]) {
			t.Fatal("old ledger rewritten")
		}
	}
}
