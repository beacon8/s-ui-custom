package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/logger"

	"gorm.io/gorm"
)

const manualResetTrafficKind = "resetTraffic"

// ManualResetResult reports one manual global reset. Replayed is true only
// when an existing Idempotency-Key record was verified instead of resetting
// traffic again.
type ManualResetResult struct {
	InboundIDs      []uint
	CoreApply       CoreApplyHandle
	CoreApplyResult CoreApplyResult
	Replayed        bool
}

type manualResetStored struct {
	InboundIDs   []uint `json:"inboundIds,omitempty"`
	ApplyVersion uint64 `json:"applyVersion,omitempty"`
}

func manualResetApplyError(version uint64, result CoreApplyResult) *ClientResourceError {
	if version == 0 || result.State == "applied" || result.State == "noop" || result.AppliedVersion >= version {
		return nil
	}
	if result.State == "failed" {
		return clientErr("CORE_APPLY_FAILED", "traffic reset committed; core apply failed; use RetryCoreApply to reapply; do not reset traffic again")
	}
	return clientErr("CORE_APPLY_PENDING", "traffic reset committed; core apply not confirmed; use RetryCoreApply or reconcile; do not reset traffic again")
}

func decodeManualResetReplay(raw json.RawMessage) (*ManualResetResult, *ClientResourceError) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed[0] != '{' {
		return nil, clientErr("IDEMPOTENCY_CORRUPT", "the stored result for this Idempotency-Key cannot be read")
	}
	var stored manualResetStored
	if err := json.Unmarshal([]byte(trimmed), &stored); err != nil {
		return nil, clientErr("IDEMPOTENCY_CORRUPT", "the stored result for this Idempotency-Key cannot be read")
	}
	result := &ManualResetResult{
		InboundIDs: normalizeUintList(stored.InboundIDs),
		Replayed:   true,
	}
	if stored.ApplyVersion == 0 {
		return result, nil
	}
	result.CoreApply = CoreApplyHandle{Version: stored.ApplyVersion}
	result.CoreApplyResult = CoreApplyResultOf(stored.ApplyVersion)
	if ce := manualResetApplyError(stored.ApplyVersion, result.CoreApplyResult); ce != nil {
		return result, ce
	}
	return result, nil
}

func lookupManualResetReplay(db *gorm.DB, actorID uint, key, hash string) (*ManualResetResult, bool, *ClientResourceError) {
	stored, found, ce := replayClientIdempotencyIfExists(db, actorID, key, hash)
	if ce != nil || !found {
		return nil, found, ce
	}
	result, ce := decodeManualResetReplay(stored)
	return result, true, ce
}

