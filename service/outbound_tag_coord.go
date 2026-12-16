package service

import (
	"github.com/alireza0/s-ui/util/common"
	"gorm.io/gorm"
)

// outboundTagWriteLockKey is one dedicated PostgreSQL transaction advisory
// lock serialising outbound/endpoint tag validation and writes across the
// outbounds and endpoints tables. It is independent from the client-name lock
// (7283940011223344), route-config lock (1414089025, 6), core-apply lock
// (1414089025, 5) and global reset lock. SQLite transactions already
// serialise writers at BEGIN, so the helper is a no-op there.
const outboundTagWriteLockKey int64 = 7283940011223345

// lockOutboundTagWriteTx takes the shared cross-table tag coordination lock.
// Callers hold it until commit/rollback and take it before row and route locks
// so every tag writer follows the same order.
func lockOutboundTagWriteTx(tx *gorm.DB) error {
	if tx == nil || tx.Dialector.Name() != "postgres" {
		return nil
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", outboundTagWriteLockKey).Error; err != nil {
		return common.NewError("unable to coordinate outbound tags")
	}
	return nil
}

// outboundTagExistsTx checks the exact tag in the other tag table.
func outboundTagExistsTx(tx *gorm.DB, table, tag string) (bool, error) {
	var count int64
	err := tx.Table(table).Where("tag = ?", tag).Count(&count).Error
	return count > 0, err
}
