package service

import (
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/logger"
)

// DepleteClientsResult reports one scheduled depletion round. Changed stays
// false when no client was reset or disabled; CoreApply.Version is zero unless
// affected inbounds were registered in the same transaction.
type DepleteClientsResult struct {
	InboundIDs      []uint
	Changed         bool
	CoreApply       CoreApplyHandle
	CoreApplyResult CoreApplyResult
}

type depleteRunResult struct {
	inboundIDs []uint
	changed    bool
	coreApply  CoreApplyHandle
}

// runDepleteClientsTx owns the shared depletion transaction boundary. The
// legacy DepleteClients entry keeps registerCore=false (it returns inbound IDs
// for its caller to apply); the scheduled entry registers affected inbounds
// as the last DB operation before commit so callers cannot double-apply or
// lose the pending core version on post-commit failure.
func (s *ClientService) runDepleteClientsTx(now time.Time, registerCore bool) (depleteRunResult, error) {
	dt := now.Unix()
	db := database.GetDB()
	if db == nil {
		return depleteRunResult{}, clientErr("DB_ERROR", "database is unavailable")
	}
	unlockSettlement, prepared, periodicBlocked := beginClientPeriodicReset(db, dt)
	if periodicBlocked != nil {
		// A failed cut defers only the periodic rollover. Independent expiry
		// and quota enforcement can still run under the usual read lock.
		unlockSettlement = lockLegacyStatsReset()
	} else if !prepared {
		periodicBlocked = resetRequiresTrafficCut()
	}
	defer unlockSettlement()
	tx := db.Begin()
	if tx.Error != nil {
		return depleteRunResult{}, clientDBError("deplete clients begin", tx.Error)
	}
	inboundIDs, changed, ce := s.depleteClientsTx(tx, dt, periodicBlocked)
	if ce != nil {
		_ = tx.Rollback().Error
		return depleteRunResult{}, ce
	}
	var coreHandle CoreApplyHandle
	if registerCore && changed && len(inboundIDs) > 0 {
		coreHandle, ce = clientRegisterCoreApplyTx(tx, CoreApplyRequest{InboundIDs: inboundIDs})
		if ce != nil {
			_ = tx.Rollback().Error
			return depleteRunResult{}, ce
		}
	}
	if commitCe, _ := clientCommitResourceTxOutcome(tx, "deplete clients"); commitCe != nil {
		return depleteRunResult{}, commitCe
	}
	if changed {
		atomic.StoreInt64(&LastUpdate, dt)
	}
	unlockSettlement()
	// WAL checkpoint is a SQLite concept; PostgreSQL checkpoints itself.
	if db.Dialector.Name() != "postgres" {
		if err := db.Exec("PRAGMA wal_checkpoint(FULL)").Error; err != nil {
			logger.Error("Error checkpointing WAL: ", err.Error())
		}
	}
	return depleteRunResult{inboundIDs: inboundIDs, changed: changed, coreApply: coreHandle}, nil
}

// RunScheduledDepleteClients performs one scheduled depletion round. When
// clients were reset or disabled and affected inbounds exist, the core apply
// version is registered in the same transaction as the business writes and
// published once after a confirmed commit. A failed or pending publish leaves
// the committed DB state and pending version for RetryCoreApply instead of
// re-running depletion.
func (s *ClientService) RunScheduledDepleteClients(now time.Time) (DepleteClientsResult, error) {
	txResult, err := s.runDepleteClientsTx(now, true)
	if err != nil {
		return DepleteClientsResult{}, err
	}
	result := DepleteClientsResult{
		InboundIDs: txResult.inboundIDs,
		Changed:    txResult.changed,
		CoreApply:  txResult.coreApply,
	}
	if txResult.coreApply.Version > 0 {
		result.CoreApplyResult = PublishCoreApply(txResult.coreApply)
	}
	return result, nil
}
