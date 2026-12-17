package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
)

const (
	rejectedLegacyStatsAckSuffix   = ".reconciled.json"
	rejectedTrafficConfirmation    = "manually-verified"
	maxRejectedTrafficAttributions = 200
	maxRejectedTrafficNoteLen      = 200
)

var (
	errRejectedTrafficWrongTarget = errors.New("rejected traffic record belongs to a different database target")
	errRejectedTrafficNotDurable  = errors.New("rejected traffic record is not durably written")
	errRejectedTrafficUnresolved  = errors.New("rejected traffic record is unresolved or malformed")
	errRejectedTrafficNotFound    = errors.New("rejected traffic record not found")
	errRejectedTrafficConfirm     = errors.New("explicit manual verification confirmation is required")
)

type rejectedTrafficAck struct {
	Version        int       `json:"version"`
	RecordID       string    `json:"recordId"`
	RecordChecksum string    `json:"recordChecksum"`
	Target         string    `json:"target"`
	Generation     uint64    `json:"generation"`
	CapturedAt     time.Time `json:"capturedAt"`
	Reason         string    `json:"reason"`
	AcknowledgedAt time.Time `json:"acknowledgedAt"`
	AcknowledgedBy string    `json:"acknowledgedBy"`
	Confirmation   string    `json:"confirmation"`
	Note           string    `json:"note,omitempty"`
	Checksum       string    `json:"checksum"`
}

type RejectedTrafficUsage struct {
	Up       int64 `json:"up"`
	Down     int64 `json:"down"`
	Overflow bool  `json:"overflow,omitempty"`
}

type RejectedTrafficAttribution struct {
	Kind          string `json:"kind"`
	ClientID      uint64 `json:"clientId,omitempty"`
	NameMasked    string `json:"nameMasked,omitempty"`
	InboundMasked string `json:"inboundMasked,omitempty"`
	Origin        string `json:"origin,omitempty"`
	Up            int64  `json:"up"`
	Down          int64  `json:"down"`
}

type RejectedTrafficRecordView struct {
	ID               string                       `json:"id"`
	CapturedAt       time.Time                    `json:"capturedAt"`
	Reason           string                       `json:"reason"`
	TargetHint       string                       `json:"targetHint"`
	TargetMatches    bool                         `json:"targetMatches"`
	Generation       uint64                       `json:"generation"`
	Persisted        bool                         `json:"persisted"`
	Status           string                       `json:"status"`
	EnableTraffic    bool                         `json:"enableTraffic"`
	BucketSeconds    int64                        `json:"bucketSeconds"`
	AcknowledgedAt   *time.Time                   `json:"acknowledgedAt,omitempty"`
	AcknowledgedBy   string                       `json:"acknowledgedBy,omitempty"`
	Usage            RejectedTrafficUsage         `json:"usage"`
	Attributions     []RejectedTrafficAttribution `json:"attributions"`
	AttributionCount int                          `json:"attributionCount"`
	Truncated        bool                         `json:"truncated"`
}

type RejectedTrafficView struct {
	Records      []RejectedTrafficRecordView `json:"records"`
	PendingCount int                         `json:"pendingCount"`
	Blocked      bool                        `json:"blocked"`
	TargetHint   string                      `json:"targetHint"`
}

type RejectedTrafficConfirmResult struct {
	Record               RejectedTrafficRecordView `json:"record"`
	AlreadyAcknowledged  bool                      `json:"alreadyAcknowledged"`
	PendingCount         int                       `json:"pendingCount"`
	Blocked              bool                      `json:"blocked"`
	OriginalEvidenceKept bool                      `json:"originalEvidenceKept"`
}

func rejectedLegacyStatsDirPath() string {
	return filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir)
}

func rejectedTrafficAckPath(dir, id string) string {
	return filepath.Join(dir, id+rejectedLegacyStatsAckSuffix)
}

func rejectedTrafficRecordPath(dir, id string) string {
	return filepath.Join(dir, id+trafficSpoolEntrySuffix)
}

