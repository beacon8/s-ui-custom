//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly || android

package service

import (
	"errors"
	"os"
	"syscall"
)

func trafficOpenNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, perm)
}

func trafficFileOwnedByUser(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

// trafficLockSpool takes the non-blocking exclusive inter-process lock. The
// kernel releases it when the processing owning the descriptor exits, so a
// crashed consumer never leaves a permanent stale lock file.
func trafficLockSpool(file *os.File) (func(), error) {
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrTrafficSpoolLocked
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
	}, nil
}
