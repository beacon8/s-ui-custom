package service

import "errors"

// CheckLegacyStatsBeforeDatabaseSwitch requires the caller to hold the shared
// database fence's exclusive switch slot until replacement finishes. The slot
// excludes the production SaveStats cron job, so the check needs only statsMu
// and does not take the legacy settlement lock or touch the tracker.
func CheckLegacyStatsBeforeDatabaseSwitch() error {
	statsMu.Lock()
	defer statsMu.Unlock()
	if uncertainStatsCommit != nil {
		return errors.New("traffic settlement outcome is unknown; database switch is blocked pending reconciliation")
	}
	if len(pendingStats) != 0 || len(pendingUsage) != 0 {
		return errors.New("traffic settlement is pending; retry the database switch after settlement succeeds")
	}
	return nil
}
