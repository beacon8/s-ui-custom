//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !android

package service

import "os"

// On platforms without flock this build still serializes goroutines within one
// process in WithDatabaseOperation; cross-process exclusion is only provided on
// the Unix/Linux release targets.
func acquireDatabaseOperationFileLock() (func(), error) {
	return func() {}, nil
}

// The running-panel/offline-restore lock must never report success where no
// inter-process flock implementation exists.
func acquireRuntimeOfflineFileLock() (func(), error) {
	return nil, ErrDatabaseLockUnsupported
}

func fileOwnedByCurrentUser(info os.FileInfo) bool {
	return info != nil
}
