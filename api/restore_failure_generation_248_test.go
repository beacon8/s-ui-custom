package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/cronjob"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"gorm.io/gorm"
)

var errRollback248 = errors.New("248 fixture forces a definite rollback")

type observedSwitch248 struct {
	db                  *gorm.DB
	generation          uint64
	visible, oldAllowed bool
	fence, admission    string
}

func observeSwitch248(old uint64) observedSwitch248 {
	generation, visible, reason := service.DatabaseSwitchFence.CaptureGeneration()
	allowed, admission := service.DatabaseSwitchFence.TryEnterNormalForGeneration(old)
	if allowed {
		service.DatabaseSwitchFence.EndNormal()
	}
	return observedSwitch248{database.GetDB(), generation, visible, allowed, reason, admission}
}

func checkSwitch248(t *testing.T, label string, state observedSwitch248, expected *gorm.DB, generation uint64, exclusive bool) {
	t.Helper()
	t.Logf("248 %s backend=%s db=%p expected_db=%p visible=%t generation=%d previous_generation_admitted=%t fence=%q admission=%q", label, expected.Dialector.Name(), state.db, expected, state.visible, state.generation, state.oldAllowed, state.fence, state.admission)
	if state.db != expected {
		t.Fatalf("%s database handle differs", label)
	}
	if exclusive {
		if state.visible || state.oldAllowed || state.fence != service.DatabaseSwitchBusyMessage || state.admission != service.DatabaseSwitchBusyMessage {
			t.Fatalf("%s was not exclusive: %+v", label, state)
		}
	} else if !state.visible || state.generation != generation || !state.oldAllowed || state.fence != "" || state.admission != "" {
		t.Fatalf("%s unexpectedly advanced or quarantined: %+v", label, state)
	}
}

func awaitSwitch248[T any](t *testing.T, ch <-chan T, label string) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
	panic("test stopped")
}

func rollbackScheduler248(t *testing.T) (*cronjob.CronJob, *core.Core, uint64) {
	t.Helper()
	c := core.NewCore()
	service.NewConfigService(c)
	t.Cleanup(func() { service.NewConfigService(nil) })
	if err := (&service.SettingService{}).SetMaintenance(true); err != nil {
		t.Fatal(err)
	}
	cron := fenceCronStart(t)
	generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
	if !ok {
		t.Fatalf("scheduler generation unavailable: %s", reason)
	}
	return cron, c, generation
}

func checkOldScheduler248(t *testing.T, cron *cronjob.CronJob, c *core.Core, changedHandle bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := cron.StopAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	stop := cron.DefaultTrafficStop()
	if stop == nil {
		t.Fatal("old scheduler did not retain its original stop binding")
	}
	retry, err := stop.StopCore(ctx, &service.ConfigService{}, c)
	t.Logf("248 original scheduler handle_changed=%t stop_retry=%t stop_error=%v", changedHandle, retry, err)
	if retry || err != nil {
		t.Fatalf("unexpected original scheduler result: retry=%t err=%v", retry, err)
	}
	cron.RetireDefaultTrafficStop(stop)
}

func marker248(t *testing.T, db *gorm.DB, id uint) string {
	t.Helper()
	var row model.Client
	if err := db.First(&row, id).Error; err != nil {
		t.Fatal(err)
	}
	return row.Remark
}

