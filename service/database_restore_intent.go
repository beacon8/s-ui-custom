package service

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/alireza0/s-ui/config"
)

const (
	restoreIntentDirName  = ".s-ui-restore"
	restoreIntentFileName = "intent.json"
	restoreIntentVersion  = 1
	restoreIntentOp       = "cli-restore"
	restoreIntentMaxBytes = 2048
)

var (
	// ErrPendingRestoreIntent blocks panel startup and repeated CLI restores
	// until an operator verifies/recovers the interrupted restore through the
	// separate managed procedure. There is no in-process bypass or age expiry.
	ErrPendingRestoreIntent = errors.New("unresolved database restore intent detected; manual verification is required before starting the panel or retrying restore")
	// ErrRestoreIntentUnavailable reports residual, corrupt, unreadable or
	// unsafe restore intent state. It always fails closed.
	ErrRestoreIntentUnavailable = errors.New("database restore intent state is unsafe, unreadable, or corrupt; manual verification is required")
	ErrRestoreIntentWrite       = errors.New("unable to record database restore intent; manual verification is required before retrying")
)

type restoreIntentState struct {
	Version       int    `json:"version"`
	Operation     string `json:"operation"`
	BackupSHA256  string `json:"backupSha256"`
	IntentID      string `json:"intentId"`
	CreatedAtUnix int64  `json:"createdAtUnix"`
}

type restoreIntentInspection struct {
	exists bool
	dir    string
	path   string
	state  restoreIntentState
	raw    []byte
}

// RestoreIntent is the single durable pre-restore marker for one confirmed
// CLI restore. It is created only after all read-only checks and before
// InitDB/RestoreBackupConfirmed. Callers must clear it explicitly only after a
// definite rollback/non-replacement or after a successful commit whose panel
// session generation has been durably advanced; crashes leave it in place.
type RestoreIntent struct {
	dir   string
	path  string
	state restoreIntentState
	raw   []byte
}

func restoreIntentDirPath() string {
	return filepath.Join(config.GetDBFolderPath(), restoreIntentDirName)
}

func restoreIntentFilePath() string {
	return filepath.Join(restoreIntentDirPath(), restoreIntentFileName)
}

func validRestoreIntentFingerprint(fingerprint string) bool {
	if len(fingerprint) != 64 || fingerprint != strings.ToLower(fingerprint) {
		return false
	}
	_, err := hex.DecodeString(fingerprint)
	return err == nil
}

