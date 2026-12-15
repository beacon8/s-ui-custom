package database

import (
	"github.com/alireza0/s-ui/cmd/migration"

	"gorm.io/gorm"
)

func init() {
	migration.DataMigrationHook = migrateSQLiteDataSchema
}

// migrateSQLiteDataSchema is called by the legacy SQLite migration chain inside
// its transaction, before it writes the application version. Keeping the new
// schema and its backfill inside that transaction means a failed preflight
// cannot leave a "successful" version behind.
func migrateSQLiteDataSchema(tx *gorm.DB) error {
	if err := tx.AutoMigrate(schemaModels()...); err != nil {
		return err
	}
	if err := ensureDataSchema(tx); err != nil {
		return err
	}
	return runDataMigration(tx, tx.Dialector.Name())
}