func validRejectedTrafficID(id string) bool {
	if id == "" || len(id) > 128 || strings.ContainsAny(id, `/\\.`) {
		return false
	}
	for _, r := range id {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func maskRejectedTrafficLabel(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	runes := []rune(value)
	if len(runes) == 1 {
		return "*"
	}
	return string(runes[:1]) + "***"
}

func rejectedTrafficTargetHint(target string) string {
	sum := sha256.Sum256([]byte(target))
	return "db-" + hex.EncodeToString(sum[:6])
}

func rejectedTrafficAckChecksum(ack rejectedTrafficAck) string {
	payload := ack
	payload.Checksum = ""
	encoded, _ := json.Marshal(payload)
	return rejectedLegacyStatsChecksum(encoded)
}

func readRejectedTrafficAck(path string) (rejectedTrafficAck, error) {
	var ack rejectedTrafficAck
	info, err := os.Lstat(path)
	if err != nil {
		return ack, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !trafficFileOwnedByUser(info) {
		return ack, ErrTrafficSpoolUnsafe
	}
	file, err := trafficOpenNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		return ack, err
	}
	defer file.Close()
	data, err := readBoundedRegularFile(file, info, 64<<10)
	if err != nil {
		return ack, err
	}
	if json.Unmarshal(data, &ack) != nil || ack.Checksum == "" || ack.Checksum != rejectedTrafficAckChecksum(ack) {
		return ack, errRejectedTrafficUnresolved
	}
	if ack.Version != 1 || !validRejectedTrafficID(ack.RecordID) || ack.RecordChecksum == "" ||
		ack.Target == "" || ack.AcknowledgedAt.IsZero() || ack.AcknowledgedBy == "" ||
		ack.Confirmation != rejectedTrafficConfirmation {
		return ack, errRejectedTrafficUnresolved
	}
	return ack, nil
}

func readBoundedRegularFile(file *os.File, before os.FileInfo, limit int64) ([]byte, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, info) || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !trafficFileOwnedByUser(info) {
		return nil, ErrTrafficSpoolUnsafe
	}
	if info.Size() > limit {
		return nil, errRejectedTrafficUnresolved
	}
	data := make([]byte, 0, info.Size())
	buf := make([]byte, 4096)
	for {
		n, readErr := file.Read(buf)
		data = append(data, buf[:n]...)
		if int64(len(data)) > limit {
			return nil, errRejectedTrafficUnresolved
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return nil, readErr
		}
	}
	return data, nil
}

func validateRejectedTrafficDir(dir string) error {
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o700 || !trafficFileOwnedByUser(info) {
		return ErrTrafficSpoolUnsafe
	}
	return nil
}

// checkRejectedLegacyStatsPending is the recovery protection scan. An
// acknowledged record stays on disk as original evidence and is skipped only
// when its durable audit proof matches the exact record payload/target.
func checkRejectedLegacyStatsPending(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("cannot verify rejected traffic retention before database switch: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, trafficSpoolTempPrefix+"rejected-") {
			return errors.New("rejected traffic requires reconciliation before database switch")
		}
		if !strings.HasSuffix(name, trafficSpoolEntrySuffix) || strings.HasPrefix(name, trafficSpoolTempPrefix) {
			continue
		}
		path := filepath.Join(dir, name)
		record, checksum, err := readRejectedLegacyStatsWithChecksum(path)
		if err != nil {
			return errors.New("rejected traffic requires reconciliation before database switch")
		}
		ack, ackErr := readRejectedTrafficAck(rejectedTrafficAckPath(dir, record.ID))
		if ackErr != nil || ack.RecordID != record.ID || ack.RecordChecksum != checksum ||
			ack.Target != record.Target || ack.Generation != record.Generation {
			return errors.New("rejected traffic requires reconciliation before database switch")
		}
	}
	return nil
}

