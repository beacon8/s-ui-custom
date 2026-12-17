package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"gorm.io/gorm"
)

const rejectedLegacyStatsDir = ".legacy-stats-rejected"

var errLegacyStatsRetentionUnconfirmed = errors.New("durable retention of rejected traffic is unconfirmed")

// Test seam for the uncertain interval after a record becomes visible.
var syncRejectedLegacyStatsDir = syncTrafficDir

type rejectedLegacyStatsRecord struct {
	Version       int                    `json:"version"`
	ID            string                 `json:"id"`
	Target        string                 `json:"target"`
	Generation    uint64                 `json:"generation"`
	CapturedAt    time.Time              `json:"capturedAt"`
	Reason        string                 `json:"reason"`
	EnableTraffic bool                   `json:"enableTraffic"`
	BucketSeconds int64                  `json:"bucketSeconds"`
	Sample        core.LegacyStatsSample `json:"sample"`
}

type rejectedLegacyStatsFile struct {
	Record   json.RawMessage `json:"record"`
	Checksum string          `json:"checksum"`
}

type rejectedLegacyStatsSample struct {
	db              *gorm.DB
	dir             string
	generationKnown bool
	record          rejectedLegacyStatsRecord
}

func holdRejectedLegacyStats(db *gorm.DB, sample core.LegacyStatsSample, cause error, enableTraffic bool, bucketSeconds int64, ctx context.Context) error {
	generation, known, _ := DatabaseSwitchFence.CaptureGeneration()
	held := &rejectedLegacyStatsSample{
		db: db, dir: filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir), generationKnown: known,
		record: rejectedLegacyStatsRecord{
			Version: trafficSpoolVersion, ID: rand.Text(), CapturedAt: time.Now().UTC(), Generation: generation,
			Reason: cause.Error(), EnableTraffic: enableTraffic, BucketSeconds: bucketSeconds, Sample: sample,
		},
	}
	statsMu.Lock()
	unwrittenRejectedLegacyStats = held
	statsMu.Unlock()
	if err := retryRejectedLegacyStats(db, ctx); err != nil {
		return errors.Join(cause, err)
	}
	return fmt.Errorf("%w (retained as %s)", cause, held.record.ID)
}

// The caller holds legacyStatsSettlementMu across retry and the next drain.
// A failed write leaves one cut in memory. Further cuts wait for its write.
func retryRejectedLegacyStats(db *gorm.DB, ctx context.Context) error {
	statsMu.Lock()
	held := unwrittenRejectedLegacyStats
	statsMu.Unlock()
	if held == nil {
		return nil
	}
	if err := held.persist(db, ctx); err != nil {
		return fmt.Errorf("%w for %s: %w", errLegacyStatsRetentionUnconfirmed, held.record.ID, err)
	}
	statsMu.Lock()
	unwrittenRejectedLegacyStats = nil
	statsMu.Unlock()
	return nil
}

