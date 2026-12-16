package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func coordClearHooks() {
	clientLegacySaveBeforeNameLockHook = nil
	clientLegacySaveAfterNameCheckHook = nil
	clientSingleAfterNameCheckHook = nil
	clientSingleBeforeNameLockHook = nil
	clientSingleBeforeRowLockHook = nil
	clientBatchBeforeNameLockHook = nil
	clientBatchCreateAfterNameCheckHook = nil
	importBeforeNameLockHook = nil
	importAfterNameCheckHook = nil
	coreApplyCommitHook = nil
}

func coordWaitSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func coordWaitResult[T any](t *testing.T, ch <-chan T, label string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		var zero T
		return zero
	}
}

func coordAssertBlocked[T any](t *testing.T, ch <-chan T, label string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("%s completed before barrier release: %+v", label, v)
	case <-time.After(250 * time.Millisecond):
	}
}

func coordNameLockFree(t *testing.T, db *gorm.DB) bool {
	t.Helper()
	var free bool
	if err := db.Raw("SELECT pg_try_advisory_xact_lock(?)", clientNameWriteLockKey).Scan(&free).Error; err != nil {
		t.Fatalf("observe advisory name lock: %v", err)
	}
	return free
}

func coordRowLocked(t *testing.T, db *gorm.DB, id uint) bool {
	t.Helper()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	var got uint
	err := tx.Raw("SELECT id FROM clients WHERE id = ? FOR UPDATE NOWAIT", id).Scan(&got).Error
	return err != nil
}

func coordNameLockSQL() string {
	return fmt.Sprintf("pg_advisory_xact_lock(%d)", clientNameWriteLockKey)
}

