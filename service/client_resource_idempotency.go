package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"

	"gorm.io/gorm"
)

const clientIdempotencyMaxKey = 200

// clientResourceCommit is a seam for tests to inject a commit failure. A real
// commit error must leave no business rows and no replayable idempotency row.
var clientResourceCommit = func(tx *gorm.DB) error { return tx.Commit().Error }

func clientIdempotencyKeyFrom(raw string) (string, *ClientResourceError) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", clientFieldErr("IDEMPOTENCY_KEY_REQUIRED", "Idempotency-Key", "Idempotency-Key header is required for this write")
	}
	if len(key) > clientIdempotencyMaxKey {
		return "", clientFieldErr("INVALID_IDEMPOTENCY_KEY", "Idempotency-Key", "Idempotency-Key must be at most 200 characters")
	}
	return key, nil
}

// canonicalClientJSON normalizes whitespace and object key order while keeping
// number precision, so logically identical retries hash the same.
func canonicalClientJSON(raw []byte) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing JSON")
	}
	return v, nil
}

func clientRequestHash(kind string, objectID uint, action string, target any, params any) string {
	payload := struct {
		Kind     string `json:"kind"`
		ObjectID uint   `json:"objectId"`
		Action   string `json:"action"`
		Target   any    `json:"target"`
		Params   any    `json:"params"`
	}{Kind: kind, ObjectID: objectID, Action: action, Target: target, Params: params}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func findClientIdempotency(db *gorm.DB, actorID uint, key string) (*model.ClientIdempotency, error) {
	var row model.ClientIdempotency
	err := db.Where("actor_id = ? AND idem_key = ?", actorID, key).Limit(1).Find(&row).Error
	if err != nil {
		return nil, err
	}
	if row.Id == 0 {
		return nil, nil
	}
	return &row, nil
}

func clientIdempotencyReplay(row *model.ClientIdempotency, hash string) (json.RawMessage, *ClientResourceError) {
	if row.RequestHash != hash {
		return nil, clientErr("IDEMPOTENCY_CONFLICT", "this Idempotency-Key was already used with a different request")
	}
	if strings.TrimSpace(row.Result) == "" || !json.Valid([]byte(row.Result)) {
		return nil, clientErr("IDEMPOTENCY_CORRUPT", "the stored result for this Idempotency-Key cannot be read")
	}
	return json.RawMessage(row.Result), nil
}

// clientReconcileStoredApply validates a persisted apply version and folds the
// durable 05 watermark/result into the returned state outside any transaction.
// Empty Version is the legacy result contract and is preserved as stored.
func clientReconcileStoredApply(apply ClientApply) (ClientApply, *ClientResourceError) {
	if apply.Version == "" {
		return apply, nil
	}
	version, err := strconv.ParseUint(apply.Version, 10, 64)
	if err != nil || version == 0 || strconv.FormatUint(version, 10) != apply.Version {
		return apply, clientErr("IDEMPOTENCY_CORRUPT", "the stored result apply version cannot be read")
	}
	canonical := strconv.FormatUint(version, 10)
	return ClientApply{
		State:   clientApplyStateFromResult(CoreApplyResultOf(version), version),
		Version: canonical,
	}, nil
}

func clientDecodeActionResult(stored json.RawMessage) (*ClientWriteResult, *ClientResourceError) {
	trimmed := bytes.TrimSpace(stored)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, clientErr("IDEMPOTENCY_CORRUPT", "the stored result for this Idempotency-Key cannot be read")
	}
	var result ClientWriteResult
	if err := json.Unmarshal(trimmed, &result); err != nil || result.ID == 0 {
		return nil, clientErr("IDEMPOTENCY_CORRUPT", "the stored result for this Idempotency-Key cannot be read")
	}
	apply, ce := clientReconcileStoredApply(result.Apply)
	if ce != nil {
		return nil, ce
	}
	result.Apply = apply
	return &result, nil
}

func clientDecodeBatchResult(stored json.RawMessage) (*ClientBatchResult, *ClientResourceError) {
	trimmed := bytes.TrimSpace(stored)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, clientErr("IDEMPOTENCY_CORRUPT", "the stored result for this Idempotency-Key cannot be read")
	}
	var result ClientBatchResult
	if err := json.Unmarshal(trimmed, &result); err != nil || result.Matched <= 0 || result.Changed < 0 {
		return nil, clientErr("IDEMPOTENCY_CORRUPT", "the stored result for this Idempotency-Key cannot be read")
	}
	apply, ce := clientReconcileStoredApply(result.Apply)
	if ce != nil {
		return nil, ce
	}
	result.Apply = apply
	return &result, nil
}

