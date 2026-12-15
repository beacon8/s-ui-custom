package service

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/core"
)

// trafficAccountingSpoolWriteHook is a deterministic test seam for disk-write
// failures during durable spool persistence. Nil in production.
var trafficAccountingSpoolWriteHook func() error

const (
	trafficSpoolVersion = 1

	// Explicit queue limits. A single pending batch is normal because the
	// tracker exposes one immutable pending batch; the queue permits a few
	// recovered entries from earlier instances while bounding disk use and
	// refusing further sampling once full.
	TrafficAccountingMaxPendingEntries = 8
	TrafficAccountingMaxEntryBytes     = 32 << 20
	TrafficAccountingMaxPendingBytes   = 64 << 20
	TrafficAccountingMaxLedgerBytes    = 1 << 20
	TrafficAccountingLedgerRecentLimit = 16

	trafficSpoolInstallationFile = "installation"
	trafficSpoolLedgerFile       = "ledger.json"
	trafficSpoolLockFile         = "lock"
	trafficSpoolPendingDir       = "pending"
	trafficSpoolQuarantineDir    = "quarantine"
	trafficSpoolEntrySuffix      = ".entry.json"
	trafficSpoolTempPrefix       = ".traffic-tmp-"
)

type trafficSpoolEntry struct {
	Version         int               `json:"version"`
	InstallationID  string            `json:"installationId"`
	Target          string            `json:"target"`
	Instance        string            `json:"instance"`
	BatchID         uint64            `json:"batchId"`
	BatchDigest     string            `json:"batchDigest"`
	PreviousKnown   bool              `json:"previousKnown"`
	PreviousExists  bool              `json:"previousExists,omitempty"`
	PreviousBatchID uint64            `json:"previousBatchId"`
	PreviousDigest  string            `json:"previousDigest"`
	CyclesKnown     bool              `json:"cyclesKnown"`
	SampleCycles    map[uint64]int64  `json:"sampleCycles,omitempty"`
	EnableTraffic   bool              `json:"enableTraffic"`
	BucketSeconds   int64             `json:"bucketSeconds"`
	Batch           core.TrafficBatch `json:"batch"`
	PersistedAt     int64             `json:"persistedAt"`
	Checksum        string            `json:"checksum"`
}

type trafficLedgerInstance struct {
	LastBatchID uint64 `json:"lastBatchId"`
	LastDigest  string `json:"lastDigest"`
	Retired     bool   `json:"retired"`
	UpdatedAt   int64  `json:"updatedAt"`
}

type trafficSpoolLedger struct {
	Version         int                              `json:"version"`
	InstallationID  string                           `json:"installationId"`
	Target          string                           `json:"target"`
	LastInstance    string                           `json:"lastInstance,omitempty"`
	LastBatchID     uint64                           `json:"lastBatchId,omitempty"`
	LastDigest      string                           `json:"lastDigest,omitempty"`
	BlockedReason   string                           `json:"blockedReason,omitempty"`
	BlockedInstance string                           `json:"blockedInstance,omitempty"`
	BlockedBatchID  uint64                           `json:"blockedBatchId,omitempty"`
	BlockedDigest   string                           `json:"blockedDigest,omitempty"`
	BlockedFile     string                           `json:"blockedFile,omitempty"`
	BlockedAt       int64                            `json:"blockedAt,omitempty"`
	Instances       map[string]trafficLedgerInstance `json:"instances"`
	Checksum        string                           `json:"checksum"`
}

type trafficAccountingSpool struct {
	dir            string
	pendingDir     string
	quarantineDir  string
	installationID string
}

