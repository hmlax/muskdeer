package schemaformat

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"fmt"

	model "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	"gorm.io/gorm"
)

//go:embed 0008_live_maker_parameters.sql
var liveMakerParametersDefinition string

const liveMakerParametersName = "0008_live_maker_parameters.sql"

// ledgerReadLimit reads one row past the expected ledger so an unknown later
// migration is reported instead of silently truncated.
const ledgerReadLimit = 9

func liveMakerParametersChecksum() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(liveMakerParametersDefinition)))
}

func matchLongGridParameters(rows []*model.SchemaMigration) bool {
	return len(rows) == 7 && matchLongGrid(rows[:6]) && rows[6].Version == 7 && rows[6].Name == longGridParametersName && rows[6].Checksum == longGridParametersChecksum() && rows[6].DeleteAt == nil
}

func upgradeLiveMakerParameters(ctx context.Context, tx *gorm.DB) error {
	if err := schemaDB(ctx, tx).Model(&model.SchemaMigration{}).Exec(liveMakerParametersDefinition).Error; err != nil {
		return err
	}
	return schemaDB(ctx, tx).Model(&model.SchemaMigration{}).Create(&model.SchemaMigration{
		Version:  8,
		Name:     liveMakerParametersName,
		Checksum: liveMakerParametersChecksum(),
	}).Error
}
