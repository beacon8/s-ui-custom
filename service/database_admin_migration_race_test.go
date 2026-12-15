package service

import (
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
)

func TestMigrationOrphanCleanupSkipsWhileRunInProgressAndSkipsCrossProcessBusy(t *testing.T) {
	dir := setupMigrationSQLiteCurrent(t)
	seedMigrationSource(t)
	adminID := migrationAdminID(t)

	var nowUnix atomic.Int64
	nowUnix.Store(time.Now().Unix())
	svc := &DatabaseAdminService{Now: func() time.Time { return time.Unix(nowUnix.Load(), 0) }}

	view, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: adminID, SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	view2, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: adminID, SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	running := sessionForTest(t, view.MigrationID)
	pending := sessionForTest(t, view2.MigrationID)
	if running == nil || pending == nil {
		t.Fatal("expected two pending migration sessions")
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	previousHook := database.MigrationBeforeApplyHook
	database.MigrationBeforeApplyHook = func() error {
		close(entered)
		<-release
		return nil
	}
	defer func() { database.MigrationBeforeApplyHook = previousHook }()

	confirmErr := make(chan error, 1)
	go func() {
		_, err := svc.ConfirmMigration(adminID, view.MigrationID)
		confirmErr <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("confirm did not reach blocking migration hook")
	}

	// Busy and cancel must stay non-blocking and not be affected by cleanup.
	if _, err := svc.ConfirmMigration(adminID, view2.MigrationID); !errors.Is(err, ErrDatabaseOperationInProgress) {
		t.Fatalf("second confirm while running error = %v, want busy", err)
	}
	if sessionForTest(t, view2.MigrationID) == nil {
		t.Fatal("busy confirmation consumed the other preview")
	}
	cancelDone := make(chan error, 1)
	go func() { cancelDone <- svc.CancelMigration(adminID, view2.MigrationID) }()
	select {
	case err := <-cancelDone:
		if err != nil {
			t.Fatalf("cancel while another migration runs: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel blocked while another migration runs")
	}
	if _, err := os.Stat(pending.WorkDir); !os.IsNotExist(err) {
		t.Fatalf("cancelled preview workdir remained: %v", err)
	}

	// Advance the controllable clock past the running preview's expiry+grace
	// while the migration is still blocked. Status must return promptly and
	// must not remove the running workdir (or target).
	nowUnix.Store(time.Unix(running.ExpiresAt.Unix()+int64(migrationPreviewOrphanGrace/time.Second)+60, 0).Unix())
	statusDone := make(chan error, 1)
	go func() {
		_, err := svc.GetStatus()
		statusDone <- err
	}()
	select {
	case err := <-statusDone:
		if err != nil {
			t.Fatalf("GetStatus while migration running: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GetStatus blocked while migration running")
	}
	if _, err := os.Stat(running.WorkDir); err != nil {
		t.Fatalf("orphan scan removed in-flight migration workdir: %v", err)
	}
	if _, err := os.Stat(migrationTargetPathForID(view.TargetID)); !os.IsNotExist(err) {
		t.Fatalf("target appeared before migration hook released: %v", err)
	}

	unblock()
	select {
	case err := <-confirmErr:
		if err != nil {
			t.Fatalf("in-flight migration failed after cleanup probe: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("migration did not complete after hook release")
	}
	database.MigrationBeforeApplyHook = previousHook
	if _, err := os.Stat(running.WorkDir); !os.IsNotExist(err) {
		t.Fatalf("completed migration workdir remained: %v", err)
	}
	if info, err := os.Stat(migrationTargetPathForID(view.TargetID)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("completed migration target missing/unsafe: %v err=%v", info, err)
	}

	// A true orphan (process-restart simulation, no in-memory session) must
	// still be preserved while an external process owns the maintenance lock,
	// then removed once the lock is released.
	var orphanNow atomic.Int64
	orphanNow.Store(time.Now().Unix())
	osvc := &DatabaseAdminService{Now: func() time.Time { return time.Unix(orphanNow.Load(), 0) }}
	oview, err := osvc.PreflightMigration(MigrationPreflightRequest{
		ActorID: adminID, SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	orphan := sessionForTest(t, oview.MigrationID)
	if orphan == nil {
		t.Fatal("orphan test preview missing")
	}
	migrationSessionsMu.Lock()
	delete(migrationSessions, oview.MigrationID)
	if orphan.Timer != nil {
		orphan.Timer.Stop()
	}
	migrationSessionsMu.Unlock()

	holder, stdin, _, holderStderr := startExternalLockHolder(t, dir)
	orphanNow.Store(time.Unix(orphan.ExpiresAt.Unix()+int64(migrationPreviewOrphanGrace/time.Second)+60, 0).Unix())
	if _, err := osvc.GetStatus(); err != nil {
		t.Fatalf("GetStatus while external lock held: %v", err)
	}
	if _, err := os.Stat(orphan.WorkDir); err != nil {
		t.Fatalf("orphan removed while external maintenance lock held: %v", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := holder.Wait(); err != nil {
		t.Fatalf("external lock holder failed: %v stderr=%s", err, holderStderr.String())
	}
	if _, err := osvc.GetStatus(); err != nil {
		t.Fatalf("GetStatus after external lock released: %v", err)
	}
	if _, err := os.Stat(orphan.WorkDir); !os.IsNotExist(err) {
		t.Fatalf("true orphan was not cleaned after maintenance lock released: %v", err)
	}
}