func newTrafficAccountingSpool(dir string) (*trafficAccountingSpool, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: spool directory is required", ErrTrafficSpoolUnsafe)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTrafficSpoolUnsafe, err)
	}
	abs = filepath.Clean(abs)
	s := &trafficAccountingSpool{
		dir:           abs,
		pendingDir:    filepath.Join(abs, trafficSpoolPendingDir),
		quarantineDir: filepath.Join(abs, trafficSpoolQuarantineDir),
	}
	if err := ensureTrafficPrivateDir(abs); err != nil {
		return nil, err
	}
	if err := s.validate(); err != nil {
		return nil, err
	}
	release, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.pruneTempFiles(); err != nil {
		return nil, err
	}
	installID, err := s.loadOrCreateInstallation()
	if err != nil {
		return nil, err
	}
	s.installationID = installID
	if _, err := s.loadLedger(); err != nil {
		return nil, err
	}
	return s, nil
}

func ensureTrafficPrivateDir(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return fmt.Errorf("%w: create %s: %v", ErrTrafficSpoolUnsafe, path, err)
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return fmt.Errorf("%w: inspect %s: %v", ErrTrafficSpoolUnsafe, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: %s must be a real directory", ErrTrafficSpoolUnsafe, path)
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%w: %s permissions %04o, want 0700", ErrTrafficSpoolUnsafe, path, info.Mode().Perm())
	}
	if !trafficFileOwnedByUser(info) {
		return fmt.Errorf("%w: %s is not owned by the current user", ErrTrafficSpoolUnsafe, path)
	}
	return nil
}

func (s *trafficAccountingSpool) validate() error {
	if err := ensureTrafficPrivateDir(s.dir); err != nil {
		return err
	}
	if err := ensureTrafficPrivateDir(s.pendingDir); err != nil {
		return err
	}
	return ensureTrafficPrivateDir(s.quarantineDir)
}

func (s *trafficAccountingSpool) lock() (func(), error) {
	path := filepath.Join(s.dir, trafficSpoolLockFile)
	f, err := trafficOpenNoFollow(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("%w: open lock: %v", ErrTrafficSpoolUnsafe, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%w: stat lock: %v", ErrTrafficSpoolUnsafe, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !trafficFileOwnedByUser(info) {
		_ = f.Close()
		return nil, fmt.Errorf("%w: lock file has unsafe type, permissions or owner", ErrTrafficSpoolUnsafe)
	}
	release, err := trafficLockSpool(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return release, nil
}

func (s *trafficAccountingSpool) pruneTempFiles() error {
	for _, dir := range []string{s.dir, s.pendingDir, s.quarantineDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		removed := false
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), trafficSpoolTempPrefix) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if err := os.Remove(filepath.Join(dir, entry.Name())); err == nil {
				removed = true
			}
		}
		if removed {
			if err := syncTrafficDir(dir); err != nil {
				return err
			}
		}
	}
	return nil
}

func syncTrafficDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (s *trafficAccountingSpool) loadOrCreateInstallation() (string, error) {
	path := filepath.Join(s.dir, trafficSpoolInstallationFile)
	if id, err := s.readInstallation(path); err == nil {
		return id, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw[:])
	tmp, err := os.CreateTemp(s.dir, trafficSpoolTempPrefix+"install-*")
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrTrafficSpoolUnsafe, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", err
	}
	if _, err := tmp.WriteString(id); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Link(tmpName, path); err != nil {
		if os.IsExist(err) {
			return s.readInstallation(path)
		}
		return "", err
	}
	if err := syncTrafficDir(s.dir); err != nil {
		return "", err
	}
	return id, nil
}

func (s *trafficAccountingSpool) readInstallation(path string) (string, error) {
	f, err := trafficOpenNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !trafficFileOwnedByUser(info) {
		return "", fmt.Errorf("%w: installation file has unsafe type, permissions or owner", ErrTrafficSpoolUnsafe)
	}
	if info.Size() > 128 {
		return "", fmt.Errorf("%w: installation file is oversized", ErrTrafficSpoolUnsafe)
	}
	raw := make([]byte, info.Size())
	if _, err := f.Read(raw); err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(raw))
	if len(id) != 32 {
		return "", fmt.Errorf("%w: installation identity is invalid", ErrTrafficSpoolUnsafe)
	}
	if _, err := hex.DecodeString(id); err != nil {
		return "", fmt.Errorf("%w: installation identity is not hex", ErrTrafficSpoolUnsafe)
	}
	return id, nil
}

