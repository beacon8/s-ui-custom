package database

import (
	"log"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// StatsMigrationQueryHook is a test seam that records the SQL issued by the
// SQLite stats upgrade path. Nil in production.
var StatsMigrationQueryHook func(query string)

func traceStatsMigrationSQL(query string) {
	if StatsMigrationQueryHook != nil {
		StatsMigrationQueryHook(query)
	}
}

// dedupStats merges traffic for duplicate groups of (resource, tag, date_time, direction)
func dedupStats() error {
	if !db.Migrator().HasTable(&model.Stats{}) {
		return nil
	}

	const countDuplicatesSQL = "SELECT COUNT(*) FROM (SELECT 1 FROM stats GROUP BY resource, tag, date_time, direction HAVING COUNT(*) > 1)"
	var dupGroups int64
	traceStatsMigrationSQL(countDuplicatesSQL)
	err := db.Raw(countDuplicatesSQL).Scan(&dupGroups).Error
	if err != nil {
		return err
	}
	if dupGroups == 0 {
		return nil
	}
	log.Printf("stats: collapsing %d duplicate group(s) before adding unique index", dupGroups)

	return db.Transaction(func(tx *gorm.DB) error {
		const createDedupSQL = `CREATE TEMP TABLE stats_dedup AS
			SELECT MIN(id) AS id, resource, tag, date_time, direction, SUM(traffic) AS traffic
			FROM stats GROUP BY resource, tag, date_time, direction`
		traceStatsMigrationSQL(createDedupSQL)
		if err := tx.Exec(createDedupSQL).Error; err != nil {
			return err
		}
		traceStatsMigrationSQL("DELETE FROM stats")
		if err := tx.Exec("DELETE FROM stats").Error; err != nil {
			return err
		}
		const insertDedupSQL = `INSERT INTO stats (id, resource, tag, date_time, direction, traffic)
			SELECT id, resource, tag, date_time, direction, traffic FROM stats_dedup`
		traceStatsMigrationSQL(insertDedupSQL)
		if err := tx.Exec(insertDedupSQL).Error; err != nil {
			return err
		}
		traceStatsMigrationSQL("DROP TABLE stats_dedup")
		return tx.Exec("DROP TABLE stats_dedup").Error
	})
}
