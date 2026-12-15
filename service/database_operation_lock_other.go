//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !android

package service

import "os"

// On platforms without flock this build still serializes goroutines within one
// process in WithDatabaseOperation; cross-process exclusion is only provided on
// the Unix/Linux release targets.
func acquireDatabaseOperationFileLock() (func(), error) {
	return func() {}, nil
}

func fileOwnedByCurrentUser(info os.FileInfo) bool {
	return info != nil
}