func (l *trafficSpoolLedger) computeChecksum() string {
	copy := *l
	copy.Checksum = ""
	data, _ := json.Marshal(copy)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *trafficAccountingSpool) loadLedger() (*trafficSpoolLedger, error) {
	path := filepath.Join(s.dir, trafficSpoolLedgerFile)
	f, err := trafficOpenNoFollow(path, os.O_RDONLY, 0)
	if os.IsNotExist(err) {
		ledger := &trafficSpoolLedger{
			Version:        trafficSpoolVersion,
			InstallationID: s.installationID,
			Instances:      map[string]trafficLedgerInstance{},
		}
		if err := s.saveLedger(ledger); err != nil {
			return nil, err
		}
		return ledger, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: open ledger: %v", ErrTrafficSpoolUnsafe, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !trafficFileOwnedByUser(info) {
		return nil, fmt.Errorf("%w: ledger file has unsafe type, permissions or owner", ErrTrafficSpoolUnsafe)
	}
	if info.Size() <= 0 || info.Size() > TrafficAccountingMaxLedgerBytes {
		return nil, fmt.Errorf("%w: ledger file has invalid size", ErrTrafficSpoolUnsafe)
	}
	raw := make([]byte, info.Size())
	if _, err := f.Read(raw); err != nil {
		return nil, err
	}
	var ledger trafficSpoolLedger
	if err := json.Unmarshal(raw, &ledger); err != nil {
		return nil, fmt.Errorf("%w: decode ledger: %v", ErrTrafficSpoolUnsafe, err)
	}
	if ledger.Version != trafficSpoolVersion || ledger.InstallationID != s.installationID {
		return nil, fmt.Errorf("%w: ledger version/installation mismatch", ErrTrafficSpoolUnsafe)
	}
	if ledger.Checksum == "" || ledger.Checksum != ledger.computeChecksum() {
		return nil, fmt.Errorf("%w: ledger checksum mismatch", ErrTrafficSpoolUnsafe)
	}
	if ledger.Target != "" && !validTrafficTargetIdentity(ledger.Target) {
		return nil, fmt.Errorf("%w: ledger target identity is invalid", ErrTrafficSpoolUnsafe)
	}
	if ledger.LastBatchID == 0 {
		if ledger.LastDigest != "" || ledger.LastInstance != "" {
			return nil, fmt.Errorf("%w: ledger anchor watermark invalid", ErrTrafficSpoolUnsafe)
		}
	} else if ledger.LastInstance == "" || len(ledger.LastDigest) != 64 {
		return nil, fmt.Errorf("%w: ledger anchor identity invalid", ErrTrafficSpoolUnsafe)
	}
	if ledger.BlockedReason != "" {
		if ledger.BlockedAt <= 0 || len(ledger.BlockedReason) > 64 || len(ledger.BlockedInstance) > 128 {
			return nil, fmt.Errorf("%w: ledger blocked metadata invalid", ErrTrafficSpoolUnsafe)
		}
		if ledger.BlockedDigest != "" && len(ledger.BlockedDigest) != 64 {
			return nil, fmt.Errorf("%w: ledger blocked digest invalid", ErrTrafficSpoolUnsafe)
		}
	} else if ledger.BlockedInstance != "" || ledger.BlockedBatchID != 0 || ledger.BlockedDigest != "" || ledger.BlockedFile != "" || ledger.BlockedAt != 0 {
		return nil, fmt.Errorf("%w: ledger blocked metadata inconsistent", ErrTrafficSpoolUnsafe)
	}
	if ledger.Instances == nil {
		ledger.Instances = map[string]trafficLedgerInstance{}
	}
	for instance, item := range ledger.Instances {
		if strings.TrimSpace(instance) == "" || len(instance) > 128 {
			return nil, fmt.Errorf("%w: ledger instance key invalid", ErrTrafficSpoolUnsafe)
		}
		if item.LastBatchID == 0 {
			if item.LastDigest != "" {
				return nil, fmt.Errorf("%w: ledger watermark invalid", ErrTrafficSpoolUnsafe)
			}
		} else if len(item.LastDigest) != 64 {
			return nil, fmt.Errorf("%w: ledger digest invalid", ErrTrafficSpoolUnsafe)
		}
	}
	return &ledger, nil
}

