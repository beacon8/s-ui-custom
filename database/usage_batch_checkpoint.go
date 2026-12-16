package database

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// TrafficCheckpointState is the persisted per-instance settlement watermark
// read from traffic_checkpoints. Exists=false means no row has been created for
// this instance yet (LastBatchID 0, empty digest).
type TrafficCheckpointState struct {
	Exists      bool
	Instance    string
	LastBatchID uint64
	LastDigest  string
	Status      string
	UpdatedAt   int64
}

func validateTrafficDigest(digest string) error {
	if len(digest) != 64 {
		return fmt.Errorf("traffic batch digest must be 64 hex chars, got %d", len(digest))
	}
	for _, c := range digest {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return errors.New("traffic batch digest is not lowercase hex")
		}
	}
	return nil
}

// LoadTrafficCheckpoint reads one instance's high watermark. With forUpdate the
// row is locked on PostgreSQL inside the settlement transaction; SQLite relies
// on its immediate write transaction. A missing table is returned as a real
// error; business transactions never create the table implicitly.
func LoadTrafficCheckpoint(tx *gorm.DB, instance string, forUpdate bool) (TrafficCheckpointState, error) {
	if strings.TrimSpace(instance) == "" {
		return TrafficCheckpointState{}, errors.New("empty traffic checkpoint instance")
	}
	q := tx.Model(&model.TrafficCheckpoint{})
	if forUpdate && tx.Dialector.Name() == "postgres" {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var rows []model.TrafficCheckpoint
	if err := q.Where("instance = ?", instance).Limit(1).Find(&rows).Error; err != nil {
		return TrafficCheckpointState{}, err
	}
	if len(rows) == 0 {
		return TrafficCheckpointState{Instance: instance}, nil
	}
	return trafficCheckpointStateFromRow(rows[0]), nil
}

// CreateTrafficCheckpoint inserts the first confirmed batch watermark for a
// stable instance. It must be called inside the settlement transaction.
func CreateTrafficCheckpoint(tx *gorm.DB, instance string, batchID uint64, digest string, now int64) error {
	if strings.TrimSpace(instance) == "" {
		return errors.New("empty traffic checkpoint instance")
	}
	if batchID == 0 {
		return errors.New("traffic checkpoint batch id must be non-zero")
	}
	if err := validateTrafficDigest(digest); err != nil {
		return err
	}
	return tx.Create(&model.TrafficCheckpoint{
		Instance:    instance,
		LastBatchID: batchID,
		LastDigest:  digest,
		Status:      model.TrafficCheckpointActive,
		UpdatedAt:   now,
	}).Error
}

// AdvanceTrafficCheckpoint moves an active instance from the exact previous
// watermark to the next contiguous batch. The compare-and-set WHERE clause
// rejects concurrent/stale writers (affected != 1).
func AdvanceTrafficCheckpoint(tx *gorm.DB, instance string, prevBatchID uint64, prevDigest string, batchID uint64, digest string, now int64) (bool, error) {
	if err := validateTrafficDigest(digest); err != nil {
		return false, err
	}
	if prevBatchID == 0 || batchID != prevBatchID+1 {
		return false, fmt.Errorf("traffic checkpoint batch ids are not contiguous: prev=%d next=%d", prevBatchID, batchID)
	}
	res := tx.Model(&model.TrafficCheckpoint{}).
		Where("instance = ? AND status = ? AND last_batch_id = ? AND last_digest = ?",
			instance, model.TrafficCheckpointActive, prevBatchID, prevDigest).
		Updates(map[string]any{
			"last_batch_id": batchID,
			"last_digest":   digest,
			"updated_at":    now,
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// RetireTrafficCheckpoint marks an instance retired in place, retaining its
// last confirmed batch/digest as the old-replay boundary. Retired instances
// never accept new increments; only an exact duplicate of the stored last
// batch can be proven already committed.
func RetireTrafficCheckpoint(db *gorm.DB, instance string, now int64) (bool, error) {
	if strings.TrimSpace(instance) == "" {
		return false, errors.New("empty traffic checkpoint instance")
	}
	res := db.Model(&model.TrafficCheckpoint{}).
		Where("instance = ? AND status = ?", instance, model.TrafficCheckpointActive).
		Updates(map[string]any{"status": model.TrafficCheckpointRetired, "updated_at": now})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// EnsureZeroTrafficCheckpoint ensures an active zero-watermark checkpoint row
// exists for the instance. The zero row is a durable credential that the
// database reached this instance before any batch; a restored snapshot taken
// before that row no longer proves ownership and is quarantined instead of
// accepting the batch as a fresh first batch. Existing rows are never updated.
func EnsureZeroTrafficCheckpoint(db *gorm.DB, instance string, now int64) (TrafficCheckpointState, error) {
	if strings.TrimSpace(instance) == "" || len(instance) > 128 {
		return TrafficCheckpointState{}, errors.New("invalid traffic checkpoint instance")
	}
	var rows []model.TrafficCheckpoint
	if err := db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", instance).Limit(1).Find(&rows).Error; err != nil {
		return TrafficCheckpointState{}, err
	}
	if len(rows) > 0 {
		return trafficCheckpointStateFromRow(rows[0]), nil
	}
	row := &model.TrafficCheckpoint{
		Instance:  instance,
		Status:    model.TrafficCheckpointActive,
		UpdatedAt: now,
	}
	if err := db.Create(row).Error; err != nil {
		var retry []model.TrafficCheckpoint
		if reloadErr := db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", instance).Limit(1).Find(&retry).Error; reloadErr == nil && len(retry) > 0 {
			return trafficCheckpointStateFromRow(retry[0]), nil
		}
		return TrafficCheckpointState{}, err
	}
	return trafficCheckpointStateFromRow(*row), nil
}

func trafficCheckpointStateFromRow(row model.TrafficCheckpoint) TrafficCheckpointState {
	return TrafficCheckpointState{
		Exists:      true,
		Instance:    row.Instance,
		LastBatchID: row.LastBatchID,
		LastDigest:  row.LastDigest,
		Status:      row.Status,
		UpdatedAt:   row.UpdatedAt,
	}
}

// UsageBatchTargetIdentity derives a credential-free identity for the target
// database: canonical SQLite path plus file device:inode (so replacing the
// file at the same path is a different target), or PostgreSQL cluster
// system_identifier / database oid / current schema (never a sequence name,
// file path or connection string). It never returns a DSN or credential.
func UsageBatchTargetIdentity(db *gorm.DB) (string, error) {
	if db == nil {
		return "", errors.New("database is nil")
	}
	if db.Dialector.Name() == "postgres" {
		identity, err := pgDatabaseIdentityOnDB(db)
		if err != nil {
			return "", err
		}
		schema, err := pgCurrentSchema(db)
		if err != nil {
			return "", err
		}
		return "postgres:" + identity + "/" + schema, nil
	}
	var rows []struct {
		Seq  int    `gorm:"column:seq"`
		Name string `gorm:"column:name"`
		File string `gorm:"column:file"`
	}
	if err := db.Raw("PRAGMA database_list").Scan(&rows).Error; err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.Name == "main" {
			if strings.TrimSpace(row.File) == "" {
				return "", errors.New("sqlite target is memory-backed; a file path is required to identify it")
			}
			canonical, err := canonicalSQLitePath(row.File)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(canonical)
			if err != nil {
				return "", fmt.Errorf("stat sqlite target file: %w", err)
			}
			fileID, err := sqliteTargetFileIdentity(info)
			if err != nil {
				return "", err
			}
			return "sqlite:" + canonical + "#" + fileID, nil
		}
	}
	return "", errors.New("cannot determine sqlite target database identity")
}

// InitializeTrafficCheckpoint advances an existing zero-watermark row (created
// by a deployment/manual fixture) to its first confirmed batch. The compare and
// set on the exact empty watermark rejects concurrent writers.
func InitializeTrafficCheckpoint(tx *gorm.DB, instance string, batchID uint64, digest string, now int64) (bool, error) {
	if strings.TrimSpace(instance) == "" {
		return false, errors.New("empty traffic checkpoint instance")
	}
	if batchID == 0 {
		return false, errors.New("traffic checkpoint batch id must be non-zero")
	}
	if err := validateTrafficDigest(digest); err != nil {
		return false, err
	}
	res := tx.Model(&model.TrafficCheckpoint{}).
		Where("instance = ? AND status = ? AND last_batch_id = 0 AND last_digest = ''",
			instance, model.TrafficCheckpointActive).
		Updates(map[string]any{
			"last_batch_id": batchID,
			"last_digest":   digest,
			"updated_at":    now,
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}