func coordWaitPGBlockedRowLock(t *testing.T, db *gorm.DB) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var n int64
		err := db.Raw(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND state = 'active' AND wait_event_type = 'Lock' AND query ILIKE '%FROM \"clients\"%FOR UPDATE%'`).Scan(&n).Error
		if err == nil && n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for legacy edit to block on the client row lock (err=%v last=%d)", err, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func coordClientPayload(t *testing.T, id uint, name string) json.RawMessage {
	t.Helper()
	m := map[string]any{
		"name": name, "enable": true, "remark": "coord",
		"config":   map[string]any{"mixed": map[string]any{"username": name, "password": "pw"}},
		"inbounds": []uint{}, "links": []map[string]string{},
	}
	if id != 0 {
		m["id"] = id
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func coordNewAPICreate(svc *ClientResourceService, name string) (*ClientWriteResult, *ClientResourceError) {
	raw, _ := json.Marshal(map[string]any{
		"name": name, "enable": true, "remark": "new-api",
		"config": map[string]any{"mixed": map[string]any{"username": name, "password": "pw"}},
	})
	return svc.CreateClient(raw, "admin")
}

func coordImportRequest(inboundID uint, prefix string) *ImportRequest {
	start, width := 1, 3
	enable := true
	volumeGiB := 1.0
	line := "192.0.2.10:1080:coord-user:coord-pass"
	return &ImportRequest{
		Prefix: prefix, StartID: &start, IDWidth: &width,
		InboundIDs: []uint{inboundID}, DefaultProtocol: "socks5",
		ClientDefaults: &ImportClientDefault{Enable: &enable, VolumeGiB: &volumeGiB},
		Nodes:          []ImportNodeInput{{Raw: &line, Line: intPtr(1)}},
	}
}

func coordCount(t *testing.T, db *gorm.DB, table string, where string, args ...any) int64 {
	t.Helper()
	var n int64
	q := db.Table(table)
	if where != "" {
		q = q.Where(where, args...)
	}
	if err := q.Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLegacySaveNewAndNewAPICreateNameCoordination(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		isPG := db.Dialector.Name() == "postgres"
		t.Cleanup(coordClearHooks)

		// Direction 1: new API holds the name lock (paused after validation);
		// legacy ConfigService.Save("clients","new") must wait, then reject.
		coordClearHooks()
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var singleOnce sync.Once
		clientSingleAfterNameCheckHook = func() {
			singleOnce.Do(func() {
				close(entered)
				<-release
			})
		}
		newDone := make(chan *ClientResourceError, 1)
		go func() {
			_, ce := coordNewAPICreate(svc, "coord-old-new-1")
			newDone <- ce
		}()
		coordWaitSignal(t, entered, "new API create after name check")
		if isPG && coordNameLockFree(t, db) {
			t.Fatal("new API create should hold the shared advisory name lock")
		}
		oldBefore := make(chan struct{})
		var oldOnce sync.Once
		if isPG {
			clientLegacySaveBeforeNameLockHook = func(act string) {
				if act == "new" {
					oldOnce.Do(func() { close(oldBefore) })
				}
			}
		}
		oldStarted := make(chan struct{})
		oldDone := make(chan error, 1)
		go func() {
			close(oldStarted)
			_, err := (&ConfigService{}).Save("clients", "new", coordClientPayload(t, 0, "coord-old-new-1"), "", "admin", "panel.example")
			oldDone <- err
		}()
		if isPG {
			coordWaitSignal(t, oldBefore, "legacy new before name lock")
		} else {
			coordWaitSignal(t, oldStarted, "legacy new transaction start")
		}
		coordAssertBlocked(t, oldDone, "legacy new")
		unblock()
		if ce := coordWaitResult(t, newDone, "new API create result"); ce != nil {
			t.Fatalf("new API create: %+v", ce)
		}
		if err := coordWaitResult(t, oldDone, "legacy new result"); err == nil || !strings.Contains(err.Error(), "already in use") {
			t.Fatalf("legacy new against existing new-API name = %v", err)
		}
		if n := coordCount(t, db, "clients", "name = ?", "coord-old-new-1"); n != 1 {
			t.Fatalf("clients named coord-old-new-1 = %d, want 1", n)
		}

		// Direction 2: legacy Save holds the lock (paused after validation);
		// new API create must wait, then get NAME_CONFLICT.
		coordClearHooks()
		entered = make(chan struct{})
		release = make(chan struct{})
		releaseOnce = sync.Once{}
		unblock = func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var legacyOnce sync.Once
		clientLegacySaveAfterNameCheckHook = func(act string) {
			if act == "new" {
				legacyOnce.Do(func() {
					close(entered)
					<-release
				})
			}
		}
		oldDone2 := make(chan error, 1)
		go func() {
			_, err := (&ConfigService{}).Save("clients", "new", coordClientPayload(t, 0, "coord-new-old-2"), "", "admin", "panel.example")
			oldDone2 <- err
		}()
		coordWaitSignal(t, entered, "legacy new after name check")
		newWaiting := make(chan struct{})
		var newWaitOnce sync.Once
		if isPG {
			clientSingleBeforeNameLockHook = func() { newWaitOnce.Do(func() { close(newWaiting) }) }
		}
		newStarted := make(chan struct{})
		newDone2 := make(chan *ClientResourceError, 1)
		go func() {
			close(newStarted)
			_, ce := coordNewAPICreate(svc, "coord-new-old-2")
			newDone2 <- ce
		}()
		if isPG {
			coordWaitSignal(t, newWaiting, "new API before name lock")
			if coordNameLockFree(t, db) {
				t.Fatal("legacy Save should hold the shared advisory name lock")
			}
		} else {
			coordWaitSignal(t, newStarted, "new API transaction start")
		}
		coordAssertBlocked(t, newDone2, "new API create")
		unblock()
		if err := coordWaitResult(t, oldDone2, "legacy new result"); err != nil {
			t.Fatalf("legacy new: %v", err)
		}
		if ce := coordWaitResult(t, newDone2, "new API create result"); ce == nil || ce.Code != "NAME_CONFLICT" {
			t.Fatalf("new API against legacy name = %+v", ce)
		}
		if n := coordCount(t, db, "clients", "name = ?", "coord-new-old-2"); n != 1 {
			t.Fatalf("clients named coord-new-old-2 = %d, want 1", n)
		}
	})
}

func TestLegacySaveRenameDeleteAndRollbackCoordination(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		isPG := db.Dialector.Name() == "postgres"
		t.Cleanup(coordClearHooks)

		// Legacy edit rename paused after validation; new API create target name
		// must wait and conflict.
		coordClearHooks()
		a := seedBatchClient(t, db, "coord-rename-old-a", "rcx", 0, 0, nil)
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var legacyOnce sync.Once
		clientLegacySaveAfterNameCheckHook = func(act string) {
			if act == "edit" {
				legacyOnce.Do(func() {
					close(entered)
					<-release
				})
			}
		}
		editDone := make(chan error, 1)
		go func() {
			_, err := (&ConfigService{}).Save("clients", "edit", coordClientPayload(t, a.Id, "coord-rename-target-a"), "", "admin", "panel.example")
			editDone <- err
		}()
		select {
		case <-entered:
		case err := <-editDone:
			t.Fatalf("legacy edit exited before hook: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for legacy edit after name check")
		}
		if isPG {
			if coordRowLocked(t, db, a.Id) != true {
				t.Fatal("legacy edit should hold the target client row lock")
			}
			if coordNameLockFree(t, db) {
				t.Fatal("legacy edit should hold the advisory name lock")
			}
		}
		newWaiting := make(chan struct{})
		var newOnce sync.Once
		if isPG {
			clientSingleBeforeNameLockHook = func() { newOnce.Do(func() { close(newWaiting) }) }
		}
		newStarted := make(chan struct{})
		newDone := make(chan *ClientResourceError, 1)
		go func() {
			close(newStarted)
			_, ce := coordNewAPICreate(svc, "coord-rename-target-a")
			newDone <- ce
		}()
		if isPG {
			coordWaitSignal(t, newWaiting, "new API create before name lock")
		} else {
			coordWaitSignal(t, newStarted, "new API create goroutine start")
		}
		coordAssertBlocked(t, newDone, "new API create against legacy rename")
		unblock()
		if err := coordWaitResult(t, editDone, "legacy rename"); err != nil {
			t.Fatalf("legacy rename: %v", err)
		}
		if ce := coordWaitResult(t, newDone, "new API create result"); ce == nil || ce.Code != "NAME_CONFLICT" {
			t.Fatalf("new API create against renamed target = %+v", ce)
		}
		if n := coordCount(t, db, "clients", "name = ?", "coord-rename-target-a"); n != 1 {
			t.Fatalf("clients named coord-rename-target-a = %d", n)
		}

		// New API create holds name lock; legacy edit rename must wait then fail
		// and leave the source row intact.
		coordClearHooks()
		b := seedBatchClient(t, db, "coord-rename-old-b", "rcx", 0, 0, nil)
		entered = make(chan struct{})
		release = make(chan struct{})
		releaseOnce = sync.Once{}
		unblock = func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var newOnce2 sync.Once
		clientSingleAfterNameCheckHook = func() {
			newOnce2.Do(func() {
				close(entered)
				<-release
			})
		}
		newDone2 := make(chan *ClientResourceError, 1)
		go func() {
			_, ce := coordNewAPICreate(svc, "coord-rename-target-b")
			newDone2 <- ce
		}()
		coordWaitSignal(t, entered, "new API create after name check")
		oldBefore := make(chan struct{})
		var oldOnce sync.Once
		if isPG {
			clientLegacySaveBeforeNameLockHook = func(act string) {
				if act == "edit" {
					oldOnce.Do(func() { close(oldBefore) })
				}
			}
		}
		oldStarted := make(chan struct{})
		editDone2 := make(chan error, 1)
		go func() {
			close(oldStarted)
			_, err := (&ConfigService{}).Save("clients", "edit", coordClientPayload(t, b.Id, "coord-rename-target-b"), "", "admin", "panel.example")
			editDone2 <- err
		}()
		if isPG {
			coordWaitSignal(t, oldBefore, "legacy edit before name lock")
		} else {
			coordWaitSignal(t, oldStarted, "legacy edit goroutine start")
		}
		coordAssertBlocked(t, editDone2, "legacy edit rename")
		unblock()
		if ce := coordWaitResult(t, newDone2, "new API create result"); ce != nil {
			t.Fatalf("new API create: %+v", ce)
		}
		if err := coordWaitResult(t, editDone2, "legacy edit rename result"); err == nil || !strings.Contains(err.Error(), "already in use") {
			t.Fatalf("legacy rename conflict error = %v", err)
		}
		var bAfter model.Client
		if err := db.First(&bAfter, b.Id).Error; err != nil || bAfter.Name != "coord-rename-old-b" {
			t.Fatalf("legacy rename rollback left b=%+v err=%v", bAfter, err)
		}
		if n := coordCount(t, db, "clients", "name = ?", "coord-rename-target-b"); n != 1 {
			t.Fatalf("clients named coord-rename-target-b = %d", n)
		}

		// Legacy edit missing/concurrently deleted row must not resurrect even
		// when payload carries nonzero traffic counters (old GORM Save path).
		coordClearHooks()
		c := seedBatchClient(t, db, "coord-deleted", "rcx", 0, 0, nil)
		delTx := db.Begin()
		if delTx.Error != nil {
			t.Fatal(delTx.Error)
		}
		if err := delTx.Where("id = ?", c.Id).Delete(&model.Client{}).Error; err != nil {
			delTx.Rollback()
			t.Fatal(err)
		}
		t.Cleanup(func() { delTx.Rollback() })
		resurrectDone := make(chan error, 1)
		resurrectStarted := make(chan struct{})
		go func() {
			close(resurrectStarted)
			_, err := (&ConfigService{}).Save("clients", "edit", json.RawMessage(fmt.Sprintf(`{"id":%d,"name":"coord-deleted","enable":true,"up":1,"down":2,"config":{"mixed":{"username":"coord-deleted","password":"pw"}},"inbounds":[],"links":[]}`, c.Id)), "", "admin", "panel.example")
			resurrectDone <- err
		}()
		if isPG {
			coordWaitPGBlockedRowLock(t, db)
		} else {
			coordWaitSignal(t, resurrectStarted, "legacy edit goroutine start")
		}
		if err := delTx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if err := coordWaitResult(t, resurrectDone, "legacy edit after delete"); err == nil {
			t.Fatal("legacy edit on concurrently deleted client succeeded")
		}
		if n := coordCount(t, db, "clients", "id = ?", c.Id); n != 0 {
			t.Fatalf("legacy edit resurrected deleted client rows=%d", n)
		}
		if n := coordCount(t, db, "changes", "key = ? AND action = ? AND obj LIKE ?", "clients", "edit", fmt.Sprintf("%%coord-deleted%%")); n != 0 {
			t.Fatalf("failed legacy edit wrote %d audit rows", n)
		}

		// Rolling back the lock holder releases the name lock for a waiting
		// writer; neither old row nor audit changes leak.
		coordClearHooks()
		e := seedBatchClient(t, db, "coord-rollback-source", "rcx", 0, 0, nil)
		entered = make(chan struct{})
		release = make(chan struct{})
		releaseOnce = sync.Once{}
		unblock = func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var rbOnce sync.Once
		clientLegacySaveAfterNameCheckHook = func(act string) {
			if act == "edit" {
				rbOnce.Do(func() {
					close(entered)
					<-release
				})
			}
		}
		rbDone := make(chan error, 1)
		go func() {
			_, err := (&ConfigService{}).Save("clients", "edit", coordClientPayload(t, e.Id, "coord-rollback-target"), "", "admin", "panel.example")
			rbDone <- err
		}()
		coordWaitSignal(t, entered, "legacy rollback edit after name check")
		newWaiting2 := make(chan struct{})
		var newWaitOnce2 sync.Once
		if isPG {
			clientSingleBeforeNameLockHook = func() { newWaitOnce2.Do(func() { close(newWaiting2) }) }
		}
		newStarted2 := make(chan struct{})
		newDone3 := make(chan *ClientResourceError, 1)
		go func() {
			close(newStarted2)
			_, ce := coordNewAPICreate(svc, "coord-rollback-target")
			newDone3 <- ce
		}()
		if isPG {
			coordWaitSignal(t, newWaiting2, "new API create before name lock")
		} else {
			coordWaitSignal(t, newStarted2, "new API create goroutine start")
		}
		coordAssertBlocked(t, newDone3, "new API create against rollback holder")
		coreApplyCommitHook = func(tx *gorm.DB) error { return fmt.Errorf("injected legacy coordination commit failure") }
		unblock()
		if err := coordWaitResult(t, rbDone, "legacy rollback edit result"); err == nil || !strings.Contains(err.Error(), "injected legacy coordination commit failure") {
			t.Fatalf("legacy rollback edit error = %v", err)
		}
		if ce := coordWaitResult(t, newDone3, "new API create result"); ce != nil {
			t.Fatalf("new API create after lock holder rollback = %+v", ce)
		}
		coreApplyCommitHook = nil
		var eAfter model.Client
		if err := db.First(&eAfter, e.Id).Error; err != nil || eAfter.Name != "coord-rollback-source" {
			t.Fatalf("rolled-back rename changed source: %+v err=%v", eAfter, err)
		}
		if n := coordCount(t, db, "clients", "name = ?", "coord-rollback-target"); n != 1 {
			t.Fatalf("clients named coord-rollback-target = %d", n)
		}

		// Legacy edit rename vs new API delete: row lock serializes; final
		// state is deleted, never resurrected after GORM Save.
		coordClearHooks()
		f := seedBatchClient(t, db, "coord-rename-delete", "rcx", 0, 0, nil)
		entered = make(chan struct{})
		release = make(chan struct{})
		releaseOnce = sync.Once{}
		unblock = func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var rdOnce sync.Once
		clientLegacySaveAfterNameCheckHook = func(act string) {
			if act == "edit" {
				rdOnce.Do(func() {
					close(entered)
					<-release
				})
			}
		}
		editRenameDone := make(chan error, 1)
		go func() {
			_, err := (&ConfigService{}).Save("clients", "edit", coordClientPayload(t, f.Id, "coord-rename-deleted"), "", "admin", "panel.example")
			editRenameDone <- err
		}()
		coordWaitSignal(t, entered, "legacy edit/delete pause")
		deleteWait := make(chan struct{})
		var deleteWaitOnce sync.Once
		if isPG {
			clientSingleBeforeRowLockHook = func() { deleteWaitOnce.Do(func() { close(deleteWait) }) }
		}
		deleteStarted := make(chan struct{})
		deleteDone := make(chan *ClientResourceError, 1)
		go func() {
			close(deleteStarted)
			_, ce := svc.DeleteClient(f.Id, "admin")
			deleteDone <- ce
		}()
		if isPG {
			coordWaitSignal(t, deleteWait, "delete before row lock")
		} else {
			coordWaitSignal(t, deleteStarted, "delete goroutine start")
		}
		coordAssertBlocked(t, deleteDone, "new API delete")
		unblock()
		if err := coordWaitResult(t, editRenameDone, "legacy edit rename before delete"); err != nil {
			t.Fatalf("legacy edit rename before delete: %v", err)
		}
		if ce := coordWaitResult(t, deleteDone, "delete after edit rename"); ce != nil {
			t.Fatalf("new API delete: %+v", ce)
		}
		if n := coordCount(t, db, "clients", "id = ? OR name = ?", f.Id, "coord-rename-deleted"); n != 0 {
			t.Fatalf("client resurrected after edit/delete interleaving: %d", n)
		}
	})
}

func TestLegacyBulkNameCoordinationAndLockOrder(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		inbound, _, _, _ := seedBatchFixtures(t, db)
		_ = inbound
		svc := &ClientResourceService{}
		isPG := db.Dialector.Name() == "postgres"
		t.Cleanup(coordClearHooks)

		// Legacy addbulk paused after validation holds the name lock; new API
		// create same name must wait and conflict.
		coordClearHooks()
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var bulkOnce sync.Once
		clientLegacySaveAfterNameCheckHook = func(act string) {
			if act == "addbulk" {
				bulkOnce.Do(func() {
					close(entered)
					<-release
				})
			}
		}
		batchPayload, _ := json.Marshal([]map[string]any{
			{"name": "coord-addbulk-name", "enable": true, "config": map[string]any{"mixed": map[string]any{"username": "coord-addbulk-name", "password": "pw"}}, "inbounds": []uint{}, "links": []map[string]string{}},
		})
		bulkDone := make(chan error, 1)
		go func() {
			_, err := (&ConfigService{}).Save("clients", "addbulk", batchPayload, "", "admin", "panel.example")
			bulkDone <- err
		}()
		coordWaitSignal(t, entered, "legacy addbulk after validation")
		newWaiting := make(chan struct{})
		var newOnce sync.Once
		if isPG {
			clientSingleBeforeNameLockHook = func() { newOnce.Do(func() { close(newWaiting) }) }
		}
		newStarted := make(chan struct{})
		newDone := make(chan *ClientResourceError, 1)
		go func() {
			close(newStarted)
			_, ce := coordNewAPICreate(svc, "coord-addbulk-name")
			newDone <- ce
		}()
		if isPG {
			coordWaitSignal(t, newWaiting, "new API before name lock")
		} else {
			coordWaitSignal(t, newStarted, "new API goroutine start")
		}
		coordAssertBlocked(t, newDone, "new API create against legacy addbulk")
		unblock()
		if err := coordWaitResult(t, bulkDone, "legacy addbulk"); err != nil {
			t.Fatalf("legacy addbulk: %v", err)
		}
		if ce := coordWaitResult(t, newDone, "new API create result"); ce == nil || ce.Code != "NAME_CONFLICT" {
			t.Fatalf("new API against addbulk = %+v", ce)
		}
		if n := coordCount(t, db, "clients", "name = ?", "coord-addbulk-name"); n != 1 {
			t.Fatalf("clients named coord-addbulk-name = %d", n)
		}

		// Legacy full-array editbulk rename paused after validation; new API
		// create target name must wait and conflict.
		coordClearHooks()
		row := seedBatchClient(t, db, "coord-bulk-old", "rcx", 0, 0, nil)
		entered = make(chan struct{})
		release = make(chan struct{})
		releaseOnce = sync.Once{}
		unblock = func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var editBulkOnce sync.Once
		clientLegacySaveAfterNameCheckHook = func(act string) {
			if act == "editbulk" {
				editBulkOnce.Do(func() {
					close(entered)
					<-release
				})
			}
		}
		editBulkPayload, _ := json.Marshal([]map[string]any{{
			"id": row.Id, "name": "coord-bulk-target", "enable": true,
			"config":   map[string]any{"mixed": map[string]any{"username": "coord-bulk-target", "password": "pw"}},
			"inbounds": []uint{}, "links": []map[string]string{},
		}})
		editBulkDone := make(chan error, 1)
		go func() {
			_, err := (&ConfigService{}).Save("clients", "editbulk", editBulkPayload, "", "admin", "panel.example")
			editBulkDone <- err
		}()
		coordWaitSignal(t, entered, "legacy editbulk after validation")
		newWaiting2 := make(chan struct{})
		var newOnce2 sync.Once
		if isPG {
			clientSingleBeforeNameLockHook = func() { newOnce2.Do(func() { close(newWaiting2) }) }
		}
		newStarted2 := make(chan struct{})
		newDone2 := make(chan *ClientResourceError, 1)
		go func() {
			close(newStarted2)
			_, ce := coordNewAPICreate(svc, "coord-bulk-target")
			newDone2 <- ce
		}()
		if isPG {
			coordWaitSignal(t, newWaiting2, "new API before name lock")
		} else {
			coordWaitSignal(t, newStarted2, "new API goroutine start")
		}
		coordAssertBlocked(t, newDone2, "new API create against legacy editbulk")
		unblock()
		if err := coordWaitResult(t, editBulkDone, "legacy editbulk"); err != nil {
			t.Fatalf("legacy editbulk: %v", err)
		}
		if ce := coordWaitResult(t, newDone2, "new API create result"); ce == nil || ce.Code != "NAME_CONFLICT" {
			t.Fatalf("new API against editbulk = %+v", ce)
		}
		if n := coordCount(t, db, "clients", "name = ?", "coord-bulk-target"); n != 1 {
			t.Fatalf("clients named coord-bulk-target = %d", n)
		}

		// Field-object editbulk (limits only) must not take the name lock.
		coordClearHooks()
		rec := &clientPageSQLLogger{}
		prevLogger := db.Logger
		db.Logger = rec
		partialPayload, _ := json.Marshal(map[string]any{"ids": []uint{row.Id}, "maxConns": 7})
		rec.reset()
		if _, err := (&ConfigService{}).Save("clients", "editbulk", partialPayload, "", "admin", "panel.example"); err != nil {
			db.Logger = prevLogger
			t.Fatalf("partial editbulk: %v", err)
		}
		db.Logger = prevLogger
		if strings.Contains(rec.all(), coordNameLockSQL()) {
			t.Fatalf("field-only editbulk took the name lock:\n%s", rec.all())
		}
		if got := reload(t, db, row.Id); got.MaxConns != 7 {
			t.Fatalf("partial editbulk maxConns = %d", got.MaxConns)
		}

		// Full editbulk/row edit: lock target rows in stable ID order before the
		// single name lock and name validation (PG SQL order/lock count).
		if isPG {
			x := seedBatchClient(t, db, "coord-lock-x", "rcx", 0, 0, nil)
			y := seedBatchClient(t, db, "coord-lock-y", "rcx", 0, 0, nil)
			fullPayload, _ := json.Marshal([]map[string]any{
				{"id": y.Id, "name": "coord-lock-y", "enable": true, "config": map[string]any{}, "inbounds": []uint{}, "links": []map[string]string{}},
				{"id": x.Id, "name": "coord-lock-x", "enable": false, "config": map[string]any{}, "inbounds": []uint{}, "links": []map[string]string{}},
			})
			rec := &clientPageSQLLogger{}
			prev := db.Logger
			db.Logger = rec
			_, err := (&ConfigService{}).Save("clients", "editbulk", fullPayload, "", "admin", "panel.example")
			db.Logger = prev
			if err != nil {
				t.Fatalf("lock order editbulk: %v", err)
			}
			all := rec.all()
			if n := strings.Count(all, coordNameLockSQL()); n != 1 {
				t.Fatalf("full editbulk advisory locks = %d, want 1:\n%s", n, all)
			}
			lockIdx := strings.Index(all, "FOR UPDATE")
			nameIdx := strings.Index(all, coordNameLockSQL())
			if lockIdx < 0 || nameIdx < 0 || lockIdx > nameIdx {
				t.Fatalf("row lock must precede name lock: lock=%d name=%d:\n%s", lockIdx, nameIdx, all)
			}
			firstLock := all[:lockIdx]
			lowID, highID := x.Id, y.Id
			if lowID > highID {
				lowID, highID = highID, lowID
			}
			if !strings.Contains(firstLock, fmt.Sprintf("IN (%d,%d)", lowID, highID)) && !strings.Contains(firstLock, fmt.Sprintf("IN (%d, %d)", lowID, highID)) {
				t.Fatalf("row lock did not use sorted stable IDs (%d,%d):\n%s", lowID, highID, all)
			}
			// Single legacy edit takes row lock before name lock too.
			rec.reset()
			db.Logger = rec
			_, err = (&ConfigService{}).Save("clients", "edit", coordClientPayload(t, y.Id, "coord-lock-y"), "", "admin", "panel.example")
			db.Logger = prev
			if err != nil {
				t.Fatalf("single edit lock order: %v", err)
			}
			all = rec.all()
			if n := strings.Count(all, coordNameLockSQL()); n != 1 {
				t.Fatalf("single edit advisory locks = %d, want 1:\n%s", n, all)
			}
			if strings.Index(all, "FOR UPDATE") < 0 || strings.Index(all, "FOR UPDATE") > strings.Index(all, coordNameLockSQL()) {
				t.Fatalf("single edit row lock/name lock order wrong:\n%s", all)
			}
		}
	})
}

func TestImportNameCoordinationAndIdempotentRetry(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		inbound, _, _, _ := seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		isPG := db.Dialector.Name() == "postgres"
		t.Cleanup(coordClearHooks)

		// New API create holds name lock; import same name must wait and then
		// fail validation without creating outbounds/subscriptions.
		coordClearHooks()
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var newOnce sync.Once
		clientSingleAfterNameCheckHook = func() {
			newOnce.Do(func() {
				close(entered)
				<-release
			})
		}
		newDone := make(chan *ClientResourceError, 1)
		go func() {
			_, ce := coordNewAPICreate(svc, "IC-001")
			newDone <- ce
		}()
		coordWaitSignal(t, entered, "new API create after name check")
		impBefore := make(chan struct{})
		var impOnce sync.Once
		importBeforeNameLockHook = func() { impOnce.Do(func() { close(impBefore) }) }
		impStarted := make(chan struct{})
		impDone := make(chan *ImportError, 1)
		go func() {
			close(impStarted)
			_, ierr := (&ImportService{}).Import(coordImportRequest(inbound.Id, "IC"), "admin", "imp-vs-new-1", "panel.example")
			impDone <- ierr
		}()
		if isPG {
			coordWaitSignal(t, impBefore, "import before name lock")
		} else {
			coordWaitSignal(t, impStarted, "import goroutine start")
		}
		coordAssertBlocked(t, impDone, "import against new API create")
		unblock()
		if ce := coordWaitResult(t, newDone, "new API create result"); ce != nil {
			t.Fatalf("new API create: %+v", ce)
		}
		if ierr := coordWaitResult(t, impDone, "import result"); ierr == nil || ierr.Code != "VALIDATION_FAILED" {
			t.Fatalf("import against new-API name = %+v", ierr)
		}
		if n := coordCount(t, db, "clients", "name = ?", "IC-001"); n != 1 {
			t.Fatalf("clients IC-001 = %d", n)
		}
		if n := coordCount(t, db, "outbounds", "tag = ?", "out-IC-001"); n != 0 {
			t.Fatalf("failed import left outbound rows=%d", n)
		}
		if n := coordCount(t, db, "import_batches", "idem_key = ?", "imp-vs-new-1"); n != 0 {
			t.Fatalf("failed import left import batch rows=%d", n)
		}

		// Import paused after prepare (holding name lock); new API create same
		// name must wait, then NAME_CONFLICT.
		coordClearHooks()
		entered = make(chan struct{})
		release = make(chan struct{})
		releaseOnce = sync.Once{}
		unblock = func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var impHoldOnce sync.Once
		importAfterNameCheckHook = func() {
			impHoldOnce.Do(func() {
				close(entered)
				<-release
			})
		}
		impDone2 := make(chan *ImportError, 1)
		go func() {
			_, ierr := (&ImportService{}).Import(coordImportRequest(inbound.Id, "IC2"), "admin", "imp-hold-2", "panel.example")
			impDone2 <- ierr
		}()
		coordWaitSignal(t, entered, "import after name check")
		newWaiting := make(chan struct{})
		var newWaitOnce sync.Once
		if isPG {
			clientSingleBeforeNameLockHook = func() { newWaitOnce.Do(func() { close(newWaiting) }) }
		}
		newStarted := make(chan struct{})
		newDone2 := make(chan *ClientResourceError, 1)
		go func() {
			close(newStarted)
			_, ce := coordNewAPICreate(svc, "IC2-001")
			newDone2 <- ce
		}()
		if isPG {
			coordWaitSignal(t, newWaiting, "new API before name lock")
		} else {
			coordWaitSignal(t, newStarted, "new API goroutine start")
		}
		coordAssertBlocked(t, newDone2, "new API create against import")
		unblock()
		if ierr := coordWaitResult(t, impDone2, "import result"); ierr != nil {
			t.Fatalf("import hold: %+v", ierr)
		}
		if ce := coordWaitResult(t, newDone2, "new API create result"); ce == nil || ce.Code != "NAME_CONFLICT" {
			t.Fatalf("new API against import name = %+v", ce)
		}
		if n := coordCount(t, db, "clients", "name = ?", "IC2-001"); n != 1 {
			t.Fatalf("clients IC2-001 = %d", n)
		}
		if n := coordCount(t, db, "outbounds", "tag = ?", "out-IC2-001"); n != 1 {
			t.Fatalf("outbounds out-IC2-001 = %d", n)
		}
		if n := coordCount(t, db, "subscription_groups", "name = ?", "IC2-1-1"); n != 1 {
			t.Fatalf("subscription groups IC2-1-1 = %d", n)
		}

		// Legacy Save new holds name lock; import prefix colliding with it waits
		// then validation-fails.
		coordClearHooks()
		entered = make(chan struct{})
		release = make(chan struct{})
		releaseOnce = sync.Once{}
		unblock = func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var legacyOnce sync.Once
		clientLegacySaveAfterNameCheckHook = func(act string) {
			if act == "new" {
				legacyOnce.Do(func() {
					close(entered)
					<-release
				})
			}
		}
		oldDone := make(chan error, 1)
		go func() {
			_, err := (&ConfigService{}).Save("clients", "new", coordClientPayload(t, 0, "IC3-001"), "", "admin", "panel.example")
			oldDone <- err
		}()
		coordWaitSignal(t, entered, "legacy new after name check")
		impBefore3 := make(chan struct{})
		var impBeforeOnce3 sync.Once
		importBeforeNameLockHook = func() { impBeforeOnce3.Do(func() { close(impBefore3) }) }
		impStarted3 := make(chan struct{})
		impDone3 := make(chan *ImportError, 1)
		go func() {
			close(impStarted3)
			_, ierr := (&ImportService{}).Import(coordImportRequest(inbound.Id, "IC3"), "admin", "imp-vs-legacy-3", "panel.example")
			impDone3 <- ierr
		}()
		if isPG {
			coordWaitSignal(t, impBefore3, "import before name lock")
		} else {
			coordWaitSignal(t, impStarted3, "import goroutine start")
		}
		coordAssertBlocked(t, impDone3, "import against legacy Save")
		unblock()
		if err := coordWaitResult(t, oldDone, "legacy new result"); err != nil {
			t.Fatalf("legacy new: %v", err)
		}
		if ierr := coordWaitResult(t, impDone3, "import result"); ierr == nil || ierr.Code != "VALIDATION_FAILED" {
			t.Fatalf("import against legacy name = %+v", ierr)
		}
		if n := coordCount(t, db, "clients", "name = ?", "IC3-001"); n != 1 {
			t.Fatalf("clients IC3-001 = %d", n)
		}

		// Concurrent same-key import retry: first holds name lock after prepare;
		// second must wait, then recheck idempotency and replay the same batch.
		coordClearHooks()
		entered = make(chan struct{})
		release = make(chan struct{})
		releaseOnce = sync.Once{}
		unblock = func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		var firstImpOnce sync.Once
		importAfterNameCheckHook = func() {
			firstImpOnce.Do(func() {
				close(entered)
				<-release
			})
		}
		type impOut struct {
			res *ImportResult
			err *ImportError
		}
		reqSame := coordImportRequest(inbound.Id, "IC4")
		firstOut := make(chan impOut, 1)
		go func() {
			res, ierr := (&ImportService{}).Import(reqSame, "admin", "coord-same-key", "panel.example")
			firstOut <- impOut{res, ierr}
		}()
		coordWaitSignal(t, entered, "first import after name check")
		secondBefore := make(chan struct{})
		var secondOnce sync.Once
		importBeforeNameLockHook = func() { secondOnce.Do(func() { close(secondBefore) }) }
		secondStarted := make(chan struct{})
		secondOut := make(chan impOut, 1)
		go func() {
			close(secondStarted)
			res, ierr := (&ImportService{}).Import(reqSame, "admin", "coord-same-key", "panel.example")
			secondOut <- impOut{res, ierr}
		}()
		if isPG {
			coordWaitSignal(t, secondBefore, "second import before name lock")
		} else {
			coordWaitSignal(t, secondStarted, "second import goroutine start")
		}
		coordAssertBlocked(t, secondOut, "second same-key import")
		unblock()
		first := coordWaitResult(t, firstOut, "first import result")
		second := coordWaitResult(t, secondOut, "second import result")
		if first.err != nil || second.err != nil {
			t.Fatalf("concurrent same-key import errors: first=%+v second=%+v", first.err, second.err)
		}
		if first.res.BatchID == "" || second.res.BatchID != first.res.BatchID {
			t.Fatalf("same-key batch ids: first=%+v second=%+v", first.res, second.res)
		}
		if first.res.Replayed || !second.res.Replayed {
			t.Fatalf("replay flags: first=%v second=%v", first.res.Replayed, second.res.Replayed)
		}
		if n := coordCount(t, db, "clients", "name = ?", "IC4-001"); n != 1 {
			t.Fatalf("same-key clients IC4-001 = %d", n)
		}
		if n := coordCount(t, db, "import_batches", "idem_key = ?", "coord-same-key"); n != 1 {
			t.Fatalf("same-key import batches = %d", n)
		}
		if n := coordCount(t, db, "outbounds", "tag = ?", "out-IC4-001"); n != 1 {
			t.Fatalf("same-key outbounds = %d", n)
		}
		if n := coordCount(t, db, "subscription_groups", "name = ?", "IC4-1-1"); n != 1 {
			t.Fatalf("same-key subscription groups = %d", n)
		}

		// Dry-run and already-hit replay must not call import hooks or take the
		// advisory name lock. A real successful import takes it exactly once.
		coordClearHooks()
		hookCalled := false
		importBeforeNameLockHook = func() { hookCalled = true }
		importAfterNameCheckHook = func() { hookCalled = true }
		rec := &clientPageSQLLogger{}
		prev := db.Logger
		db.Logger = rec
		dry := coordImportRequest(inbound.Id, "IC5")
		dry.DryRun = true
		res, ierr := (&ImportService{}).Import(dry, "admin", "dry-key", "panel.example")
		if ierr != nil || res == nil || !res.Valid {
			db.Logger = prev
			t.Fatalf("dry-run import = %+v %+v", res, ierr)
		}
		if hookCalled || (isPG && strings.Contains(rec.all(), coordNameLockSQL())) {
			db.Logger = prev
			t.Fatalf("dry-run import took coordination locks/hooks: hook=%v sql=%s", hookCalled, rec.all())
		}
		coordClearHooks()
		rec.reset()
		realReq := coordImportRequest(inbound.Id, "IC5")
		res, ierr = (&ImportService{}).Import(realReq, "admin", "real-key-5", "panel.example")
		if ierr != nil || res == nil {
			db.Logger = prev
			t.Fatalf("real import = %+v %+v", res, ierr)
		}
		if isPG {
			if n := strings.Count(rec.all(), coordNameLockSQL()); n != 1 {
				db.Logger = prev
				t.Fatalf("real import advisory locks = %d, want 1:\n%s", n, rec.all())
			}
		}
		replayCalled := false
		importBeforeNameLockHook = func() { replayCalled = true }
		importAfterNameCheckHook = func() { replayCalled = true }
		rec.reset()
		replay, ierr := (&ImportService{}).Import(coordImportRequest(inbound.Id, "IC5"), "admin", "real-key-5", "panel.example")
		db.Logger = prev
		if ierr != nil || replay == nil || !replay.Replayed {
			t.Fatalf("import replay = %+v %+v", replay, ierr)
		}
		if replayCalled || (isPG && strings.Contains(rec.all(), coordNameLockSQL())) {
			t.Fatalf("replay import took coordination locks/hooks: hook=%v sql=%s", replayCalled, rec.all())
		}
		coordClearHooks()

		// Existing same-name rejection: new API, legacy Save and import prefix
		// all reject without creating siblings/audit.
		if _, ce := coordNewAPICreate(svc, "IC5-001"); ce == nil || ce.Code != "NAME_CONFLICT" {
			t.Fatalf("new API existing name = %+v", ce)
		}
		if _, err := (&ConfigService{}).Save("clients", "new", coordClientPayload(t, 0, "IC5-001"), "", "admin", "panel.example"); err == nil || !strings.Contains(err.Error(), "already in use") {
			t.Fatalf("legacy existing name = %v", err)
		}
		if _, ierr := (&ImportService{}).Import(coordImportRequest(inbound.Id, "IC5"), "admin", "existing-name-key", "panel.example"); ierr == nil || ierr.Code != "VALIDATION_FAILED" {
			t.Fatalf("import existing name = %+v", ierr)
		}
		if n := coordCount(t, db, "clients", "name = ?", "IC5-001"); n != 1 {
			t.Fatalf("existing name rows = %d", n)
		}
	})
}
