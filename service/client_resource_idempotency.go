package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/database/model"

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