func TestRestoreDefiniteRollbackSwitchObservation248(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restartCalls atomic.Int32
		fenceSwapRestart(t, func() error { restartCalls.Add(1); return nil })
		srv, token, _ := clientResourceServer(t)
		cookie, tokenAuth := fenceAuthPair(srv, loginClientResource(t, srv), token)
		db := database.GetDB()
		cron, c, generation := rollbackScheduler248(t)
		id, _ := createConfirmTargetSentinel(t)
		backup := buildCurrentBackupForConfirmTest(t)
		if err := db.Model(&model.Client{}).Where("id=?", id).Update("remark", "248-restore-live").Error; err != nil {
			t.Fatal(err)
		}
		if marker248(t, db, id) != "248-restore-live" {
			t.Fatal("missing original live marker")
		}
		attempt := fencePreview(t, srv, cookie, "248-attempt.suibak", backup)
		untouched := fencePreview(t, srv, tokenAuth, "248-untouched.suibak", backup)
		previousHook := database.MigrationCommitHook
		atCommit := make(chan observedSwitch248, 1)
		allowRollback := make(chan struct{})
		release := sync.OnceFunc(func() { close(allowRollback) })
		result := make(chan fenceResult, 1)
		requestDone := make(chan struct{})
		database.MigrationCommitHook = func() error { atCommit <- observeSwitch248(generation); <-allowRollback; return errRollback248 }
		defer func() { release(); <-requestDone; database.MigrationCommitHook = previousHook }()
		go func() {
			defer close(requestDone)
			result <- fenceDoAuth(cookie, srv, http.MethodPost, "/restoreConfirm", "", `{"uploadId":"`+attempt.uploadID+`"}`)
		}()
		checkSwitch248(t, "restore_pre_commit_callback", awaitSwitch248(t, atCommit, "restore commit hook"), db, generation, true)
		readCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		if db.Dialector.Name() == "postgres" {
			var locked int64
			err := db.WithContext(readCtx).Raw(`SELECT count(*) FROM pg_locks WHERE relation = 'public.clients'::regclass AND mode = 'AccessExclusiveLock' AND granted`).Scan(&locked).Error
			cancel()
			if err != nil || locked != 1 {
				t.Fatalf("expected restore to hold the clients table lock: count=%d err=%v", locked, err)
			}
			t.Log("248 restore callback holds PostgreSQL clients ACCESS EXCLUSIVE; original marker was read before entering the transaction")
		} else {
			var row model.Client
			err := db.WithContext(readCtx).First(&row, id).Error
			cancel()
			if err != nil || row.Remark != "248-restore-live" {
				t.Fatalf("SQLite reader did not see original data during rollback callback: %v", err)
			}
			t.Logf("248 restore callback SQLite committed remark=%q", row.Remark)
		}
		denied := fenceDoAuth(tokenAuth, srv, http.MethodGet, "/databaseAdmin", "", "")
		fenceAssertBusy(t, denied.status, denied.msg, denied.raw)
		release()
		response := awaitSwitch248(t, result, "restore rollback response")
		if response.err != nil || response.status != http.StatusOK || response.msg.Success || !strings.Contains(response.msg.Msg, errRollback248.Error()) || restartCalls.Load() != 0 {
			t.Fatalf("unexpected rollback response: %d %s %v restarts=%d", response.status, response.raw, response.err, restartCalls.Load())
		}
		checkSwitch248(t, "restore_after_rollback_and_release", observeSwitch248(generation), db, generation, false)
		if marker248(t, db, id) != "248-restore-live" || fencePendingCount() != 1 {
			t.Fatal("restore rollback lost original data or unrelated preview")
		}
		if _, err := os.Stat(untouched.path); err != nil {
			t.Fatal(err)
		}
		admitted := fenceDoAuth(tokenAuth, srv, http.MethodGet, "/databaseAdmin", "", "")
		if admitted.err != nil || !admitted.msg.Success {
			t.Fatalf("original token was rejected: %d %s", admitted.status, admitted.raw)
		}
		t.Log("248 restore released with original remark=248-restore-live, original token, unrelated preview and no restart")
		checkOldScheduler248(t, cron, c, false)
	})
}

type importObservation248 struct {
	before, after observedSwitch248
	stage         database.ImportDBStage
	typed         bool
	err           error
}

func TestSQLiteImportFailureSwitchObservation248(t *testing.T) {
	testSQLiteImportFailureSwitchObservation248(t, legacySwitchTCP, false, "prewrite", "post_replacement_rollback", "rollback_while_scheduler_retires")
}

