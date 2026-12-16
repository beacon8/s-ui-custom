package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
)

// afterRestorePreviewRevalidate is a test seam invoked after the last outer
// fingerprint check and immediately before the restore call, to reproduce a
// swap at the last outer boundary. Nil in production; it is never read from
// environment settings or command-line flags.
var afterRestorePreviewRevalidate func(path string)

// beforeRestoreExecutionHook is a test seam invoked after the offline and
// maintenance locks are acquired and before preview revalidation/InitDB/restore.
// Nil in production; it is never read from environment settings or CLI flags.
var beforeRestoreExecutionHook func()

// backupFingerprint identifies the exact bytes the operator previewed without
// opening or migrating the configured database.
func backupFingerprint(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// revalidateRestorePreview re-checks the file and same-backend compatibility
// after the maintenance lock is taken. The operator confirmed one specific
// preview; a changed file or changed manifest is refused before InitDB writes
// anything to the business database.
func revalidateRestorePreview(input, fingerprint string, preview *database.BackupManifest) error {
	currentFingerprint, _, err := backupFingerprint(input)
	if err != nil {
		return err
	}
	if currentFingerprint != fingerprint {
		return fmt.Errorf("backup file changed after confirmation; restore aborted")
	}
	manifest, err := database.InspectBackupFile(input)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(manifest, preview) {
		return fmt.Errorf("backup content changed after confirmation; restore aborted")
	}
	if err := database.CheckRestoreCompatibility(manifest); err != nil {
		return err
	}
	return nil
}

func restoreDb(input string, assumeYes bool) {
	if input == "" {
		fmt.Println("restore failed: -input is required")
		os.Exit(1)
	}
	// Preview with the standalone .suibak inspector: no database handle is
	// opened and no schema migration/version update can happen while another
	// process holds the maintenance lock or while waiting for a human.
	fingerprint, _, err := backupFingerprint(input)
	if err != nil {
		fmt.Println("restore failed:", err)
		os.Exit(1)
	}
	manifest, err := database.InspectBackupFile(input)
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

	code := runConfirmedRestoreWithLocks(input, fingerprint, manifest)
	if code != 0 {
		os.Exit(code)
	}
}

// runConfirmedRestoreWithLocks acquires the same-installation offline lock
// only after confirmation, then the maintenance lock, and releases both before
// returning so restoreDb can exit without skipping deferred releases.
func runConfirmedRestoreWithLocks(input, fingerprint string, manifest *database.BackupManifest) int {
	offlineRelease, err := service.AcquireDatabaseOfflineRestoreLock()
	if err != nil {
		fmt.Println("restore failed:", err)
		return 1
	}
	defer offlineRelease()

	var result database.RestoreResult
	err = service.WithDatabaseOperation(func() error {
		if beforeRestoreExecutionHook != nil {
			beforeRestoreExecutionHook()
		}
		if err := revalidateRestorePreview(input, fingerprint, manifest); err != nil {
			return err
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			return err
		}
		// Re-check the confirmed bytes immediately before restoring and pass the
		// original preview manifest through RestoreBackupConfirmed so the inner
		// reopened-stream validation binds the confirmed content, not a later
		// replacement file.
		if current, _, err := backupFingerprint(input); err != nil {
			return err
		} else if current != fingerprint {
			return fmt.Errorf("backup file changed before restore; restore aborted")
		}
		if afterRestorePreviewRevalidate != nil {
			afterRestorePreviewRevalidate(input)
		}
		var restoreErr error
		result, restoreErr = database.RestoreBackupConfirmed(input, manifest)
		return restoreErr
	})
	if err != nil {
		fmt.Println("restore failed:", err)
		return 1
	}
	fmt.Println("restore completed")
	fmt.Println("safety backup:", result.SafetyBackup)
	return 0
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