func clientReplayActionResult(row *model.ClientIdempotency, hash string) (*ClientWriteResult, *ClientResourceError) {
	stored, ce := clientIdempotencyReplay(row, hash)
	if ce != nil {
		return nil, ce
	}
	return clientDecodeActionResult(stored)
}

func clientLookupActionResult(db *gorm.DB, actorID uint, key, hash string) (*ClientWriteResult, bool, *ClientResourceError) {
	stored, found, ce := replayClientIdempotencyIfExists(db, actorID, key, hash)
	if ce != nil || !found {
		return nil, found, ce
	}
	result, ce := clientDecodeActionResult(stored)
	if ce != nil {
		return nil, true, ce
	}
	return result, true, nil
}

func clientLookupBatchReplay(db *gorm.DB, actorID uint, key, hash string) (*ClientBatchResult, bool, *ClientResourceError) {
	stored, found, ce := replayClientIdempotencyIfExists(db, actorID, key, hash)
	if ce != nil || !found {
		return nil, found, ce
	}
	result, ce := clientDecodeBatchResult(stored)
	if ce != nil {
		return nil, true, ce
	}
	return result, true, nil
}

func clientRollbackTxOnce(tx *gorm.DB, settled *bool) error {
	if settled != nil {
		if *settled {
			return nil
		}
		*settled = true
	}
	return tx.Rollback().Error
}

// clientTryStoredReplayTx looks up a committed idempotency row inside tx. On a
// hit it always rolls the transaction back exactly once before returning the
// raw stored result, so callers decode/query apply state from the pool only
// after the transaction's connection is released. Conflict/corrupt errors are
// returned after the same single rollback, preserving the original error.
func clientTryStoredReplayTx(tx *gorm.DB, settled *bool, actorID uint, key, hash string) (json.RawMessage, bool, *ClientResourceError) {
	row, err := findClientIdempotency(tx, actorID, key)
	if err != nil {
		return nil, false, clientDBError("idempotency replay lookup", err)
	}
	if row == nil {
		return nil, false, nil
	}
	stored, ce := clientIdempotencyReplay(row, hash)
	if rbErr := clientRollbackTxOnce(tx, settled); rbErr != nil {
		if ce != nil {
			// Preserve the original conflict/corrupt classification; the rollback
			// failure is logged internally and no second rollback is attempted.
			logger.Error("client resource idempotency replay rollback failed")
			return nil, false, ce
		}
		return nil, false, clientDBError("idempotency replay rollback", rbErr)
	}
	if ce != nil {
		return nil, false, ce
	}
	return stored, true, nil
}

func replayClientIdempotencyIfExists(db *gorm.DB, actorID uint, key, hash string) (json.RawMessage, bool, *ClientResourceError) {
	row, err := findClientIdempotency(db, actorID, key)
	if err != nil {
		return nil, false, clientDBError("idempotency replay lookup", err)
	}
	if row == nil {
		return nil, false, nil
	}
	stored, ce := clientIdempotencyReplay(row, hash)
	if ce != nil {
		return nil, true, ce
	}
	return stored, true, nil
}

func clientIdempotencyConflictResolve(db *gorm.DB, actorID uint, key, hash string) (json.RawMessage, bool, *ClientResourceError) {
	row, err := findClientIdempotency(db, actorID, key)
	if err != nil {
		return nil, false, clientDBError("idempotency lookup", err)
	}
	if row == nil {
		return nil, false, nil
	}
	res, ce := clientIdempotencyReplay(row, hash)
	if ce != nil {
		return nil, true, ce
	}
	return res, true, nil
}

func insertClientIdempotency(tx *gorm.DB, actorID uint, key, hash, kind string, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return tx.Create(&model.ClientIdempotency{
		ActorId:     actorID,
		IdemKey:     key,
		RequestHash: hash,
		Kind:        kind,
		Result:      string(raw),
		CreatedAt:   time.Now().Unix(),
	}).Error
}

// touchClientResourceLastUpdate advances the panel change marker with the
// agreed 05 cross-line protocol: LastUpdate stays int64 and all production
// readers/writers use sync/atomic.LoadInt64/StoreInt64. The legacy writes and
// reads in ConfigService/import_nodes/client jobs are owned by 05 and are not
// modified here; cross-line race is verified only after the joint integration.
func touchClientResourceLastUpdate() {
	atomic.StoreInt64(&LastUpdate, time.Now().Unix())
}