func (s *trafficAccountingSpool) saveLedger(ledger *trafficSpoolLedger) error {
	return s.saveLedgerKeep(ledger, nil)
}

type trafficLedgerCandidate struct {
	name string
	item trafficLedgerInstance
}

// saveLedgerKeep prunes the instance map to the anchor, caller-kept instances
// (pending entries) and a bounded recent set, then enforces the same 1 MiB
// limit loadLedger accepts. Old retired/confirmed instances dropped from the
// local ledger remain authoritative in the database traffic_checkpoints rows,
// preserving retired and old-replay boundaries.
func (s *trafficAccountingSpool) saveLedgerKeep(ledger *trafficSpoolLedger, keep map[string]bool) error {
	if ledger == nil {
		return errors.New("nil traffic ledger")
	}
	mandatory := make(map[string]bool, len(keep)+1)
	if ledger.LastInstance != "" {
		mandatory[ledger.LastInstance] = true
	}
	for instance := range keep {
		if strings.TrimSpace(instance) != "" {
			mandatory[instance] = true
		}
	}
	retained := make(map[string]trafficLedgerInstance)
	var candidates []trafficLedgerCandidate
	for name, item := range ledger.Instances {
		if mandatory[name] {
			retained[name] = item
			continue
		}
		candidates = append(candidates, trafficLedgerCandidate{name: name, item: item})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].item.UpdatedAt != candidates[j].item.UpdatedAt {
			return candidates[i].item.UpdatedAt > candidates[j].item.UpdatedAt
		}
		return candidates[i].name < candidates[j].name
	})
	recent := candidates
	if len(recent) > TrafficAccountingLedgerRecentLimit {
		recent = recent[:TrafficAccountingLedgerRecentLimit]
	}
	for _, candidate := range recent {
		retained[candidate.name] = candidate.item
	}
	var data []byte
	var err error
	for {
		candidateLedger := *ledger
		candidateLedger.Version = trafficSpoolVersion
		candidateLedger.InstallationID = s.installationID
		candidateLedger.Instances = retained
		candidateLedger.Checksum = candidateLedger.computeChecksum()
		data, err = json.MarshalIndent(&candidateLedger, "", "  ")
		if err != nil {
			return err
		}
		if len(data) <= TrafficAccountingMaxLedgerBytes {
			*ledger = candidateLedger
			break
		}
		if len(recent) == 0 {
			return fmt.Errorf("%w: %d mandatory instances still need %d bytes (limit %d)", ErrTrafficLedgerFull, len(retained), len(data), TrafficAccountingMaxLedgerBytes)
		}
		last := recent[len(recent)-1]
		delete(retained, last.name)
		recent = recent[:len(recent)-1]
	}
	path := filepath.Join(s.dir, trafficSpoolLedgerFile)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !trafficFileOwnedByUser(info) {
			return fmt.Errorf("%w: ledger target file has unsafe type, permissions or owner", ErrTrafficSpoolUnsafe)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, trafficSpoolTempPrefix+"ledger-*")
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTrafficSpoolUnsafe, err)
	}
	name := tmp.Name()
	defer os.Remove(name)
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
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return syncTrafficDir(s.dir)
}

func validTrafficTargetIdentity(target string) bool {
	if strings.HasPrefix(target, "sqlite:") {
		return len(target) > len("sqlite:")
	}
	if strings.HasPrefix(target, "postgres:") {
		return len(target) > len("postgres:")
	}
	return false
}