func (held *rejectedLegacyStatsSample) persist(db *gorm.DB, ctx context.Context) error {
	if db == nil || db != held.db || database.GetDB() != held.db {
		return errors.New("rejected traffic belongs to a different database handle")
	}
	generation, ready, reason := DatabaseSwitchFence.CaptureGeneration()
	if !ready {
		return fmt.Errorf("database generation unavailable: %s", reason)
	}
	if !held.generationKnown || generation != held.record.Generation {
		return errors.New("rejected traffic database generation is unconfirmed or changed")
	}
	execDB := db
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		execDB = db.WithContext(ctx)
	}
	target, err := database.UsageBatchTargetIdentity(execDB)
	if err != nil {
		return fmt.Errorf("identify original database: %w", err)
	}
	if held.record.Target != "" && held.record.Target != target {
		return errors.New("rejected traffic database target changed")
	}
	held.record.Target = target
	payload, err := json.Marshal(held.record)
	if err != nil {
		return err
	}
	data, err := json.Marshal(rejectedLegacyStatsFile{Record: payload, Checksum: rejectedLegacyStatsChecksum(payload)})
	if err != nil {
		return err
	}
	if len(data) > TrafficAccountingMaxEntryBytes {
		return fmt.Errorf("%w: rejected entry is %d bytes", ErrTrafficSpoolFull, len(data))
	}
	// Use a separate queue so the explicit traffic spool cannot replay these
	// fragments. Reuse its private directory, file lock and queue limits.
	if err := os.Mkdir(held.dir, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	if err := ensureTrafficPrivateDir(held.dir); err != nil {
		return err
	}
	spool := &trafficAccountingSpool{dir: held.dir, pendingDir: held.dir}
	release, err := spool.lock()
	if err != nil {
		return err
	}
	defer release()
	path := filepath.Join(held.dir, held.record.ID+trafficSpoolEntrySuffix)
	if _, err := os.Lstat(path); err == nil {
		existing, err := readRejectedLegacyStats(path)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(existing)
		if err != nil {
			return err
		}
		if rejectedLegacyStatsChecksum(encoded) != rejectedLegacyStatsChecksum(payload) {
			return fmt.Errorf("%w: rejected traffic record has different content", ErrTrafficBatchConflict)
		}
	} else if !os.IsNotExist(err) {
		return err
	} else {
		if err := spool.checkQueueCapacity(int64(len(data))); err != nil {
			return err
		}
		if err := writeRejectedLegacyStats(path, data); err != nil {
			return err
		}
	}
	// A retry after linking, but before successful sync, must sync again.
	if err := syncRejectedLegacyStatsDir(held.dir); err != nil {
		return err
	}
	return syncTrafficDir(filepath.Dir(held.dir))
}

func rejectedLegacyStatsChecksum(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func writeRejectedLegacyStats(path string, data []byte) error {
	// Staging files left by a crash count toward the same queue limits and
	// remain available for inspection. Only this call removes its own temp.
	id := strings.TrimSuffix(filepath.Base(path), trafficSpoolEntrySuffix)
	file, err := os.CreateTemp(filepath.Dir(path), trafficSpoolTempPrefix+"rejected-"+id+"-*"+trafficSpoolEntrySuffix)
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Link(file.Name(), path)
}

// readRejectedLegacyStats reads a record for inspection. No replay consumes it.
func readRejectedLegacyStats(path string) (rejectedLegacyStatsRecord, error) {
	record, _, err := readRejectedLegacyStatsWithChecksum(path)
	return record, err
}

// readRejectedLegacyStatsWithChecksum also returns the stored checksum of the
// exact record payload so reconciliation can bind its audit proof to it.
func readRejectedLegacyStatsWithChecksum(path string) (rejectedLegacyStatsRecord, string, error) {
	var record rejectedLegacyStatsRecord
	before, err := os.Lstat(path)
	if err != nil {
		return record, "", err
	}
	if !before.Mode().IsRegular() || before.Mode().Perm() != 0o600 || !trafficFileOwnedByUser(before) {
		return record, "", ErrTrafficSpoolUnsafe
	}
	file, err := trafficOpenNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		return record, "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return record, "", err
	}
	if !os.SameFile(before, info) || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !trafficFileOwnedByUser(info) {
		return record, "", ErrTrafficSpoolUnsafe
	}
	data, err := io.ReadAll(io.LimitReader(file, TrafficAccountingMaxEntryBytes+1))
	if err != nil {
		return record, "", err
	}
	var stored rejectedLegacyStatsFile
	if len(data) > TrafficAccountingMaxEntryBytes || json.Unmarshal(data, &stored) != nil || stored.Checksum != rejectedLegacyStatsChecksum(stored.Record) {
		return record, "", errors.New("invalid retained traffic checksum or file")
	}
	if err := json.Unmarshal(stored.Record, &record); err != nil {
		return record, "", err
	}
	name := filepath.Base(path)
	validName := name == record.ID+trafficSpoolEntrySuffix ||
		(strings.HasPrefix(name, trafficSpoolTempPrefix+"rejected-"+record.ID+"-") && strings.HasSuffix(name, trafficSpoolEntrySuffix))
	if record.Version != trafficSpoolVersion || record.ID == "" || !validName ||
		!validTrafficTargetIdentity(record.Target) || record.CapturedAt.IsZero() || record.Reason == "" {
		return record, "", errors.New("invalid retained traffic metadata")
	}
	return record, stored.Checksum, nil
}