// ResetAllClientsTrafficManual runs the manual global reset in one transaction,
// registers affected inbounds in the existing core apply version mechanism, and
// publishes only after a confirmed commit. A non-nil idemKey binds one
// Idempotency-Key to the real authenticated operator and the resetTraffic
// action; a replay verifies the stored result without resetting traffic again.
func (s *ClientService) ResetAllClientsTrafficManual(actor string, idemKey *string) (*ManualResetResult, error) {
	db := database.GetDB()
	if db == nil {
		return nil, clientErr("DB_ERROR", "database is unavailable")
	}
	keyed := idemKey != nil
	var actorID uint
	var key, hash string
	if keyed {
		var ce *ClientResourceError
		actorID, _, ce = clientResourceActor(db, actor)
		if ce != nil {
			return nil, ce
		}
		key, ce = clientIdempotencyKeyFrom(*idemKey)
		if ce != nil {
			return nil, ce
		}
		hash = clientRequestHash(manualResetTrafficKind, 0, manualResetTrafficKind, nil, map[string]any{})
		replay, found, ce := lookupManualResetReplay(db, actorID, key, hash)
		if ce != nil {
			if replay != nil {
				return replay, ce
			}
			return nil, ce
		}
		if found {
			return replay, nil
		}
	}

	var replay *ManualResetResult
	var needsReset func() (bool, *ClientResourceError)
	if keyed {
		needsReset = func() (bool, *ClientResourceError) {
			var found bool
			var ce *ClientResourceError
			replay, found, ce = lookupManualResetReplay(db, actorID, key, hash)
			return !found && ce == nil, ce
		}
	}
	unlockSettlement, prepared, ce := beginDefaultTrafficResetIf(db, needsReset)
	if ce != nil {
		return replay, ce
	}
	defer unlockSettlement()
	if !prepared {
		return replay, nil
	}
	dt := time.Now().Unix()
	tx := db.Begin()
	if tx.Error != nil {
		return nil, clientDBError("manual global reset begin", tx.Error)
	}
	settled := false
	defer func() {
		if !settled {
			_ = tx.Rollback().Error
		}
	}()

	if keyed {
		if stored, found, replayErr := clientTryStoredReplayTx(tx, &settled, actorID, key, hash); replayErr != nil {
			return nil, replayErr
		} else if found {
			result, ce := decodeManualResetReplay(stored)
			if ce != nil {
				return result, ce
			}
			return result, nil
		}
	}

	inboundIDs, auditNeeded, ce := s.resetAllClientsTrafficTx(tx, dt)
	if ce != nil {
		return nil, ce
	}

	var coreHandle CoreApplyHandle
	if keyed {
		var expectedVersion, predictedVersion uint64
		if len(inboundIDs) > 0 {
			currentState, err := loadCoreApplyStateTx(tx, true)
			if err != nil {
				return nil, clientDBError("manual global reset load core apply state", err)
			}
			if currentState.Version == ^uint64(0) {
				return nil, clientDBError("manual global reset core apply version overflow", errors.New("core apply version overflow"))
			}
			expectedVersion = currentState.Version
			predictedVersion = expectedVersion + 1
		}
		stored := manualResetStored{InboundIDs: inboundIDs, ApplyVersion: predictedVersion}
		if err := insertClientIdempotency(tx, actorID, key, hash, manualResetTrafficKind, stored); err != nil {
			if rbErr := clientRollbackTxOnce(tx, &settled); rbErr != nil {
				logger.Error("manual global reset idempotency rollback failed")
				return nil, clientDBError("manual global reset idempotency rollback", errors.Join(err, rbErr))
			}
			if replay, found, replayErr := lookupManualResetReplay(db, actorID, key, hash); found {
				if replayErr != nil {
					if replay != nil {
						return replay, replayErr
					}
					return nil, replayErr
				}
				return replay, nil
			}
			return nil, clientDBError("manual global reset idempotency save", err)
		}
		if len(inboundIDs) > 0 {
			expected := expectedVersion
			coreHandle, ce = clientRegisterCoreApplyTx(tx, CoreApplyRequest{
				InboundIDs:      inboundIDs,
				ExpectedVersion: &expected,
			})
			if ce != nil {
				return nil, ce
			}
			if coreHandle.Noop || coreHandle.Version != predictedVersion {
				return nil, clientDBError("verify manual reset core apply", fmt.Errorf("registered version %d does not match stored version %d", coreHandle.Version, predictedVersion))
			}
		}
	} else if len(inboundIDs) > 0 {
		coreHandle, ce = clientRegisterCoreApplyTx(tx, CoreApplyRequest{InboundIDs: inboundIDs})
		if ce != nil {
			return nil, ce
		}
	}

	commitCe, uncertain := clientCommitResourceTxOutcome(tx, "manual global reset")
	settled = true
	if uncertain || commitCe != nil {
		return nil, commitCe
	}
	if auditNeeded {
		atomic.StoreInt64(&LastUpdate, dt)
	}
	unlockSettlement()
	result := &ManualResetResult{InboundIDs: inboundIDs, CoreApply: coreHandle}
	if coreHandle.Version > 0 {
		result.CoreApplyResult = PublishCoreApply(coreHandle)
		if ce := manualResetApplyError(coreHandle.Version, result.CoreApplyResult); ce != nil {
			return result, ce
		}
	}
	return result, nil
}
