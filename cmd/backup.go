package cmd

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
)

func backupDb(output string, exclude string) {
	if output == "" {
		fmt.Println("backup failed: -output is required (use - for stdout)")
		return
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		fmt.Println("backup failed:", err)
		return
	}
	if output == "-" {
		if _, err := database.BuildBackup(os.Stdout, exclude); err != nil {
			fmt.Fprintln(os.Stderr, "backup failed:", err)
			os.Exit(1)
		}
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(output), ".s-ui-backup-*.tmp")
	if err != nil {
		fmt.Println("backup failed:", err)
		return
	}
	tmpPath := tmp.Name()
	manifest, buildErr := database.BuildBackup(tmp, exclude)
	closeErr := tmp.Close()
	if buildErr == nil {
		buildErr = closeErr
	}
	if buildErr != nil {
		os.Remove(tmpPath)
		fmt.Println("backup failed:", buildErr)
		os.Exit(1)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		os.Remove(tmpPath)
		fmt.Println("backup failed:", err)
		os.Exit(1)
	}
	if err := os.Rename(tmpPath, output); err != nil {
		os.Remove(tmpPath)
		fmt.Println("backup failed:", err)
		os.Exit(1)
	}
	fmt.Printf("backup saved to %s (%s, %d tables)\n", output, manifest.DBType, len(manifest.Tables))
}
