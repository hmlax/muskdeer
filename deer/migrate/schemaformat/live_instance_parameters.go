package schemaformat

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"fmt"

	model "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	"gorm.io/gorm"
)

//go:embed 0009_live_instance_parameters.sql
var liveInstanceParametersDefinition string

const liveInstanceParametersName = "0009_live_instance_parameters.sql"

// ledgerReadLimit reads one row past the expected ledger so an unknown later
// migration is reported instead of silently truncated.
const ledgerReadLimit = 10

func liveInstanceParametersChecksum() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(liveInstanceParametersDefinition)))
}

func matchLiveMakerParameters(rows []*model.SchemaMigration) bool {
	return len(rows) == 8 && matchLongGridParameters(rows[:7]) && rows[7].Version == 8 && rows[7].Name == liveMakerParametersName && rows[7].Checksum == liveMakerParametersChecksum() && rows[7].DeleteAt == nil
}

func upgradeLiveInstanceParameters(ctx context.Context, tx *gorm.DB) error {
	if err := schemaDB(ctx, tx).Model(&model.SchemaMigration{}).Exec(liveInstanceParametersDefinition).Error; err != nil {
		return err
	}
	return schemaDB(ctx, tx).Model(&model.SchemaMigration{}).Create(&model.SchemaMigration{
		Version:  9,
		Name:     liveInstanceParametersName,
		Checksum: liveInstanceParametersChecksum(),
	}).Error
}
