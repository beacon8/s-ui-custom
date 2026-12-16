package cmd

import (
	"github.com/alireza0/s-ui/service"
)

// afterOperationIntentCheckHook is a test-only pause point invoked after the
// operation holds the maintenance lock and has checked the restore intent,
// before any database/target/output work. Production always nil; it never
// reads environment, request, or runtime configuration.
var afterOperationIntentCheckHook func()

// checkOperationIntent must run while the caller already holds the
// same-installation maintenance lock and before any DB check/InitDB/migration
// or target/output file work.
func checkOperationIntent() error {
	if err := service.CheckPendingRestoreIntent(); err != nil {
		return err
	}
	if afterOperationIntentCheckHook != nil {
		afterOperationIntentCheckHook()
	}
	return nil
}

// runMaintenanceGuarded runs fn under the existing non-blocking maintenance
// lock and checks restore intent inside that lock before fn can touch the
// database or files. It must not be nested inside another
// service.WithDatabaseOperation closure.
func runMaintenanceGuarded(fn func() error) error {
	return service.WithDatabaseOperation(func() error {
		if err := checkOperationIntent(); err != nil {
			return err
		}
		return fn()
	})
}

func runMaintenanceGuardedVoid(fn func()) error {
	return runMaintenanceGuarded(func() error {
		fn()
		return nil
	})
}
