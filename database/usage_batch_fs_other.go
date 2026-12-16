//go:build !(linux || darwin || freebsd || openbsd || netbsd || dragonfly || android)

package database

import "os"

func sqliteTargetFileIdentity(info os.FileInfo) (string, error) {
	if info == nil {
		return "", os.ErrInvalid
	}
	return "noid", nil
}