func rejectedTrafficAttributions(sample coreLegacySample) ([]RejectedTrafficAttribution, int, bool, RejectedTrafficUsage) {
	users := sample.Users
	if len(users) == 0 {
		users = sample.UnverifiedUsers
	}
	sources := sample.UnmanagedSources
	unmanagedFallback := len(sources) == 0 && len(sample.Unmanaged) > 0
	total := len(users) + len(sources)
	if unmanagedFallback {
		total += len(sample.Unmanaged)
	}
	attributions := make([]RejectedTrafficAttribution, 0, min(total, maxRejectedTrafficAttributions))
	var usage RejectedTrafficUsage
	addUsage := func(cur *int64, delta int64) {
		if delta > 0 && *cur > math.MaxInt64-delta || delta < 0 && *cur < math.MinInt64-delta {
			usage.Overflow = true
			if delta > 0 {
				*cur = math.MaxInt64
			} else {
				*cur = math.MinInt64
			}
			return
		}
		*cur += delta
	}
	add := func(item RejectedTrafficAttribution) {
		addUsage(&usage.Up, item.Up)
		addUsage(&usage.Down, item.Down)
		if len(attributions) < maxRejectedTrafficAttributions {
			attributions = append(attributions, item)
		}
	}
	for _, user := range users {
		add(RejectedTrafficAttribution{
			Kind: "user", ClientID: user.ClientID, NameMasked: maskRejectedTrafficLabel(user.Name),
			Up: user.Up, Down: user.Down,
		})
	}
	for _, source := range sources {
		add(RejectedTrafficAttribution{
			Kind: "unmanaged", NameMasked: maskRejectedTrafficLabel(source.Tag),
			InboundMasked: maskRejectedTrafficLabel(source.Inbound), Origin: string(source.Origin),
			Up: source.Up, Down: source.Down,
		})
	}
	if unmanagedFallback {
		for _, item := range sample.Unmanaged {
			add(RejectedTrafficAttribution{
				Kind: "unmanaged", NameMasked: maskRejectedTrafficLabel(item.Tag),
				Origin: string("unknown"), Up: item.Up, Down: item.Down,
			})
		}
	}
	return attributions, total, total > len(attributions), usage
}

// unexported alias keeps this file independent from the exact public sample
// field list while still allowing callers in the same package to pass it.
type coreLegacySample = core.LegacyStatsSample

func rejectedTrafficRecordView(record rejectedLegacyStatsRecord, checksum string, currentTarget string, ack *rejectedTrafficAck, persisted bool, status string) RejectedTrafficRecordView {
	attributions, count, truncated, usage := rejectedTrafficAttributions(record.Sample)
	view := RejectedTrafficRecordView{
		ID: record.ID, CapturedAt: record.CapturedAt, Reason: record.Reason,
		TargetHint: rejectedTrafficTargetHint(record.Target), TargetMatches: record.Target != "" && record.Target == currentTarget,
		Generation: record.Generation, Persisted: persisted, Status: status,
		EnableTraffic: record.EnableTraffic, BucketSeconds: record.BucketSeconds,
		Usage: usage, Attributions: attributions, AttributionCount: count, Truncated: truncated,
	}
	if ack != nil {
		at := ack.AcknowledgedAt
		view.AcknowledgedAt = &at
		view.AcknowledgedBy = ack.AcknowledgedBy
	}
	_ = checksum
	return view
}

func currentRejectedTrafficTarget() (string, uint64, error) {
	db := database.GetDB()
	if db == nil {
		return "", 0, errors.New("database is unavailable")
	}
	target, err := database.UsageBatchTargetIdentity(db)
	if err != nil {
		return "", 0, errors.New("current database target is unavailable")
	}
	generation, ok, _ := DatabaseSwitchFence.CaptureGeneration()
	if !ok {
		return "", 0, errors.New("database switch state is unavailable")
	}
	return target, generation, nil
}

