package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
)

func restoreDb(input string, assumeYes bool) {
	if input == "" {
		fmt.Println("restore failed: -input is required")
		os.Exit(1)
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		fmt.Println("restore failed:", err)
		os.Exit(1)
	}
	manifest, err := database.InspectBackup(input)
	if err != nil {
		fmt.Println("restore failed:", err)
		os.Exit(1)
	}
	printBackupScope(manifest)
	if err := database.CheckRestoreCompatibility(manifest); err != nil {
		fmt.Println("restore failed:", err)
		os.Exit(1)
	}
	if !assumeYes {
		if !confirm("Restore this backup? The current data is replaced after a safety backup: ") {
			fmt.Println("cancelled")
			return
		}
	}
	// The maintenance lock is taken only for the actual restore, after the
	// interactive confirmation, so a CLI waiting for a human does not block
	// panel backups or scheduled tasks.
	var result database.RestoreResult
	err = service.WithDatabaseOperation(func() error {
		var restoreErr error
		result, restoreErr = database.RestoreBackup(input)
		return restoreErr
	})
	if err != nil {
		fmt.Println("restore failed:", err)
		os.Exit(1)
	}
	fmt.Println("restore completed")
	fmt.Println("safety backup:", result.SafetyBackup)
}

func printBackupScope(manifest *database.BackupManifest) {
	fmt.Printf("Backup database: %s\n", manifest.DBType)
	fmt.Printf("Backup schema version: %s\n", manifest.SchemaVersion)
	fmt.Printf("Created at: %s\n", manifest.CreatedAt)
	if len(manifest.Excluded) > 0 {
		fmt.Println("Excluded tables (current data kept):", strings.Join(manifest.Excluded, ","))
	}
	for _, table := range manifest.Tables {
		fmt.Printf("  %-32s %d rows\n", table.Name, table.Rows)
	}
}