func testSQLiteImportFailureSwitchObservation248(t *testing.T, traffic func(*testing.T, *core.Core, identity.Principal, string, string), confirmed bool, cases ...string) {
	t.Helper()
	for _, name := range cases {
		represented := name != "prewrite"
		retiring := name == "rollback_while_scheduler_retires"
		t.Run(name, func(t *testing.T) {
			fenceReset(t)
			var restartCalls atomic.Int32
			fenceSwapRestart(t, func() error { restartCalls.Add(1); return nil })
			srv, token, _, panel := fenceStartSQLiteServer(t)
			cookie, tokenAuth := fenceAuthPair(srv, panel, token)
			db := database.GetDB()
			cron, c, generation := rollbackScheduler248(t)
			id, _ := createConfirmTargetSentinel(t)
			good := fenceSQLiteSnapshot(t)
			if err := db.Model(&model.Client{}).Where("id=?", id).Update("remark", "248-import-live").Error; err != nil {
				t.Fatal(err)
			}
			if marker248(t, db, id) != "248-import-live" {
				t.Fatal("missing original live marker")
			}
			preview := fencePreview(t, srv, cookie, "248-import-preserve.suibak", buildCurrentBackupForConfirmTest(t))
			oldFile, err := os.Stat(config.GetDBPath())
			if err != nil {
				t.Fatal(err)
			}
			oldPool, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			payload := []byte("invalid synthetic SQLite file")
			atMigration := make(chan observedSwitch248, 1)
			allowMigration := make(chan struct{})
			releaseMigration := sync.OnceFunc(func() { close(allowMigration) })
			afterImport := make(chan importObservation248, 1)
			allowHandler := make(chan struct{})
			releaseHandler := sync.OnceFunc(func() { close(allowHandler) })
			result := make(chan fenceResult, 1)
			requestDone := make(chan struct{})
			previousImport, previousMigration := importDatabaseFile, migration.DataMigrationHook
			if represented {
				payload = good
				migration.DataMigrationHook = func(tx *gorm.DB) error {
					if same, err := os.Stat(config.GetDBPath()); err != nil || os.SameFile(oldFile, same) {
						return errors.New("248 fixture expected replacement inode")
					}
					var row model.Client
					if err := tx.First(&row, id).Error; err != nil || row.Remark != "target-keep" {
						return errors.New("248 fixture expected imported marker during migration")
					}
					atMigration <- observeSwitch248(generation)
					<-allowMigration
					return errRollback248
				}
			}
			importDatabaseFile = func(file multipart.File) error {
				before := observeSwitch248(generation)
				err := previousImport(file)
				stage, typed := database.ImportDBErrorStage(err)
				afterImport <- importObservation248{before, observeSwitch248(generation), stage, typed, err}
				<-allowHandler
				return err
			}
			defer func() {
				releaseMigration()
				releaseHandler()
				<-requestDone
				importDatabaseFile = previousImport
				migration.DataMigrationHook = previousMigration
			}()
			go func() {
				defer close(requestDone)
				result <- fenceSubMultipartDo(srv, tokenAuth, "/importdb", "db", "248-fixture.db", payload)
			}()
			if represented {
				checkSwitch248(t, "import_after_replace_inside_migration", awaitSwitch248(t, atMigration, "replacement migration hook"), db, generation, true)
				if err := oldPool.Ping(); err == nil {
					t.Fatal("old pool was still open after replacement")
				}
				t.Log("248 during replacement imported marker=target-keep; old pool closed")
				if retiring {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					err := cron.StopAndWait(ctx)
					cancel()
					if err != nil || cron.DefaultTrafficStop() == nil {
						t.Fatalf("retiring cron did not retain its stop owner: %v", err)
					}
					t.Log("250 reset binding retired concurrently with import; final stop owner retained")
				}
				releaseMigration()
			}
			observed := awaitSwitch248(t, afterImport, "import function return")
			checkSwitch248(t, "import_before_function", observed.before, db, generation, true)
			current := database.GetDB()
			wantStage := database.ImportDBStageBeforeWrite
			if represented {
				wantStage = database.ImportDBStageRolledBack
			}
			if (current != db) != represented || !observed.typed || observed.stage != wantStage || observed.err == nil || (oldPool.Ping() != nil) != represented {
				t.Fatalf("unexpected import outcome: stage=%v typed=%t handle_changed=%t err=%v", observed.stage, observed.typed, current != db, observed.err)
			}
			if represented && !errors.Is(observed.err, errRollback248) && !strings.Contains(observed.err.Error(), errRollback248.Error()) {
				t.Fatalf("expected injected migration failure, got %v", observed.err)
			}
			checkSwitch248(t, "import_after_function_before_handler_release", observed.after, current, generation, true)
			if now, err := os.Stat(config.GetDBPath()); err != nil || !os.SameFile(oldFile, now) {
				t.Fatal("original inode was not retained or restored")
			}
			if marker248(t, current, id) != "248-import-live" {
				t.Fatal("original marker was not retained or restored")
			}
			t.Logf("248 import callback stage=%v source_inode_restored=true current_remark=248-import-live old_pool_open=%t", observed.stage, !represented)
			denied := fenceDoAuth(cookie, srv, http.MethodGet, "/databaseAdmin", "", "")
			fenceAssertBusy(t, denied.status, denied.msg, denied.raw)
			releaseHandler()
			response := awaitSwitch248(t, result, "import response")
			if response.err != nil || response.status != http.StatusOK || response.msg.Success || restartCalls.Load() != 0 {
				t.Fatalf("unexpected failed import response: %d %s %v restarts=%d", response.status, response.raw, response.err, restartCalls.Load())
			}
			checkSwitch248(t, "import_after_handler_release", observeSwitch248(generation), current, generation, false)
			if marker248(t, current, id) != "248-import-live" || fencePendingCount() != 1 {
				t.Fatal("import failure changed old data or preview")
			}
			if _, err := os.Stat(preview.path); err != nil {
				t.Fatal(err)
			}
			allowed := fenceDoAuth(cookie, srv, http.MethodGet, "/databaseAdmin", "", "")
			if allowed.err != nil || !allowed.msg.Success {
				t.Fatalf("original cookie was rejected: %d %s", allowed.status, allowed.raw)
			}
			var unconfirmed *unconfirmed248State
			if represented && !retiring {
				if confirmed {
					proveReboundScheduler250(t, current, c, id, traffic)
				} else {
					unconfirmed = proveUnconfirmedCron248(t, current, c, id, traffic)
				}
			}
			checkOldScheduler248(t, cron, c, represented)
			if represented && !retiring {
				if confirmed {
					var usage model.ClientUsage
					if err := current.Where("client_id = ?", id).First(&usage).Error; err != nil || usage.TotalUp != 21 || usage.TotalDown != 27 {
						t.Fatalf("final tail did not reach the restored database: %d/%d %v", usage.TotalUp, usage.TotalDown, err)
					}
					t.Log("250 actual default cron committed 3/4 and retained stop owner committed another 5/6 on the reopened original pool")
				} else {
					verifyUnconfirmedStop248(t, unconfirmed)
				}
			}
		})
	}
}