// ListRejectedTraffic reports the rejected legacy-stat records for the
// current database target (plus any not-yet-durable in-memory cut) without
// mutating, replaying or clearing anything.
func ListRejectedTraffic() (RejectedTrafficView, error) {
	target, generation, err := currentRejectedTrafficTarget()
	if err != nil {
		return RejectedTrafficView{}, err
	}
	view := RejectedTrafficView{Records: []RejectedTrafficRecordView{}, TargetHint: rejectedTrafficTargetHint(target)}
	dir := rejectedLegacyStatsDirPath()
	if err := validateRejectedTrafficDir(dir); err != nil {
		return view, errRejectedTrafficUnresolved
	}
	if info, statErr := os.Lstat(dir); statErr == nil && info.IsDir() {
		if release, lockErr := (&trafficAccountingSpool{dir: dir, pendingDir: dir}).lock(); lockErr == nil {
			defer release()
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				return view, errRejectedTrafficUnresolved
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			for _, entry := range entries {
				name := entry.Name()
				if strings.HasPrefix(name, trafficSpoolTempPrefix) {
					if strings.HasPrefix(name, trafficSpoolTempPrefix+"rejected-") {
						view.Blocked = true
					}
					continue
				}
				if !strings.HasSuffix(name, trafficSpoolEntrySuffix) {
					continue
				}
				record, checksum, readErr := readRejectedLegacyStatsWithChecksum(filepath.Join(dir, name))
				if readErr != nil {
					view.Blocked = true
					continue
				}
				if record.Target != target {
					continue
				}
				ack, ackErr := readRejectedTrafficAck(rejectedTrafficAckPath(dir, record.ID))
				status := "pending"
				var ackPtr *rejectedTrafficAck
				if ackErr == nil {
					if ack.RecordID == record.ID && ack.RecordChecksum == checksum && ack.Target == record.Target && ack.Generation == record.Generation {
						status = "acknowledged"
						ackPtr = &ack
					} else {
						status = "unresolved"
						view.Blocked = true
					}
				} else if !os.IsNotExist(ackErr) {
					status = "unresolved"
					view.Blocked = true
				}
				if status == "pending" {
					view.PendingCount++
					view.Blocked = true
				}
				view.Records = append(view.Records, rejectedTrafficRecordView(record, checksum, target, ackPtr, true, status))
			}
		} else {
			view.Blocked = true
		}
	}
	// An in-memory cut that has not reached disk is visible but never
	// confirmable and keeps the recovery protection active.
	statsMu.Lock()
	held := unwrittenRejectedLegacyStats
	statsMu.Unlock()
	if held != nil {
		record := held.record
		persisted := false
		if record.Target != "" || record.Generation == generation {
			view.Records = append(view.Records, rejectedTrafficRecordView(record, "", target, nil, persisted, "unwritten"))
		}
		view.PendingCount++
		view.Blocked = true
	}
	if barrier := statsCommitBarrier(); barrier != nil {
		view.Blocked = true
	}
	return view, nil
}

