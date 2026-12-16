package schemaformat

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"fmt"

	model "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	"gorm.io/gorm"
)

//go:embed 0010_long_grid_continue.sql
var longGridContinueDefinition string

const longGridContinueName = "0010_long_grid_continue.sql"

func longGridContinueChecksum() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(longGridContinueDefinition)))
}

func matchLiveInstanceParameters(rows []*model.SchemaMigration) bool {
	return len(rows) == 9 && matchLiveMakerParameters(rows[:8]) && rows[8].Version == 9 && rows[8].Name == liveInstanceParametersName && rows[8].Checksum == liveInstanceParametersChecksum() && rows[8].DeleteAt == nil
}

func upgradeLongGridContinue(ctx context.Context, tx *gorm.DB) error {
	if err := schemaDB(ctx, tx).Model(&model.SchemaMigration{}).Exec(longGridContinueDefinition).Error; err != nil {
		return err
	}
	return schemaDB(ctx, tx).Model(&model.SchemaMigration{}).Create(&model.SchemaMigration{
		Version:  10,
		Name:     longGridContinueName,
		Checksum: longGridContinueChecksum(),
	}).Error
}
