package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
)

func backupDb(output string, exclude string) error {
	if output == "" {
		return errors.New("-output is required (use - for stdout)")
	}
	return service.WithDatabaseOperation(func() error {
		if err := checkOperationIntent(); err != nil {
			return err
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			return err
		}
		if output == "-" {
			if _, err := database.BuildBackup(os.Stdout, exclude); err != nil {
				return err
			}
			return nil
		}
		tmp, err := os.CreateTemp(filepath.Dir(output), ".s-ui-backup-*.tmp")
		if err != nil {
			return err
		}
		tmpPath := tmp.Name()
		manifest, buildErr := database.BuildBackup(tmp, exclude)
		closeErr := tmp.Close()
		if buildErr == nil {
			buildErr = closeErr
		}
		if buildErr != nil {
			os.Remove(tmpPath)
			return buildErr
		}
		if err := os.Chmod(tmpPath, 0o600); err != nil {
			os.Remove(tmpPath)
			return err
		}
		if err := os.Rename(tmpPath, output); err != nil {
			os.Remove(tmpPath)
			return err
		}
		fmt.Printf("backup saved to %s (%s, %d tables)\n", output, manifest.DBType, len(manifest.Tables))
		return nil
	})
}
