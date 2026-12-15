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

const databaseOperationLockFileName = ".database-operation.lock"

// acquireDatabaseOperationFileLock takes the non-blocking inter-process
// maintenance lock shared by the panel and CLI on one installation. The lock
// file lives in the configured private data folder (never public /tmp), so
// systemd PrivateTmp does not isolate the panel from the CLI, and separate
// installations with different data folders do not share a lock. The kernel
// releases the flock when the owning process exits.
func acquireDatabaseOperationFileLock() (func(), error) {
	dir := config.GetDBFolderPath()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		logger.Warning("unable to prepare database operation lock directory: ", err)
		return nil, errors.New("unable to acquire database maintenance lock")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		logger.Warning("unable to secure database operation lock directory: ", err)
		return nil, errors.New("unable to acquire database maintenance lock")
	}
	path := filepath.Join(dir, databaseOperationLockFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		logger.Warning("unable to open database operation lock file: ", err)
		return nil, errors.New("unable to acquire database maintenance lock")
	}
	_ = f.Chmod(0o600)
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrDatabaseOperationInProgress
		}
		logger.Warning("unable to lock database operation file: ", err)
		return nil, errors.New("unable to acquire database maintenance lock")
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