// ConfirmRejectedTraffic removes exactly one durable rejected record from the
// pending set by writing a durable audit proof bound to the record checksum,
// target and generation. It never replays/bills the sample and never deletes or
// alters the original evidence file.
func ConfirmRejectedTraffic(recordID, actor, confirmation, note string) (RejectedTrafficConfirmResult, error) {
	var result RejectedTrafficConfirmResult
	if confirmation != rejectedTrafficConfirmation || strings.TrimSpace(actor) == "" {
		return result, errRejectedTrafficConfirm
	}
	if !validRejectedTrafficID(recordID) {
		return result, errRejectedTrafficNotFound
	}
	if len([]rune(note)) > maxRejectedTrafficNoteLen {
		note = string([]rune(note)[:maxRejectedTrafficNoteLen])
	}
	note = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, strings.TrimSpace(note))
	target, generation, err := currentRejectedTrafficTarget()
	if err != nil {
		return result, errRejectedTrafficUnresolved
	}
	if statsCommitBarrier() != nil {
		return result, errRejectedTrafficUnresolved
	}
	dir := rejectedLegacyStatsDirPath()
	if err := validateRejectedTrafficDir(dir); err != nil {
		return result, errRejectedTrafficUnresolved
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		// Distinguish an unwritten in-memory record from an unknown id.
		statsMu.Lock()
		held := unwrittenRejectedLegacyStats
		statsMu.Unlock()
		if held != nil && held.record.ID == recordID {
			return result, errRejectedTrafficNotDurable
		}
		return result, errRejectedTrafficNotFound
	}
	spool := &trafficAccountingSpool{dir: dir, pendingDir: dir}
	release, err := spool.lock()
	if err != nil {
		return result, errRejectedTrafficUnresolved
	}
	locked := true
	releaseNow := func() {
		if locked {
			locked = false
			release()
		}
	}
	defer releaseNow()

	recordPath := rejectedTrafficRecordPath(dir, recordID)
	record, checksum, err := readRejectedLegacyStatsWithChecksum(recordPath)
	if err != nil {
		if os.IsNotExist(err) {
			statsMu.Lock()
			held := unwrittenRejectedLegacyStats
			statsMu.Unlock()
			if held != nil && held.record.ID == recordID {
				return result, errRejectedTrafficNotDurable
			}
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				name := entry.Name()
				if strings.HasPrefix(name, trafficSpoolTempPrefix+"rejected-"+recordID+"-") && strings.HasSuffix(name, trafficSpoolEntrySuffix) {
					return result, errRejectedTrafficUnresolved
				}
			}
			return result, errRejectedTrafficNotFound
		}
		return result, errRejectedTrafficUnresolved
	}
	if record.ID != recordID {
		return result, errRejectedTrafficUnresolved
	}
	if record.Target != target || record.Generation != generation {
		return result, errRejectedTrafficWrongTarget
	}
	ackPath := rejectedTrafficAckPath(dir, recordID)
	if existing, ackErr := readRejectedTrafficAck(ackPath); ackErr == nil {
		if existing.RecordID != record.ID || existing.RecordChecksum != checksum ||
			existing.Target != record.Target || existing.Generation != record.Generation {
			return result, errRejectedTrafficUnresolved
		}
		releaseNow()
		view, _ := ListRejectedTraffic()
		result.Record = rejectedTrafficRecordView(record, checksum, target, &existing, true, "acknowledged")
		result.AlreadyAcknowledged = true
		result.PendingCount = view.PendingCount
		result.Blocked = view.Blocked
		result.OriginalEvidenceKept = true
		return result, nil
	} else if !os.IsNotExist(ackErr) {
		return result, errRejectedTrafficUnresolved
	}
	ack := rejectedTrafficAck{
		Version: 1, RecordID: record.ID, RecordChecksum: checksum, Target: record.Target,
		Generation: record.Generation, CapturedAt: record.CapturedAt, Reason: record.Reason,
		AcknowledgedAt: time.Now().UTC(), AcknowledgedBy: strings.TrimSpace(actor),
		Confirmation: rejectedTrafficConfirmation, Note: note,
	}
	ack.Checksum = rejectedTrafficAckChecksum(ack)
	data, err := json.Marshal(ack)
	if err != nil {
		return result, errRejectedTrafficUnresolved
	}
	if err := writeRejectedTrafficAck(dir, ackPath, data); err != nil {
		return result, errRejectedTrafficUnresolved
	}
	releaseNow()
	view, _ := ListRejectedTraffic()
	result.Record = rejectedTrafficRecordView(record, checksum, target, &ack, true, "acknowledged")
	result.PendingCount = view.PendingCount
	result.Blocked = view.Blocked
	result.OriginalEvidenceKept = true
	return result, nil
}

func writeRejectedTrafficAck(dir, path string, data []byte) error {
	if len(data) > 64<<10 {
		return ErrTrafficSpoolFull
	}
	tmp, err := os.CreateTemp(dir, trafficSpoolTempPrefix+"ack-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Link(tmpName, path); err != nil {
		if os.IsExist(err) {
			return errRejectedTrafficUnresolved
		}
		return err
	}
	if err := syncRejectedLegacyStatsDir(dir); err != nil {
		return err
	}
	return syncTrafficDir(filepath.Dir(dir))
}
