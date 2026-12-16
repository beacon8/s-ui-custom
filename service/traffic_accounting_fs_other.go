//go:build !(linux || darwin || freebsd || openbsd || netbsd || dragonfly || android)

package service

import "os"

func trafficOpenNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag, perm)
}

func trafficFileOwnedByUser(info os.FileInfo) bool {
	return info != nil
}

// Non-unix builds (not a supported release target) still serialize goroutines
// through opMu; cross-process locking is only promised on Linux/macOS.
func trafficLockSpool(file *os.File) (func(), error) {
	return func() { _ = file.Close() }, nil
}