func trafficEntryFilename(instance string, batchID uint64) string {
	sum := sha256.Sum256([]byte(instance + "\x00" + strconv.FormatUint(batchID, 10)))
	return "entry-" + hex.EncodeToString(sum[:16]) + trafficSpoolEntrySuffix
}

func (s *trafficAccountingSpool) entryPath(instance string, batchID uint64) string {
	return filepath.Join(s.pendingDir, trafficEntryFilename(instance, batchID))
}

func (e *trafficSpoolEntry) computeChecksum() string {
	copy := *e
	copy.Checksum = ""
	data, _ := json.Marshal(copy)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *trafficAccountingSpool) validateEntry(e *trafficSpoolEntry, path string) error {
	if e.Version != trafficSpoolVersion {
		return fmt.Errorf("%w: unsupported entry version", ErrTrafficEntryCorrupt)
	}
	if e.InstallationID != s.installationID {
		return fmt.Errorf("%w: entry installation mismatch", ErrTrafficEntryCorrupt)
	}
	if e.Checksum == "" || e.Checksum != e.computeChecksum() {
		return fmt.Errorf("%w: entry checksum mismatch", ErrTrafficEntryCorrupt)
	}
	if e.Instance == "" || len(e.Instance) > 128 || e.BatchID == 0 || e.Batch.Instance != e.Instance || e.Batch.ID != e.BatchID {
		return fmt.Errorf("%w: entry batch identity invalid", ErrTrafficEntryCorrupt)
	}
	if filepath.Base(path) != trafficEntryFilename(e.Instance, e.BatchID) {
		return fmt.Errorf("%w: entry filename does not match batch identity", ErrTrafficEntryCorrupt)
	}
	if e.Target != "" && !validTrafficTargetIdentity(e.Target) {
		return fmt.Errorf("%w: entry target identity invalid", ErrTrafficEntryCorrupt)
	}
	if err := validateTrafficDigestHex(e.BatchDigest); err != nil {
		return fmt.Errorf("%w: %v", ErrTrafficEntryCorrupt, err)
	}
	if got := trafficBatchDigest(e.Batch); got != e.BatchDigest {
		return fmt.Errorf("%w: entry payload digest mismatch", ErrTrafficEntryCorrupt)
	}
	if e.PreviousExists && !e.PreviousKnown {
		return fmt.Errorf("%w: entry previousExists without previousKnown", ErrTrafficEntryCorrupt)
	}
	if e.PreviousBatchID == 0 {
		if e.PreviousDigest != "" {
			return fmt.Errorf("%w: entry previous watermark invalid", ErrTrafficEntryCorrupt)
		}
	} else if err := validateTrafficDigestHex(e.PreviousDigest); err != nil {
		return fmt.Errorf("%w: entry previous digest: %v", ErrTrafficEntryCorrupt, err)
	}
	if e.BucketSeconds < 1 {
		return fmt.Errorf("%w: entry bucket seconds invalid", ErrTrafficEntryCorrupt)
	}
	if err := validateTrafficBatchPayload(e.Batch); err != nil {
		return fmt.Errorf("%w: %v", ErrTrafficEntryCorrupt, err)
	}
	return nil
}

func (s *trafficAccountingSpool) readEntryFile(path string) (*trafficSpoolEntry, int64, error) {
	f, err := trafficOpenNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: open entry: %v", ErrTrafficEntryCorrupt, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("%w: stat entry: %v", ErrTrafficEntryCorrupt, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !trafficFileOwnedByUser(info) {
		return nil, 0, fmt.Errorf("%w: entry has unsafe type, permissions or owner", ErrTrafficEntryCorrupt)
	}
	if info.Size() <= 0 || info.Size() > TrafficAccountingMaxEntryBytes {
		return nil, 0, fmt.Errorf("%w: entry size %d exceeds limit or is empty", ErrTrafficEntryCorrupt, info.Size())
	}
	raw := make([]byte, info.Size())
	if _, err := f.Read(raw); err != nil {
		return nil, 0, fmt.Errorf("%w: read entry: %v", ErrTrafficEntryCorrupt, err)
	}
	var entry trafficSpoolEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, 0, fmt.Errorf("%w: decode entry: %v", ErrTrafficEntryCorrupt, err)
	}
	if err := s.validateEntry(&entry, path); err != nil {
		return nil, 0, err
	}
	canonical, err := json.Marshal(&entry)
	if err != nil || !bytes.Equal(canonical, raw) {
		return nil, 0, fmt.Errorf("%w: entry bytes are not canonical/immutable", ErrTrafficEntryCorrupt)
	}
	return &entry, info.Size(), nil
}

