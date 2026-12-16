package api

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/logger"
)

const (
	panelSessionStateDirName  = ".s-ui-session"
	panelSessionStateFileName = "state.json"
	panelSessionStateVersion  = 1
	panelSessionKeyBytes      = 32
	panelSessionMaxFileBytes  = 4096
)

type panelSessionState struct {
	Version    int    `json:"version"`
	Generation uint64 `json:"generation"`
	AuthKey    string `json:"authKey"`
	EncKey     string `json:"encKey"`
}

type panelSessionEntry struct {
	mu      sync.RWMutex
	loaded  bool
	dir     string
	path    string
	state   panelSessionState
	authKey []byte
	encKey  []byte
}

var (
	panelSessionEntriesMu sync.Mutex
	panelSessionEntries   = map[string]*panelSessionEntry{}
	// beforePanelSessionStateOpenForTestHook is a test-only pause point between
	// the Lstat validation and the O_NOFOLLOW|O_NONBLOCK open. Production nil.
	beforePanelSessionStateOpenForTestHook func()
)

func panelSessionDirPath() string {
	return filepath.Join(config.GetDBFolderPath(), panelSessionStateDirName)
}

func panelSessionStatePath() string {
	return filepath.Join(panelSessionDirPath(), panelSessionStateFileName)
}

