//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly || android

package service

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/logger"
)

const (
	databaseOperationLockDirName  = ".s-ui-locks"
	databaseOperationLockFileName = ".database-operation.lock"
)

func databaseOperationLockDir() string {
	return filepath.Join(config.GetDBFolderPath(), databaseOperationLockDirName)
}

func databaseOperationLockPath() string {
	return filepath.Join(databaseOperationLockDir(), databaseOperationLockFileName)
}

// acquireDatabaseOperationFileLock takes the non-blocking inter-process
// maintenance lock shared by the panel and CLI on one installation.
//
// The lock lives in a dedicated 0700 child directory under the configured data
// folder (never public /tmp), so systemd PrivateTmp does not isolate the panel
// from the CLI, and separate installations with different data folders do not
// share a lock. The parent data folder may be an operator-provided shared mount
// with existing permissions: its mode/owner is never changed. Unsafe lock
// paths (symlinked or non-directory data folder, symlinked/non-regular lock
// directory or lock file, non-private modes) are rejected instead of chmodded.
// The kernel releases the flock when the owning process exits.
func acquireDatabaseOperationFileLock() (func(), error) {
	return acquireDatabaseLockFile(databaseOperationLockFileName, "database maintenance lock", ErrDatabaseOperationInProgress)
}

func acquireRuntimeOfflineFileLock() (func(), error) {
	return acquireDatabaseLockFile(databaseRuntimeOfflineLockFileName, "database runtime/offline lock", ErrDatabaseRuntimeActive)
}

// acquireDatabaseLockFile takes one non-blocking inter-process flock in the
// installation-private .s-ui-locks directory. The same validation and lock
// lifetime rules are reused by the maintenance lock (.database-operation.lock)
// and the running-panel/offline-restore lock (.runtime-offline.lock).
func acquireDatabaseLockFile(fileName, lockLabel string, busyErr error) (func(), error) {
	unavailable := func() error {
		return errors.New("unable to acquire " + lockLabel)
	}
	parent := config.GetDBFolderPath()
	parentInfo, err := os.Lstat(parent)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			logger.Warning("unable to prepare database lock parent: ", err)
			return nil, unavailable()
		}
	} else if err != nil {
		logger.Warning("unable to inspect database lock parent: ", err)
		return nil, unavailable()
	} else if !parentInfo.IsDir() {
		logger.Warning("database lock parent is not a directory")
		return nil, unavailable()
	}

	lockDir := databaseOperationLockDir()
	dirInfo, err := os.Lstat(lockDir)
	if os.IsNotExist(err) {
		if mkErr := os.Mkdir(lockDir, 0o700); mkErr != nil && !os.IsExist(mkErr) {
			logger.Warning("unable to create database lock directory: ", mkErr)
			return nil, unavailable()
		}
		dirInfo, err = os.Lstat(lockDir)
	}
	if err != nil {
		logger.Warning("unable to inspect database lock directory: ", err)
		return nil, unavailable()
	}
	if !dirInfo.IsDir() {
		logger.Warning("database lock directory is not a regular directory")
		return nil, unavailable()
	}
	dirPerm := dirInfo.Mode().Perm()
	if dirPerm&0o077 != 0 || dirPerm&0o200 == 0 {
		logger.Warning("database lock directory has unsafe permissions")
		return nil, unavailable()
	}
	if !fileOwnedByCurrentUser(dirInfo) {
		logger.Warning("database lock directory is owned by another user")
		return nil, unavailable()
	}

	path := filepath.Join(lockDir, fileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		logger.Warning("unable to open database lock file: ", err)
		return nil, unavailable()
	}
	fileInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		logger.Warning("unable to inspect database lock file: ", err)
		return nil, unavailable()
	}
	if !fileInfo.Mode().IsRegular() {
		_ = f.Close()
		logger.Warning("database lock file is not a regular file")
		return nil, unavailable()
	}
	filePerm := fileInfo.Mode().Perm()
	if filePerm&0o077 != 0 || filePerm&0o600 != 0o600 {
		_ = f.Close()
		logger.Warning("database lock file has unsafe permissions")
		return nil, unavailable()
	}
	if !fileOwnedByCurrentUser(fileInfo) {
		_ = f.Close()
		logger.Warning("database lock file is owned by another user")
		return nil, unavailable()
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, busyErr
		}
		logger.Warning("unable to lock database lock file: ", err)
		return nil, unavailable()
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func fileOwnedByCurrentUser(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}