func (s *trafficAccountingSpool) loadEntries() ([]trafficSpoolEntry, error) {
	dirEntries, err := os.ReadDir(s.pendingDir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(dirEntries))
	for _, item := range dirEntries {
		if item.IsDir() || !strings.HasSuffix(item.Name(), trafficSpoolEntrySuffix) {
			continue
		}
		names = append(names, item.Name())
	}
	sort.Strings(names)
	entries := make([]trafficSpoolEntry, 0, len(names))
	seen := make(map[string]bool)
	for _, name := range names {
		path := filepath.Join(s.pendingDir, name)
		entry, _, err := s.readEntryFile(path)
		if err != nil {
			qpath, qerr := s.quarantineFile(path, "corrupt")
			if qerr != nil {
				return nil, fmt.Errorf("quarantine corrupt entry %s: %v (original: %v)", name, qerr, err)
			}
			return nil, &TrafficQuarantineError{Reason: "corrupt", File: name, QuarantinePath: qpath, Err: err}
		}
		key := entry.Instance + "\x00" + strconv.FormatUint(entry.BatchID, 10)
		if seen[key] {
			qpath, qerr := s.quarantineFile(path, "duplicate")
			if qerr != nil {
				return nil, fmt.Errorf("quarantine duplicate entry %s: %v", name, qerr)
			}
			return nil, &TrafficQuarantineError{Reason: "duplicate", File: name, QuarantinePath: qpath, Err: ErrTrafficBatchConflict}
		}
		seen[key] = true
		entries = append(entries, *entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Instance != entries[j].Instance {
			return entries[i].Instance < entries[j].Instance
		}
		return entries[i].BatchID < entries[j].BatchID
	})
	return entries, nil
}

func (s *trafficAccountingSpool) writeEntry(entry *trafficSpoolEntry) error {
	path := s.entryPath(entry.Instance, entry.BatchID)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !trafficFileOwnedByUser(info) {
			return fmt.Errorf("%w: existing pending entry has unsafe type, permissions or owner", ErrTrafficSpoolUnsafe)
		}
		existing, _, readErr := s.readEntryFile(path)
		if readErr != nil {
			qpath, qerr := s.quarantineFile(path, "corrupt")
			if qerr != nil {
				return fmt.Errorf("quarantine corrupt pending entry: %v (original: %v)", qerr, readErr)
			}
			return &TrafficQuarantineError{Reason: "corrupt", File: filepath.Base(path), QuarantinePath: qpath, Err: readErr}
		}
		if existing.BatchDigest == entry.BatchDigest && existing.computeChecksum() == entryChecksumFor(entry) {
			// Immutable identical content already persisted; reuse it without
			// rewriting.
			return nil
		}
		return fmt.Errorf("%w: pending entry %s already exists with different content", ErrTrafficBatchConflict, filepath.Base(path))
	} else if !os.IsNotExist(err) {
		return err
	}

	entry.Version = trafficSpoolVersion
	entry.InstallationID = s.installationID
	entry.Checksum = entryChecksumFor(entry)
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if len(data) > TrafficAccountingMaxEntryBytes {
		return fmt.Errorf("%w: entry bytes %d exceed per-entry limit %d", ErrTrafficSpoolFull, len(data), TrafficAccountingMaxEntryBytes)
	}
	if err := s.checkQueueCapacity(int64(len(data))); err != nil {
		return err
	}
	if trafficAccountingSpoolWriteHook != nil {
		if err := trafficAccountingSpoolWriteHook(); err != nil {
			return err
		}
	}

	tmp, err := os.CreateTemp(s.pendingDir, trafficSpoolTempPrefix+"entry-*")
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTrafficSpoolFull, err)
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
			existing, _, readErr := s.readEntryFile(path)
			if readErr == nil && existing.BatchDigest == entry.BatchDigest && existing.computeChecksum() == entry.Checksum {
				return nil
			}
			if readErr != nil {
				return readErr
			}
			return fmt.Errorf("%w: pending entry %s appeared concurrently with different content", ErrTrafficBatchConflict, filepath.Base(path))
		}
		return err
	}
	return syncTrafficDir(s.pendingDir)
}

