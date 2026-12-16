package database

import "errors"

// IsMigrationCommitUncertain reports whether err wraps a database commit whose
// response was lost after the driver may already have committed. Restore and
// import callers use this existing error classification instead of matching
// error text: a definite validation/rollback error remains retryable and does
// not invalidate selections, while a possibly-committed outcome must be
// quarantined until an operator verifies the live database.
func IsMigrationCommitUncertain(err error) bool {
	var target *migrationCommitUncertainError
	return errors.As(err, &target)
}