func panelSessionOwnedByCurrentUser(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

func panelSessionEntryForCurrentFolder() (*panelSessionEntry, error) {
	folder := config.GetDBFolderPath()
	if folder == "" {
		return nil, errors.New("panel session state is unavailable")
	}
	abs, err := filepath.Abs(folder)
	if err != nil {
		return nil, errors.New("panel session state is unavailable")
	}
	panelSessionEntriesMu.Lock()
	defer panelSessionEntriesMu.Unlock()
	if entry, ok := panelSessionEntries[abs]; ok {
		return entry, nil
	}
	entry := &panelSessionEntry{
		dir:  filepath.Join(abs, panelSessionStateDirName),
		path: filepath.Join(abs, panelSessionStateDirName, panelSessionStateFileName),
	}
	panelSessionEntries[abs] = entry
	return entry, nil
}

func ensurePanelSessionDirectory() (string, error) {
	parent := config.GetDBFolderPath()
	if parent == "" {
		return "", errors.New("panel session state is unavailable")
	}
	parentInfo, err := os.Lstat(parent)
	if os.IsNotExist(err) {
		if mkErr := os.MkdirAll(parent, 0o700); mkErr != nil {
			logger.Warning("unable to prepare panel session parent directory")
			return "", errors.New("panel session state is unavailable")
		}
		parentInfo, err = os.Lstat(parent)
	}
	if err != nil || parentInfo.Mode()&os.ModeSymlink != 0 || !parentInfo.IsDir() {
		logger.Warning("panel session parent path is unsafe")
		return "", errors.New("panel session state is unavailable")
	}
	dir := filepath.Join(parent, panelSessionStateDirName)
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		if mkErr := os.Mkdir(dir, 0o700); mkErr != nil && !os.IsExist(mkErr) {
			logger.Warning("unable to create panel session state directory")
			return "", errors.New("panel session state is unavailable")
		}
		info, err = os.Lstat(dir)
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !panelSessionOwnedByCurrentUser(info) || info.Mode().Perm() != 0o700 {
		logger.Warning("panel session state directory is unsafe")
		return "", errors.New("panel session state is unavailable")
	}
	return dir, nil
}

func decodePanelSessionState(raw []byte) (panelSessionState, []byte, []byte, error) {
	var disk panelSessionState
	if err := json.Unmarshal(raw, &disk); err != nil {
		return panelSessionState{}, nil, nil, errors.New("panel session state is corrupt")
	}
	if disk.Version != panelSessionStateVersion || disk.Generation == 0 {
		return panelSessionState{}, nil, nil, errors.New("panel session state is invalid")
	}
	authKey, err := base64.RawStdEncoding.DecodeString(disk.AuthKey)
	if err != nil || len(authKey) != panelSessionKeyBytes {
		return panelSessionState{}, nil, nil, errors.New("panel session signing key is invalid")
	}
	encKey, err := base64.RawStdEncoding.DecodeString(disk.EncKey)
	if err != nil || len(encKey) != panelSessionKeyBytes {
		return panelSessionState{}, nil, nil, errors.New("panel session encryption key is invalid")
	}
	return disk, authKey, encKey, nil
}

func readPanelSessionStateFile(path string) (panelSessionState, []byte, []byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return panelSessionState{}, nil, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
		!panelSessionOwnedByCurrentUser(info) || info.Mode().Perm() != 0o600 ||
		info.Size() <= 0 || info.Size() > panelSessionMaxFileBytes {
		return panelSessionState{}, nil, nil, errors.New("panel session state file is unsafe")
	}
	if beforePanelSessionStateOpenForTestHook != nil {
		beforePanelSessionStateOpenForTestHook()
	}
	// O_NONBLOCK makes a path swapped to a FIFO between Lstat and open return
	// immediately; f.Stat below then rejects it as a non-regular file instead
	// of blocking a request/switch on a writer that may never appear.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return panelSessionState{}, nil, nil, errors.New("panel session state file is unavailable")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !panelSessionOwnedByCurrentUser(opened) || opened.Mode().Perm() != 0o600 {
		return panelSessionState{}, nil, nil, errors.New("panel session state file is unsafe")
	}
	raw, err := io.ReadAll(io.LimitReader(f, panelSessionMaxFileBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > panelSessionMaxFileBytes {
		return panelSessionState{}, nil, nil, errors.New("panel session state file is unreadable")
	}
	return decodePanelSessionState(raw)
}

func randomPanelSessionKey() ([]byte, error) {
	key := make([]byte, panelSessionKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, errors.New("unable to generate panel session key")
	}
	return key, nil
}

func panelSessionDiskBytes(generation uint64, authKey, encKey []byte) ([]byte, error) {
	disk := panelSessionState{
		Version:    panelSessionStateVersion,
		Generation: generation,
		AuthKey:    base64.RawStdEncoding.EncodeToString(authKey),
		EncKey:     base64.RawStdEncoding.EncodeToString(encKey),
	}
	return json.Marshal(disk)
}

func syncPanelSessionDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func writeNewPanelSessionStateFile(dir, path string) (panelSessionState, []byte, []byte, error) {
	authKey, err := randomPanelSessionKey()
	if err != nil {
		return panelSessionState{}, nil, nil, err
	}
	encKey, err := randomPanelSessionKey()
	if err != nil {
		return panelSessionState{}, nil, nil, err
	}
	raw, err := panelSessionDiskBytes(1, authKey, encKey)
	if err != nil {
		return panelSessionState{}, nil, nil, errors.New("panel session state is unavailable")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if os.IsExist(err) {
		return panelSessionState{}, nil, nil, os.ErrExist
	}
	if err != nil {
		logger.Warning("unable to create panel session state file")
		return panelSessionState{}, nil, nil, errors.New("panel session state is unavailable")
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(path)
		}
	}()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return panelSessionState{}, nil, nil, errors.New("panel session state is unavailable")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return panelSessionState{}, nil, nil, errors.New("panel session state is unavailable")
	}
	if err := f.Close(); err != nil {
		return panelSessionState{}, nil, nil, errors.New("panel session state is unavailable")
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
		!panelSessionOwnedByCurrentUser(info) || info.Mode().Perm() != 0o600 {
		return panelSessionState{}, nil, nil, errors.New("panel session state file is unsafe")
	}
	if err := syncPanelSessionDirectory(dir); err != nil {
		return panelSessionState{}, nil, nil, errors.New("panel session state is unavailable")
	}
	ok = true
	return readPanelSessionStateFile(path)
}

func createPanelSessionState(dir, path string) (panelSessionState, []byte, []byte, error) {
	state, authKey, encKey, err := writeNewPanelSessionStateFile(dir, path)
	if errors.Is(err, os.ErrExist) {
		return readPanelSessionStateFile(path)
	}
	return state, authKey, encKey, err
}

func (e *panelSessionEntry) loadLocked() error {
	if e.loaded {
		return nil
	}
	dir, err := ensurePanelSessionDirectory()
	if err != nil {
		return err
	}
	e.dir = dir
	e.path = filepath.Join(dir, panelSessionStateFileName)
	state, authKey, encKey, err := readPanelSessionStateFile(e.path)
	if os.IsNotExist(err) {
		state, authKey, encKey, err = createPanelSessionState(dir, e.path)
	}
	if err != nil {
		return errors.New("panel session state is unavailable")
	}
	e.state = state
	e.authKey = authKey
	e.encKey = encKey
	e.loaded = true
	return nil
}

func panelSessionEntryForCurrentInstall() (*panelSessionEntry, error) {
	entry, err := panelSessionEntryForCurrentFolder()
	if err != nil {
		return nil, err
	}
	entry.mu.RLock()
	loaded := entry.loaded
	entry.mu.RUnlock()
	if loaded {
		return entry, nil
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if err := entry.loadLocked(); err != nil {
		return nil, err
	}
	return entry, nil
}

// PanelSessionStoreKeys returns the installation-private Cookie store keys.
// They live under the configured data folder, are independent from database
// backups/settings.secret, and are validated as owned 0700 directory + 0600
// regular files. Any unsafe or unreadable state fails closed.
func PanelSessionStoreKeys() ([]byte, []byte, error) {
	entry, err := panelSessionEntryForCurrentInstall()
	if err != nil {
		return nil, nil, err
	}
	entry.mu.RLock()
	defer entry.mu.RUnlock()
	return append([]byte(nil), entry.authKey...), append([]byte(nil), entry.encKey...), nil
}

func currentPanelSessionGeneration() (uint64, error) {
	entry, err := panelSessionEntryForCurrentInstall()
	if err != nil {
		return 0, err
	}
	entry.mu.RLock()
	defer entry.mu.RUnlock()
	if !entry.loaded || entry.state.Generation == 0 {
		return 0, errors.New("panel session state is unavailable")
	}
	return entry.state.Generation, nil
}

// advancePanelSessionGenerationAfterSwitch atomically persists a new session
// generation before the database switch's exclusive section ends. Even when
// persistence fails the in-memory generation advances so old cookies cannot
// keep authenticating; callers must quarantine the process on any error.
func advancePanelSessionGenerationAfterSwitch() error {
	entry, err := panelSessionEntryForCurrentInstall()
	if err != nil {
		return err
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if err := entry.loadLocked(); err != nil {
		return err
	}
	return advanceLoadedPanelSessionEntryLocked(entry)
}

func advanceLoadedPanelSessionEntryLocked(entry *panelSessionEntry) error {
	cachedGeneration := entry.state.Generation
	next := cachedGeneration + 1
	if next == 0 {
		return errors.New("panel session generation overflow")
	}
	// Invalidate old cookies in memory first, even if any validation or
	// persistence step below fails; callers quarantine on error.
	entry.state.Generation = next
	// Revalidate directory and the full on-disk state before replacing it.
	// Any key bytes, generation, or file-type/permission mismatch must fail
	// closed without overwriting or rolling back the original file.
	dir, err := ensurePanelSessionDirectory()
	if err != nil {
		return err
	}
	diskState, authKey, encKey, readErr := readPanelSessionStateFile(entry.path)
	if readErr != nil || len(authKey) != panelSessionKeyBytes || len(encKey) != panelSessionKeyBytes {
		return errors.New("panel session state changed unexpectedly")
	}
	if !bytes.Equal(authKey, entry.authKey) || !bytes.Equal(encKey, entry.encKey) {
		return errors.New("panel session state keys changed unexpectedly")
	}
	if diskState.Generation != cachedGeneration {
		return errors.New("panel session state generation changed unexpectedly")
	}
	raw, err := panelSessionDiskBytes(next, entry.authKey, entry.encKey)
	if err != nil {
		return errors.New("panel session state is unavailable")
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return errors.New("panel session state is unavailable")
	}
	tmpPath := filepath.Join(dir, ".state-"+hex.EncodeToString(suffix[:])+".tmp")
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return errors.New("panel session state is unavailable")
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return errors.New("panel session state is unavailable")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return errors.New("panel session state is unavailable")
	}
	if err := f.Close(); err != nil {
		return errors.New("panel session state is unavailable")
	}
	tmpInfo, err := os.Lstat(tmpPath)
	if err != nil || tmpInfo.Mode()&os.ModeSymlink != 0 || !tmpInfo.Mode().IsRegular() ||
		!panelSessionOwnedByCurrentUser(tmpInfo) || tmpInfo.Mode().Perm() != 0o600 {
		return errors.New("panel session state file is unsafe")
	}
	if err := os.Rename(tmpPath, entry.path); err != nil {
		return errors.New("panel session state is unavailable")
	}
	cleanup = false
	if err := syncPanelSessionDirectory(dir); err != nil {
		return errors.New("panel session state is unavailable")
	}
	return nil
}

// resetPanelSessionStateForTest clears cached session state only; files stay
// on disk. Production has no runtime reset path.
func resetPanelSessionStateForTest() {
	panelSessionEntriesMu.Lock()
	panelSessionEntries = map[string]*panelSessionEntry{}
	panelSessionEntriesMu.Unlock()
}

// CLIRestoreSessionState is an opaque single-use preflight binding for the
// install-private panel session state. It keeps the exact observed state
// identity in memory only; keys are never returned, logged, or serialized.
type CLIRestoreSessionState struct {
	mu       sync.Mutex
	used     bool
	snapshot cliSessionDiskSnapshot
}

func (s *CLIRestoreSessionState) String() string   { return "CLIRestoreSessionState" }
func (s *CLIRestoreSessionState) GoString() string { return "CLIRestoreSessionState" }

type cliSessionDiskSnapshot struct {
	parent      string
	dir         string
	path        string
	dirExists   bool
	stateExists bool
	state       panelSessionState
	authKey     []byte
	encKey      []byte
}

func inspectCLISessionStateDisk() (cliSessionDiskSnapshot, error) {
	unavailable := errors.New("panel session state is unsafe or unreadable; manual verification is required before restore")
	entry, err := panelSessionEntryForCurrentFolder()
	if err != nil {
		return cliSessionDiskSnapshot{}, unavailable
	}
	parent := filepath.Dir(entry.dir)
	parentInfo, err := os.Lstat(parent)
	if err != nil || parentInfo.Mode()&os.ModeSymlink != 0 || !parentInfo.IsDir() {
		return cliSessionDiskSnapshot{}, unavailable
	}
	snap := cliSessionDiskSnapshot{parent: parent, dir: entry.dir, path: entry.path}
	dirInfo, err := os.Lstat(entry.dir)
	if os.IsNotExist(err) {
		return snap, nil
	}
	if err != nil || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() ||
		!panelSessionOwnedByCurrentUser(dirInfo) || dirInfo.Mode().Perm() != 0o700 {
		return cliSessionDiskSnapshot{}, unavailable
	}
	snap.dirExists = true
	state, authKey, encKey, err := readPanelSessionStateFile(entry.path)
	if os.IsNotExist(err) {
		return snap, nil
	}
	if err != nil {
		return cliSessionDiskSnapshot{}, unavailable
	}
	snap.stateExists = true
	snap.state = state
	snap.authKey = authKey
	snap.encKey = encKey
	return snap, nil
}

// PrepareCLIRestoreSessionState performs the lock-protected read-only CLI
// preflight and returns a binding that must be passed to the post-commit
// finalizer. Missing state is allowed and bound as missing; existing unsafe,
// unreadable, corrupt, or non-advanceable state fails closed before writes.
func PrepareCLIRestoreSessionState() (*CLIRestoreSessionState, error) {
	snap, err := inspectCLISessionStateDisk()
	if err != nil {
		return nil, err
	}
	if snap.stateExists && snap.state.Generation == math.MaxUint64 {
		return nil, errors.New("panel session state generation is at its maximum and cannot be advanced; restore aborted before writing")
	}
	snap.authKey = append([]byte(nil), snap.authKey...)
	snap.encKey = append([]byte(nil), snap.encKey...)
	return &CLIRestoreSessionState{snapshot: snap}, nil
}

// AdvanceAfterRestoreCommit verifies the same installation/state identity that
// preflight observed and only then advances generation exactly once through
// the existing atomic writer. Any legal-but-changed/replaced/missing/appeared
// state fails closed without overwriting, adopting, rolling back, or repairing
// the original files.
func (s *CLIRestoreSessionState) AdvanceAfterRestoreCommit() error {
	if s == nil {
		return errors.New("panel session state preflight binding is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used {
		return errors.New("panel session state preflight binding was already used")
	}
	bound := s.snapshot
	if bound.parent == "" || bound.dir == "" || bound.path == "" {
		return errors.New("panel session state preflight binding is invalid")
	}
	entry, err := panelSessionEntryForCurrentFolder()
	if err != nil {
		return err
	}
	parent := filepath.Dir(entry.dir)
	if parent != bound.parent || entry.dir != bound.dir || entry.path != bound.path {
		return errors.New("panel session state installation changed after preflight; refusing to advance")
	}
	if bound.stateExists && bound.state.Generation == math.MaxUint64 {
		return errors.New("panel session state generation is at its maximum and cannot be advanced")
	}
	current, err := inspectCLISessionStateDisk()
	if err != nil {
		return errors.New("panel session state changed or became unsafe during restore; refusing to advance")
	}
	if current.parent != bound.parent || current.dir != bound.dir || current.path != bound.path ||
		current.dirExists != bound.dirExists || current.stateExists != bound.stateExists {
		return errors.New("panel session state changed during restore; refusing to advance")
	}
	if bound.stateExists {
		if current.state != bound.state || !bytes.Equal(current.authKey, bound.authKey) || !bytes.Equal(current.encKey, bound.encKey) {
			return errors.New("panel session state changed during restore; refusing to advance")
		}
		entry.mu.Lock()
		defer entry.mu.Unlock()
		entry.dir = bound.dir
		entry.path = bound.path
		entry.state = bound.state
		entry.authKey = append([]byte(nil), bound.authKey...)
		entry.encKey = append([]byte(nil), bound.encKey...)
		entry.loaded = true
		if err := advanceLoadedPanelSessionEntryLocked(entry); err != nil {
			return err
		}
		s.used = true
		return nil
	}
	// Bound as missing: never adopt an appeared state; create a fresh first
	// state only if the exact absence snapshot still holds, then advance once
	// through the same atomic writer.
	dir, err := ensurePanelSessionDirectory()
	if err != nil {
		return err
	}
	if dir != bound.dir {
		return errors.New("panel session state installation changed after preflight; refusing to advance")
	}
	state, authKey, encKey, err := writeNewPanelSessionStateFile(dir, bound.path)
	if errors.Is(err, os.ErrExist) {
		return errors.New("panel session state appeared during restore; refusing to advance")
	}
	if err != nil {
		return err
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	entry.dir = dir
	entry.path = bound.path
	entry.state = state
	entry.authKey = authKey
	entry.encKey = encKey
	entry.loaded = true
	if err := advanceLoadedPanelSessionEntryLocked(entry); err != nil {
		return err
	}
	s.used = true
	return nil
}
