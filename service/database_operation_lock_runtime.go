package service

import (
	"errors"
	"sync"
)

const databaseRuntimeOfflineLockFileName = ".runtime-offline.lock"

// ErrDatabaseRuntimeActive is returned when a running panel or an offline CLI
// restore already owns the same installation's runtime/offline lock.
var ErrDatabaseRuntimeActive = errors.New("another panel or offline restore is already running for this data folder; stop the running panel or wait for the offline restore to finish")

// ErrDatabaseLockUnsupported is returned on platforms without the Unix flock
// implementation; the running-panel/offline-restore lock never pretends success
// where inter-process exclusion is unavailable.
var ErrDatabaseLockUnsupported = errors.New("running panel and offline restore exclusion requires a supported Unix platform")

var databaseRuntimeLockMu sync.Mutex

// AcquireDatabaseRuntimeLock takes the same-installation running-panel lock for
// main.go:runApp before database/app initialization. It is independent from
// the maintenance lock, so normal runtime backups can still take the
// maintenance lock while the panel runs. The kernel releases it on process exit.
func AcquireDatabaseRuntimeLock() (func(), error) {
	return acquireDatabaseRuntimeOfflineLock()
}

// AcquireDatabaseOfflineRestoreLock takes the same lock as a running panel for
// CLI restore execution. The caller must already have passed preview, checks
// and explicit confirmation; cancellation must not acquire this lock.
func AcquireDatabaseOfflineRestoreLock() (func(), error) {
	return acquireDatabaseRuntimeOfflineLock()
}

func acquireDatabaseRuntimeOfflineLock() (func(), error) {
	if !databaseRuntimeLockMu.TryLock() {
		return nil, ErrDatabaseRuntimeActive
	}
	releaseFile, err := acquireRuntimeOfflineFileLock()
	if err != nil {
		databaseRuntimeLockMu.Unlock()
		if errors.Is(err, ErrDatabaseRuntimeActive) {
			return nil, ErrDatabaseRuntimeActive
		}
		return nil, err
	}
	return func() {
		releaseFile()
		databaseRuntimeLockMu.Unlock()
	}, nil
}