func proveReboundScheduler250(t *testing.T, db *gorm.DB, c *core.Core, id uint, traffic func(*testing.T, *core.Core, identity.Principal, string, string)) {
	t.Helper()
	var owner model.Client
	if err := db.First(&owner, id).Error; err != nil {
		t.Fatal(err)
	}
	if err := c.Start([]byte(`{"log":{"level":"error"},"inbounds":[],"outbounds":[]}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if c.IsRunning() {
			_ = c.Stop()
		}
	})
	c.SetClientIdentities(map[string]uint64{owner.Name: uint64(id)})
	// Maintenance uses the reset binding (not just database.GetDB) to
	// authorize the running tracker's orderly stop.
	restart, err := (&service.ConfigService{}).PrepareLegacyMaintenance()
	if err != nil || !restart {
		t.Fatalf("the live scheduler is still bound to the closed pool: %t %v", restart, err)
	}
	principal := identity.Principal{ClientID: uint64(id), Name: owner.Name}
	traffic(t, c, principal, "abc", "defg")
	deadline := time.Now().Add(13 * time.Second)
	for {
		var usage model.ClientUsage
		if err := db.Where("client_id = ?", id).First(&usage).Error; err != nil {
			t.Fatal(err)
		}
		if usage.TotalUp == 16 && usage.TotalDown == 21 {
			break
		}
		if time.Now().After(deadline) || usage.TotalUp != 13 || usage.TotalDown != 17 {
			t.Fatalf("default cron did not credit exactly 3/4 on the restored database: %d/%d", usage.TotalUp, usage.TotalDown)
		}
		time.Sleep(50 * time.Millisecond)
	}
	traffic(t, c, principal, "abcde", "fghijk")
}

type rejected248File struct {
	Record   json.RawMessage `json:"record"`
	Checksum string          `json:"checksum"`
}

type rejected248Record struct {
	Version       int                    `json:"version"`
	ID            string                 `json:"id"`
	Target        string                 `json:"target"`
	Generation    uint64                 `json:"generation"`
	CapturedAt    time.Time              `json:"capturedAt"`
	Reason        string                 `json:"reason"`
	EnableTraffic bool                   `json:"enableTraffic"`
	BucketSeconds int64                  `json:"bucketSeconds"`
	Sample        core.LegacyStatsSample `json:"sample"`
}

type unconfirmed248State struct {
	id                uint
	owner             string
	beforeUsage       model.ClientUsage
	beforeClient      model.Client
	beforeBalance     int64
	beforeHistoryUp   int64
	beforeHistoryDown int64
	firstPath         string
	firstBytes        []byte
	firstID           string
	target            string
	generation        uint64
}

func rejected248Paths(t *testing.T) []string {
	t.Helper()
	dir := filepath.Join(config.GetDBFolderPath(), ".legacy-stats-rejected")
	paths, err := filepath.Glob(filepath.Join(dir, "*.entry.json"))
	if err != nil {
		t.Fatal(err)
	}
	final := paths[:0]
	for _, path := range paths {
		if !strings.HasPrefix(filepath.Base(path), ".traffic-tmp-") {
			final = append(final, path)
		}
	}
	return final
}

func readRejected248(t *testing.T, path string) (rejected248Record, []byte) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file rejected248File
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(file.Record)
	if file.Checksum != hex.EncodeToString(sum[:]) {
		t.Fatalf("checksum mismatch for %s", path)
	}
	var record rejected248Record
	if err := json.Unmarshal(file.Record, &record); err != nil {
		t.Fatal(err)
	}
	return record, data
}

func history248(t *testing.T, db *gorm.DB, name string) (int64, int64) {
	t.Helper()
	var rows []model.Stats
	if err := db.Where("resource = ? AND tag = ?", "user", name).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var up, down int64
	for _, row := range rows {
		if row.Direction {
			up += row.Traffic
		} else {
			down += row.Traffic
		}
	}
	return up, down
}

func ledger248(t *testing.T, db *gorm.DB, id uint) (model.Client, model.ClientUsage, int64) {
	t.Helper()
	var client model.Client
	if err := db.First(&client, id).Error; err != nil {
		t.Fatal(err)
	}
	var usage model.ClientUsage
	if err := db.Where("client_id = ?", id).First(&usage).Error; err != nil {
		t.Fatal(err)
	}
	balance := client.Volume - (usage.TotalUp - usage.BaseUp) - (usage.TotalDown - usage.BaseDown)
	return client, usage, balance
}

func proveUnconfirmedCron248(t *testing.T, db *gorm.DB, c *core.Core, id uint, traffic func(*testing.T, *core.Core, identity.Principal, string, string)) *unconfirmed248State {
	t.Helper()
	owner := model.Client{}
	if err := db.First(&owner, id).Error; err != nil {
		t.Fatal(err)
	}
	beforeClient, beforeUsage, beforeBalance := ledger248(t, db, id)
	beforeUp, beforeDown := history248(t, db, owner.Name)
	target, err := database.UsageBatchTargetIdentity(db)
	if err != nil {
		t.Fatal(err)
	}
	generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
	if !ok {
		t.Fatalf("generation unavailable: %s", reason)
	}
	if err := c.Start([]byte(`{"log":{"level":"error"},"inbounds":[],"outbounds":[]}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if c.IsRunning() {
			_ = c.Stop()
		}
	})
	c.SetClientIdentities(map[string]uint64{owner.Name: uint64(id)})
	restart, err := (&service.ConfigService{}).PrepareLegacyMaintenance()
	if err != nil || !restart {
		t.Fatalf("the live scheduler is still bound to the closed pool: %t %v", restart, err)
	}
	principal := identity.Principal{ClientID: uint64(id), Name: owner.Name}
	traffic(t, c, principal, "abc", "defg")
	deadline := time.Now().Add(13 * time.Second)
	var paths []string
	for {
		paths = rejected248Paths(t)
		client, usage, balance := ledger248(t, db, id)
		if usage.TotalUp != beforeUsage.TotalUp || usage.TotalDown != beforeUsage.TotalDown ||
			usage.BaseUp != beforeUsage.BaseUp || usage.BaseDown != beforeUsage.BaseDown ||
			client.Volume != beforeClient.Volume || client.TotalUp != beforeClient.TotalUp || client.TotalDown != beforeClient.TotalDown ||
			balance != beforeBalance {
			t.Fatalf("unconfirmed cron traffic changed ledger: usage=%+v client=%+v balance=%d want %d/%d balance=%d",
				usage, client, balance, beforeUsage.TotalUp, beforeUsage.TotalDown, beforeBalance)
		}
		if len(paths) == 1 {
			break
		}
		if len(paths) > 1 {
			t.Fatalf("cron left unexpected records: %v", paths)
		}
		if time.Now().After(deadline) {
			t.Fatal("default cron did not retain the unconfirmed principal-only cut")
		}
		time.Sleep(50 * time.Millisecond)
	}
	record, bytes := readRejected248(t, paths[0])
	wantDelta := core.UserTrafficDelta{ClientID: uint64(id), Name: owner.Name, Up: 3, Down: 4}
	if record.ID == "" || filepath.Base(paths[0]) != record.ID+".entry.json" || record.Target != target ||
		record.Generation != generation || record.Reason != "unconfirmed legacy traffic requires reconciliation" ||
		record.EnableTraffic || record.BucketSeconds != 60 ||
		!reflect.DeepEqual(record.Sample.Users, []core.UserTrafficDelta{wantDelta}) ||
		!reflect.DeepEqual(record.Sample.UnverifiedUsers, []core.UserTrafficDelta{wantDelta}) ||
		len(record.Sample.ConfirmedUsers) != 0 || len(record.Sample.Stats) != 0 {
		t.Fatalf("cron record lost original source/reason/id/sample: record=%+v want_target=%q got_target=%q want_gen=%d got_gen=%d want_delta=%+v", record, target, record.Target, generation, record.Generation, wantDelta)
	}
	if up, down := history248(t, db, owner.Name); up != beforeUp || down != beforeDown {
		t.Fatalf("history changed while disabled: %d/%d want %d/%d", up, down, beforeUp, beforeDown)
	}
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
		t.Fatalf("switch fence unavailable: %s", reason)
	}
	release, blockErr := service.BeginLegacyStatsDatabaseSwitch()
	if release != nil {
		release()
	}
	service.DatabaseSwitchFence.EndSwitch()
	if blockErr == nil || !strings.Contains(blockErr.Error(), "requires reconciliation") {
		t.Fatalf("database switch admitted unconfirmed cut: %v", blockErr)
	}
	traffic(t, c, principal, "abcde", "fghijk")
	return &unconfirmed248State{
		id: id, owner: owner.Name, beforeUsage: beforeUsage, beforeClient: beforeClient, beforeBalance: beforeBalance,
		beforeHistoryUp: beforeUp, beforeHistoryDown: beforeDown, firstPath: paths[0], firstBytes: bytes,
		firstID: record.ID, target: target, generation: generation,
	}
}