func validRestoreIntentID(id string) bool {
	if len(id) != 32 || id != strings.ToLower(id) {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func validateRestoreIntentState(state restoreIntentState) error {
	if state.Version != restoreIntentVersion || state.Operation != restoreIntentOp ||
		state.CreatedAtUnix <= 0 || !validRestoreIntentFingerprint(state.BackupSHA256) ||
		!validRestoreIntentID(state.IntentID) {
		return ErrRestoreIntentUnavailable
	}
	return nil
}

func decodeRestoreIntentState(raw []byte) (restoreIntentState, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var state restoreIntentState
	if err := dec.Decode(&state); err != nil {
		return restoreIntentState{}, ErrRestoreIntentUnavailable
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return restoreIntentState{}, ErrRestoreIntentUnavailable
	}
	if err := validateRestoreIntentState(state); err != nil {
		return restoreIntentState{}, err
	}
	return state, nil
}

func syncRestoreIntentDirectory(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func restoreIntentOwnedPrivate(info os.FileInfo, wantDir bool) bool {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !fileOwnedByCurrentUser(info) {
		return false
	}
	if wantDir {
		return info.IsDir() && info.Mode().Perm() == 0o700
	}
	return info.Mode().IsRegular() && info.Mode().Perm() == 0o600
}

func readRestoreIntentFile(dir, path string) (restoreIntentState, []byte, error) {
	dirInfo, err := os.Lstat(dir)
	if err != nil || !restoreIntentOwnedPrivate(dirInfo, true) {
		return restoreIntentState{}, nil, ErrRestoreIntentUnavailable
	}
	info, err := os.Lstat(path)
	if err != nil || !restoreIntentOwnedPrivate(info, false) || info.Size() <= 0 || info.Size() > restoreIntentMaxBytes {
		return restoreIntentState{}, nil, ErrRestoreIntentUnavailable
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return restoreIntentState{}, nil, ErrRestoreIntentUnavailable
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !restoreIntentOwnedPrivate(opened, false) || opened.Size() <= 0 || opened.Size() > restoreIntentMaxBytes {
		return restoreIntentState{}, nil, ErrRestoreIntentUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(f, restoreIntentMaxBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > restoreIntentMaxBytes {
		return restoreIntentState{}, nil, ErrRestoreIntentUnavailable
	}
	state, err := decodeRestoreIntentState(raw)
	if err != nil {
		return restoreIntentState{}, nil, ErrRestoreIntentUnavailable
	}
	return state, raw, nil
}

func inspectRestoreIntent() (restoreIntentInspection, error) {
	parent := config.GetDBFolderPath()
	if parent == "" {
		return restoreIntentInspection{}, ErrRestoreIntentUnavailable
	}
	parentInfo, err := os.Lstat(parent)
	if err != nil || parentInfo.Mode()&os.ModeSymlink != 0 || !parentInfo.IsDir() {
		// Production checks always run after acquiring the runtime/offline lock,
		// which creates the data folder. A missing/uninspectable folder cannot
		// prove the marker is cleared, so fail closed.
		return restoreIntentInspection{}, ErrRestoreIntentUnavailable
	}
	dir := filepath.Join(parent, restoreIntentDirName)
	dirInfo, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return restoreIntentInspection{}, nil
	}
	if err != nil || !restoreIntentOwnedPrivate(dirInfo, true) {
		return restoreIntentInspection{}, ErrRestoreIntentUnavailable
	}
	path := filepath.Join(dir, restoreIntentFileName)
	state, raw, err := readRestoreIntentFile(dir, path)
	if err != nil {
		return restoreIntentInspection{}, err
	}
	return restoreIntentInspection{exists: true, dir: dir, path: path, state: state, raw: raw}, nil
}

// CheckPendingRestoreIntent fails closed on any residual, corrupt, unreadable
// or unsafe restore intent state. Normal startup, CLI preview and cancel call
// this read-only check but never create the intent directory/file.
func CheckPendingRestoreIntent() error {
	inspection, err := inspectRestoreIntent()
	if err != nil {
		return err
	}
	if inspection.exists {
		return ErrPendingRestoreIntent
	}
	return nil
}

func cleanupFailedRestoreIntent(dir, path, parent string, removeFile bool) {
	if removeFile {
		_ = os.Remove(path)
	}
	_ = syncRestoreIntentDirectory(dir)
	_ = os.Remove(dir)
	_ = syncRestoreIntentDirectory(parent)
}

// BeginRestoreIntent durably records the single pending CLI restore marker,
// syncing the file and directories before returning. It never overwrites an
// existing marker and never stores credentials, DSNs, cookies, keys or backup
// content.
func BeginRestoreIntent(backupSHA256 string) (*RestoreIntent, error) {
	if !validRestoreIntentFingerprint(backupSHA256) {
		return nil, errors.New("restore intent requires a valid backup fingerprint")
	}
	inspection, err := inspectRestoreIntent()
	if err != nil {
		return nil, err
	}
	if inspection.exists {
		return nil, ErrPendingRestoreIntent
	}
	parent := config.GetDBFolderPath()
	if parent == "" {
		return nil, ErrRestoreIntentUnavailable
	}
	parentInfo, err := os.Lstat(parent)
	if err != nil || parentInfo.Mode()&os.ModeSymlink != 0 || !parentInfo.IsDir() {
		return nil, ErrRestoreIntentUnavailable
	}
	dir := filepath.Join(parent, restoreIntentDirName)
	path := filepath.Join(dir, restoreIntentFileName)
	if err := os.Mkdir(dir, 0o700); err != nil {
		if os.IsExist(err) {
			return nil, ErrRestoreIntentUnavailable
		}
		return nil, ErrRestoreIntentWrite
	}
	if err := syncRestoreIntentDirectory(parent); err != nil {
		cleanupFailedRestoreIntent(dir, path, parent, false)
		return nil, ErrRestoreIntentWrite
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil || !restoreIntentOwnedPrivate(dirInfo, true) {
		cleanupFailedRestoreIntent(dir, path, parent, false)
		return nil, ErrRestoreIntentWrite
	}
	var intentIDBytes [16]byte
	if _, err := rand.Read(intentIDBytes[:]); err != nil {
		cleanupFailedRestoreIntent(dir, path, parent, false)
		return nil, ErrRestoreIntentWrite
	}
	state := restoreIntentState{
		Version:       restoreIntentVersion,
		Operation:     restoreIntentOp,
		BackupSHA256:  backupSHA256,
		IntentID:      hex.EncodeToString(intentIDBytes[:]),
		CreatedAtUnix: time.Now().Unix(),
	}
	raw, err := json.Marshal(state)
	if err != nil || len(raw) > restoreIntentMaxBytes {
		cleanupFailedRestoreIntent(dir, path, parent, false)
		return nil, ErrRestoreIntentWrite
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		cleanupFailedRestoreIntent(dir, path, parent, false)
		return nil, ErrRestoreIntentWrite
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		cleanupFailedRestoreIntent(dir, path, parent, true)
		return nil, ErrRestoreIntentWrite
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanupFailedRestoreIntent(dir, path, parent, true)
		return nil, ErrRestoreIntentWrite
	}
	if err := f.Close(); err != nil {
		cleanupFailedRestoreIntent(dir, path, parent, true)
		return nil, ErrRestoreIntentWrite
	}
	fileInfo, err := os.Lstat(path)
	if err != nil || !restoreIntentOwnedPrivate(fileInfo, false) {
		cleanupFailedRestoreIntent(dir, path, parent, true)
		return nil, ErrRestoreIntentWrite
	}
	if err := syncRestoreIntentDirectory(dir); err != nil {
		cleanupFailedRestoreIntent(dir, path, parent, true)
		return nil, ErrRestoreIntentWrite
	}
	diskState, diskRaw, err := readRestoreIntentFile(dir, path)
	if err != nil || diskState != state || !bytes.Equal(diskRaw, raw) {
		cleanupFailedRestoreIntent(dir, path, parent, true)
		return nil, ErrRestoreIntentWrite
	}
	return &RestoreIntent{dir: dir, path: path, state: state, raw: append([]byte(nil), raw...)}, nil
}

// Clear removes only the exact valid marker created by this handle. It fails
// closed without deleting changed, replaced, corrupt or unsafe state. A
// failure to durably sync removal leaves/recreates a residual directory so the
// next CheckPendingRestoreIntent (and panel startup) keeps blocking.
func (i *RestoreIntent) Clear() error {
	if i == nil || i.dir == "" || i.path == "" {
		return ErrRestoreIntentUnavailable
	}
	inspection, err := inspectRestoreIntent()
	if err != nil || !inspection.exists || inspection.dir != i.dir || inspection.path != i.path ||
		inspection.state != i.state || !bytes.Equal(inspection.raw, i.raw) {
		return ErrRestoreIntentUnavailable
	}
	entries, err := os.ReadDir(i.dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != restoreIntentFileName {
		return errors.New("unable to clear database restore intent; manual verification is required")
	}
	if err := os.Remove(i.path); err != nil {
		return errors.New("unable to clear database restore intent; manual verification is required")
	}
	if err := syncRestoreIntentDirectory(i.dir); err != nil {
		return errors.New("unable to clear database restore intent; manual verification is required")
	}
	dirInfo, err := os.Lstat(i.dir)
	if err != nil || !restoreIntentOwnedPrivate(dirInfo, true) {
		return errors.New("unable to clear database restore intent; manual verification is required")
	}
	if err := os.Remove(i.dir); err != nil {
		return errors.New("unable to clear database restore intent; manual verification is required")
	}
	parent := config.GetDBFolderPath()
	if err := syncRestoreIntentDirectory(parent); err != nil {
		// Removal durability cannot be proven; try to leave a visible residual
		// directory so subsequent checks continue to fail closed.
		_ = os.Mkdir(i.dir, 0o700)
		_ = syncRestoreIntentDirectory(parent)
		return errors.New("unable to clear database restore intent; manual verification is required")
	}
	return nil
}
