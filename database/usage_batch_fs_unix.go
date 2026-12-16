//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly || android

package database

import (
	"fmt"
	"os"
	"syscall"
)

// sqliteFileIdentity returns a stable file identity (device:inode) so a
// same-path replacement of a SQLite database is never mistaken for the same
// target merely because the canonical path string matches.
func sqliteTargetFileIdentity(info os.FileInfo) (string, error) {
	if info == nil {
		return "", fmt.Errorf("nil sqlite file info")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("sqlite file stat type unavailable")
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}