func verifyUnconfirmedStop248(t *testing.T, state *unconfirmed248State) {
	t.Helper()
	if state == nil {
		t.Fatal("missing unconfirmed state")
	}
	db := database.GetDB()
	client, usage, balance := ledger248(t, db, state.id)
	if usage.TotalUp != state.beforeUsage.TotalUp || usage.TotalDown != state.beforeUsage.TotalDown ||
		usage.BaseUp != state.beforeUsage.BaseUp || usage.BaseDown != state.beforeUsage.BaseDown ||
		client.Volume != state.beforeClient.Volume || client.TotalUp != state.beforeClient.TotalUp || client.TotalDown != state.beforeClient.TotalDown ||
		balance != state.beforeBalance {
		t.Fatalf("stop changed unconfirmed ledger: usage=%+v client=%+v balance=%d want %d/%d balance=%d",
			usage, client, balance, state.beforeUsage.TotalUp, state.beforeUsage.TotalDown, state.beforeBalance)
	}
	if up, down := history248(t, db, state.owner); up != state.beforeHistoryUp || down != state.beforeHistoryDown {
		t.Fatalf("stop changed history while disabled: %d/%d want %d/%d", up, down, state.beforeHistoryUp, state.beforeHistoryDown)
	}
	paths := rejected248Paths(t)
	if len(paths) != 2 {
		t.Fatalf("cron and stop cuts must persist separately: %v", paths)
	}
	if _, err := os.Stat(state.firstPath); err != nil {
		t.Fatal(err)
	}
	firstBytes, err := os.ReadFile(state.firstPath)
	if err != nil || string(firstBytes) != string(state.firstBytes) {
		t.Fatalf("later stop changed first record bytes: %v", err)
	}
	first, _ := readRejected248(t, state.firstPath)
	if first.ID != state.firstID {
		t.Fatalf("first record id changed: %s -> %s", state.firstID, first.ID)
	}
	var secondPath string
	for _, path := range paths {
		if path != state.firstPath {
			secondPath = path
		}
	}
	second, _ := readRejected248(t, secondPath)
	wantFirst := core.UserTrafficDelta{ClientID: uint64(state.id), Name: state.owner, Up: 3, Down: 4}
	wantSecond := core.UserTrafficDelta{ClientID: uint64(state.id), Name: state.owner, Up: 5, Down: 6}
	for _, item := range []struct {
		path   string
		record rejected248Record
		want   core.UserTrafficDelta
	}{{state.firstPath, first, wantFirst}, {secondPath, second, wantSecond}} {
		if item.record.ID == "" || filepath.Base(item.path) != item.record.ID+".entry.json" ||
			item.record.Target != state.target || item.record.Generation != state.generation ||
			item.record.Reason != "unconfirmed legacy traffic requires reconciliation" ||
			item.record.EnableTraffic || item.record.BucketSeconds != 60 ||
			!reflect.DeepEqual(item.record.Sample.Users, []core.UserTrafficDelta{item.want}) ||
			!reflect.DeepEqual(item.record.Sample.UnverifiedUsers, []core.UserTrafficDelta{item.want}) ||
			len(item.record.Sample.ConfirmedUsers) != 0 {
			t.Fatalf("record lost original source/reason/id/sample: %+v", item.record)
		}
	}
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
		t.Fatalf("switch fence unavailable: %s", reason)
	}
	release, blockErr := service.BeginLegacyStatsDatabaseSwitch()
	if release != nil {
		release()
	}
	service.DatabaseSwitchFence.EndSwitch()
	if blockErr == nil || !strings.Contains(blockErr.Error(), "requires reconciliation") {
		t.Fatalf("database switch admitted retained cuts: %v", blockErr)
	}
	t.Logf("248 principal-only cron 3/4 and stop 5/6 left usage=%d/%d balance=%d history_unchanged=%d/%d target=%s records=2 ids=%s,%s switch_blocked=true",
		usage.TotalUp, usage.TotalDown, balance, state.beforeHistoryUp, state.beforeHistoryDown, state.target, first.ID, second.ID)
}