func entryChecksumFor(entry *trafficSpoolEntry) string {
	copy := *entry
	copy.Checksum = ""
	data, _ := json.Marshal(copy)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *trafficAccountingSpool) checkQueueCapacity(newBytes int64) error {
	dirEntries, err := os.ReadDir(s.pendingDir)
	if err != nil {
		return err
	}
	count := 0
	var total int64
	for _, item := range dirEntries {
		if item.IsDir() || !strings.HasSuffix(item.Name(), trafficSpoolEntrySuffix) {
			continue
		}
		info, err := item.Info()
		if err != nil {
			return err
		}
		count++
		total += info.Size()
	}
	if count+1 > TrafficAccountingMaxPendingEntries {
		return fmt.Errorf("%w: pending entries %d would exceed limit %d", ErrTrafficSpoolFull, count+1, TrafficAccountingMaxPendingEntries)
	}
	if total+newBytes > TrafficAccountingMaxPendingBytes {
		return fmt.Errorf("%w: pending bytes %d would exceed limit %d", ErrTrafficSpoolFull, total+newBytes, TrafficAccountingMaxPendingBytes)
	}
	return nil
}

func (s *trafficAccountingSpool) removeEntry(instance string, batchID uint64) error {
	path := s.entryPath(instance, batchID)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncTrafficDir(s.pendingDir)
}

func (s *trafficAccountingSpool) quarantineFile(path, reason string) (string, error) {
	if err := s.validate(); err != nil {
		return "", err
	}
	cleanReason := sanitizeTrafficReason(reason)
	hash := quarantineContentHash(path)
	target := filepath.Join(s.quarantineDir, filepath.Base(path)+"."+cleanReason+"."+hash+".quarantine")
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || !trafficFileOwnedByUser(info) {
			return "", fmt.Errorf("%w: existing quarantine evidence has unsafe type or owner", ErrTrafficSpoolUnsafe)
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		if err := syncTrafficDir(filepath.Dir(path)); err != nil {
			return "", err
		}
		return target, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Rename(path, target); err != nil {
		return "", err
	}
	if err := syncTrafficDir(filepath.Dir(path)); err != nil {
		return "", err
	}
	if err := syncTrafficDir(s.quarantineDir); err != nil {
		return "", err
	}
	return target, nil
}

func quarantineContentHash(path string) string {
	h := sha256.New()
	if f, err := trafficOpenNoFollow(path, os.O_RDONLY, 0); err == nil {
		_, _ = io.Copy(h, f)
		_ = f.Close()
		return hex.EncodeToString(h.Sum(nil)[:8])
	}
	info, _ := os.Lstat(path)
	fmt.Fprintf(h, "%s:%v:%d", path, info != nil, func() int64 {
		if info != nil {
			return info.Size()
		}
		return -1
	}())
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func sanitizeTrafficReason(reason string) string {
	var b strings.Builder
	for _, c := range reason {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			b.WriteRune(c)
		}
	}
	if b.Len() == 0 {
		return "isolated"
	}
	return b.String()
}