func TestSQLiteImportRejectsUnprovedPoolSwap250(t *testing.T) {
	fenceReset(t)
	var restartCalls atomic.Int32
	fenceSwapRestart(t, func() error { restartCalls.Add(1); return nil })
	srv, token, _, panel := fenceStartSQLiteServer(t)
	_, tokenAuth := fenceAuthPair(srv, panel, token)
	cron, c, _ := rollbackScheduler248(t)
	old := database.GetDB()
	oldPool, err := old.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = oldPool.Close() })
	original, err := os.Stat(config.GetDBPath())
	if err != nil {
		t.Fatal(err)
	}
	priorImport := importDatabaseFile
	t.Cleanup(func() { importDatabaseFile = priorImport })
	importDatabaseFile = func(multipart.File) error {
		if err := database.OpenDB(config.GetDBPath()); err != nil {
			return err
		}
		return &database.ImportDBError{Stage: database.ImportDBStageRolledBack, Err: errors.New("250 stage without a real rollback receipt")}
	}
	response := fenceSubMultipartDo(srv, tokenAuth, "/importdb", "db", "forged-stage.db", []byte("synthetic"))
	if response.err != nil || response.status != http.StatusOK || response.msg.Success || !strings.Contains(response.msg.Msg, "outcome is uncertain") || restartCalls.Load() != 0 {
		t.Fatalf("unproved rollback was not quarantined: %d %s %v", response.status, response.raw, response.err)
	}
	if now, err := os.Stat(config.GetDBPath()); err != nil || !os.SameFile(now, original) || database.GetDB() == old {
		t.Fatal("fixture did not reopen the same file without a receipt")
	}
	if _, ok, reason := service.DatabaseSwitchFence.CaptureGeneration(); ok || !strings.Contains(reason, "outcome is uncertain") {
		t.Fatalf("unproved handle swap is admitted: %t %q", ok, reason)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := cron.StopAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	stop := cron.DefaultTrafficStop()
	if stop == nil {
		t.Fatal("missing original scheduler owner")
	}
	if retry, err := stop.StopCore(ctx, &service.ConfigService{}, c); retry || err == nil {
		t.Fatalf("unproved swap authorized stop: retry=%t err=%v", retry, err)
	}
}
