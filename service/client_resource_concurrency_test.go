package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
)

func waitTestSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitTestErrorResult(t *testing.T, ch <-chan *ClientResourceError, label string) *ClientResourceError {
	t.Helper()
	select {
	case ce := <-ch:
		return ce
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		return nil
	}
}

func TestClientPatchDeleteLockRowAgainstConcurrentDelete(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		in1, in2, _, _ := seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		isPG := db.Dialector.Name() == "postgres"
		t.Cleanup(func() {
			clientSingleBeforeRowLockHook = nil
			clientActionBeforeRowLockHook = nil
		})

		// Patch only relations: no client-column UPDATE would notice a deleted
		// row, so an unlocked read allowed a committed orphan relation.
		c1 := seedBatchClient(t, db, "lock-patch-client", "lk", 0, 0, []uint{in1.Id})
		delTx := db.Begin()
		if delTx.Error != nil {
			t.Fatal(delTx.Error)
		}
		if err := delTx.Where("id = ?", c1.Id).Delete(&model.Client{}).Error; err != nil {
			delTx.Rollback()
			t.Fatal(err)
		}
		beforeLock := make(chan struct{})
		var beforeOnce sync.Once
		clientSingleBeforeRowLockHook = func() { beforeOnce.Do(func() { close(beforeLock) }) }
		started := make(chan struct{})
		type patchOut struct {
			res *ClientWriteResult
			ce  *ClientResourceError
		}
		outCh := make(chan patchOut, 1)
		go func() {
			close(started)
			res, ce := svc.PatchClient(c1.Id, json.RawMessage(fmt.Sprintf(`{"inbounds":[%d,%d]}`, in1.Id, in2.Id)), "admin")
			outCh <- patchOut{res, ce}
		}()
		if isPG {
			waitTestSignal(t, beforeLock, "patch transaction before row lock")
		} else {
			waitTestSignal(t, started, "patch goroutine start")
		}
		if err := delTx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		out := <-outCh
		clientSingleBeforeRowLockHook = nil
		if out.ce == nil || out.ce.Code != "CLIENT_NOT_FOUND" || out.res != nil {
			t.Fatalf("relation-only patch vs concurrent delete = %+v %+v", out.res, out.ce)
		}
		var orphan int64
		db.Model(&model.ClientInbound{}).Where("client_id = ?", c1.Id).Count(&orphan)
		if orphan != 0 {
			t.Fatalf("patch left %d orphan client_inbounds rows", orphan)
		}
		var patchAudit int64
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "patch").Count(&patchAudit)
		if patchAudit != 0 {
			t.Fatalf("failed patch wrote %d audit rows", patchAudit)
		}

		// Delete vs concurrent delete: no false success/audit.
		c2 := seedBatchClient(t, db, "lock-delete-client", "lk", 0, 0, nil)
		delTx2 := db.Begin()
		if delTx2.Error != nil {
			t.Fatal(delTx2.Error)
		}
		if err := delTx2.Where("id = ?", c2.Id).Delete(&model.Client{}).Error; err != nil {
			delTx2.Rollback()
			t.Fatal(err)
		}
		beforeLock2 := make(chan struct{})
		var beforeOnce2 sync.Once
		clientSingleBeforeRowLockHook = func() { beforeOnce2.Do(func() { close(beforeLock2) }) }
		started2 := make(chan struct{})
		delCh := make(chan *ClientResourceError, 1)
		go func() {
			close(started2)
			_, ce := svc.DeleteClient(c2.Id, "admin")
			delCh <- ce
		}()
		if isPG {
			waitTestSignal(t, beforeLock2, "delete transaction before row lock")
		} else {
			waitTestSignal(t, started2, "delete goroutine start")
		}
		if err := delTx2.Commit().Error; err != nil {
			t.Fatal(err)
		}
		ce := waitTestErrorResult(t, delCh, "concurrent delete result")
		clientSingleBeforeRowLockHook = nil
		if ce == nil || ce.Code != "CLIENT_NOT_FOUND" {
			t.Fatalf("delete vs concurrent delete = %+v", ce)
		}
		var deleteAudit int64
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "delete").Count(&deleteAudit)
		if deleteAudit != 0 {
			t.Fatalf("failed delete wrote %d audit rows", deleteAudit)
		}
	})
}

func TestClientPatchRenameAndCredentialConcurrentPreservesLatest(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		c := seedBatchClient(t, db, "rename-concurrent", "rc", 0, 0, nil)
		var before model.Client
		db.First(&before, c.Id)
		oldUUID := before.UUID
		if oldUUID == "" {
			oldUUID = "old-uuid"
		}
		isPG := db.Dialector.Name() == "postgres"
		outerLoaded := make(chan struct{})
		outerRelease := make(chan struct{})
		var outerOnce sync.Once
		clientSingleAfterLoadHook = func() {
			outerOnce.Do(func() {
				close(outerLoaded)
				<-outerRelease
			})
		}
		t.Cleanup(func() {
			clientSingleAfterLoadHook = nil
			clientActionBeforeRowLockHook = nil
		})
		outerDone := make(chan *ClientResourceError, 1)
		var outerRes *ClientWriteResult
		go func() {
			res, ce := svc.PatchClient(c.Id, json.RawMessage(`{"name":"rename-concurrent-new"}`), "admin")
			if res != nil {
				outerRes = res
			}
			outerDone <- ce
		}()
		waitTestSignal(t, outerLoaded, "rename transaction after load")

		rotateEntered := make(chan struct{})
		var rotateOnce sync.Once
		if isPG {
			clientActionBeforeRowLockHook = func() { rotateOnce.Do(func() { close(rotateEntered) }) }
		}
		rotateStarted := make(chan struct{})
		rotateDone := make(chan *ClientResourceError, 1)
		go func() {
			close(rotateStarted)
			_, ce := svc.ClientAction(c.Id, json.RawMessage(`{"action":"rotateCredential","params":{}}`), "admin", "rename-rotate-key")
			rotateDone <- ce
		}()
		if isPG {
			waitTestSignal(t, rotateEntered, "rotate transaction before row lock")
		} else {
			waitTestSignal(t, rotateStarted, "rotate goroutine start")
		}
		select {
		case ce := <-rotateDone:
			close(outerRelease)
			t.Fatalf("rotate completed before rename committed: %+v", ce)
		case <-time.After(250 * time.Millisecond):
		}
		close(outerRelease)
		if ce := waitTestErrorResult(t, outerDone, "rename result"); ce != nil {
			t.Fatalf("rename patch: %+v", ce)
		}
		if ce := waitTestErrorResult(t, rotateDone, "rotate result"); ce != nil {
			t.Fatalf("concurrent rotate action: %+v", ce)
		}
		clientSingleAfterLoadHook = nil
		clientActionBeforeRowLockHook = nil
		if outerRes == nil || outerRes.ID != c.Id {
			t.Fatalf("rename result = %+v", outerRes)
		}
		var after model.Client
		db.First(&after, c.Id)
		if after.Name != "rename-concurrent-new" {
			t.Fatalf("renamed name = %q", after.Name)
		}
		if after.UUID == oldUUID || after.UUID == "" {
			t.Fatalf("rotate did not apply after rename: uuid=%q old=%q", after.UUID, oldUUID)
		}
		cfg := string(after.Config)
		if !strings.Contains(cfg, after.UUID) || !strings.Contains(cfg, `"rename-concurrent-new"`) {
			t.Fatalf("rename/rotate stale config overwrite: uuid=%q config=%s", after.UUID, cfg)
		}
	})
}

func TestClientConcurrentSameNameWindow(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		isPG := db.Dialector.Name() == "postgres"
		t.Cleanup(func() {
			clientSingleAfterNameCheckHook = nil
			clientSingleBeforeNameLockHook = nil
			clientBatchCreateAfterNameCheckHook = nil
			clientBatchBeforeNameLockHook = nil
		})

		// Concurrent single creates with one name. Both goroutines signal after
		// entering their transaction (before the name lock); the first pauses
		// after validation while the second must be blocked before reaching it.
		bothEntered := make(chan struct{})
		var enteredMu sync.Mutex
		enteredCount := 0
		clientSingleBeforeNameLockHook = func() {
			enteredMu.Lock()
			enteredCount++
			if enteredCount == 2 {
				close(bothEntered)
			}
			enteredMu.Unlock()
		}
		firstChecked := make(chan struct{})
		secondChecked := make(chan struct{})
		releaseFirst := make(chan struct{})
		var checkMu sync.Mutex
		checkHits := 0
		clientSingleAfterNameCheckHook = func() {
			checkMu.Lock()
			checkHits++
			n := checkHits
			checkMu.Unlock()
			if n == 1 {
				close(firstChecked)
				<-releaseFirst
			} else {
				close(secondChecked)
			}
		}
		firstRes := make(chan *ClientResourceError, 1)
		secondRes := make(chan *ClientResourceError, 1)
		go func() {
			_, ce := svc.CreateClient(json.RawMessage(`{"name":"dup-race-name","enable":true,"config":{"mixed":{"username":"dup-race-name","password":"pw"}}}`), "admin")
			firstRes <- ce
		}()
		waitTestSignal(t, firstChecked, "first create after validation")
		secondStarted := make(chan struct{})
		go func() {
			close(secondStarted)
			_, ce := svc.CreateClient(json.RawMessage(`{"name":"dup-race-name","enable":true,"config":{"mixed":{"username":"dup-race-name","password":"pw"}}}`), "admin")
			secondRes <- ce
		}()
		if isPG {
			waitTestSignal(t, bothEntered, "second create before name lock")
		} else {
			waitTestSignal(t, secondStarted, "second create goroutine start")
		}
		secondPassedEarly := false
		select {
		case <-secondChecked:
			secondPassedEarly = true
		case <-time.After(200 * time.Millisecond):
		}
		close(releaseFirst)
		ce1 := waitTestErrorResult(t, firstRes, "first create result")
		ce2 := waitTestErrorResult(t, secondRes, "second create result")
		clientSingleAfterNameCheckHook = nil
		clientSingleBeforeNameLockHook = nil
		successes, conflicts := 0, 0
		for _, ce := range []*ClientResourceError{ce1, ce2} {
			if ce == nil {
				successes++
			} else if ce.Code == "NAME_CONFLICT" {
				conflicts++
			} else {
				t.Fatalf("unexpected create race error: %+v (secondPassedEarly=%v)", ce, secondPassedEarly)
			}
		}
		var dupCount int64
		db.Model(&model.Client{}).Where("name = ?", "dup-race-name").Count(&dupCount)
		if successes != 1 || conflicts != 1 || dupCount != 1 {
			t.Fatalf("concurrent same-name create: successes=%d conflicts=%d rows=%d earlySecond=%v", successes, conflicts, dupCount, secondPassedEarly)
		}

		// Concurrent renames to one target name.
		a := seedBatchClient(t, db, "rename-race-a", "rr", 0, 0, nil)
		b := seedBatchClient(t, db, "rename-race-b", "rr", 0, 0, nil)
		bothEntered = make(chan struct{})
		enteredMu.Lock()
		enteredCount = 0
		enteredMu.Unlock()
		clientSingleBeforeNameLockHook = func() {
			enteredMu.Lock()
			enteredCount++
			if enteredCount == 2 {
				close(bothEntered)
			}
			enteredMu.Unlock()
		}
		firstChecked = make(chan struct{})
		secondChecked = make(chan struct{})
		releaseFirst = make(chan struct{})
		checkMu.Lock()
		checkHits = 0
		checkMu.Unlock()
		clientSingleAfterNameCheckHook = func() {
			checkMu.Lock()
			checkHits++
			n := checkHits
			checkMu.Unlock()
			if n == 1 {
				close(firstChecked)
				<-releaseFirst
			} else {
				close(secondChecked)
			}
		}
		renameCh := make(chan *ClientResourceError, 2)
		go func() {
			_, ce := svc.PatchClient(a.Id, json.RawMessage(`{"name":"dup-target-name"}`), "admin")
			renameCh <- ce
		}()
		waitTestSignal(t, firstChecked, "first rename after validation")
		secondRenameStarted := make(chan struct{})
		go func() {
			close(secondRenameStarted)
			_, ce := svc.PatchClient(b.Id, json.RawMessage(`{"name":"dup-target-name"}`), "admin")
			renameCh <- ce
		}()
		if isPG {
			waitTestSignal(t, bothEntered, "second rename before name lock")
		} else {
			waitTestSignal(t, secondRenameStarted, "second rename goroutine start")
		}
		secondRenameEarly := false
		select {
		case <-secondChecked:
			secondRenameEarly = true
		case <-time.After(200 * time.Millisecond):
		}
		close(releaseFirst)
		successes, conflicts = 0, 0
		for i := 0; i < 2; i++ {
			ce := waitTestErrorResult(t, renameCh, "rename result")
			if ce == nil {
				successes++
			} else if ce.Code == "NAME_CONFLICT" {
				conflicts++
			} else {
				t.Fatalf("unexpected rename race error: %+v", ce)
			}
		}
		clientSingleAfterNameCheckHook = nil
		clientSingleBeforeNameLockHook = nil
		var renamed int64
		db.Model(&model.Client{}).Where("name = ?", "dup-target-name").Count(&renamed)
		if successes != 1 || conflicts != 1 || renamed != 1 {
			t.Fatalf("concurrent same-target rename: successes=%d conflicts=%d rows=%d earlySecond=%v", successes, conflicts, renamed, secondRenameEarly)
		}
	})
}

func TestClientBatchCreateNameCoordination(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		isPG := db.Dialector.Name() == "postgres"
		t.Cleanup(func() {
			clientBatchCreateAfterNameCheckHook = nil
			clientBatchBeforeNameLockHook = nil
			clientSingleBeforeNameLockHook = nil
		})

		// Batch create paused after its name check holding the shared name lock;
		// a concurrent single create must enter its transaction and block before
		// validation, not slip in a duplicate.
		batchChecked := make(chan struct{})
		releaseBatch := make(chan struct{})
		var batchOnce sync.Once
		clientBatchCreateAfterNameCheckHook = func() {
			batchOnce.Do(func() {
				close(batchChecked)
				<-releaseBatch
			})
		}
		batchBody := `{"action":"create","params":{"items":[{"name":"race-batch-single","enable":true,"config":{"mixed":{"username":"race-batch-single","password":"pw"}}}]}}`
		batchDone := make(chan *ClientResourceError, 1)
		go func() {
			_, ce := svc.ClientBatch(json.RawMessage(batchBody), "admin", "batch-single-race")
			batchDone <- ce
		}()
		waitTestSignal(t, batchChecked, "batch create after name check")
		singleEntered := make(chan struct{})
		var singleOnce sync.Once
		clientSingleBeforeNameLockHook = func() { singleOnce.Do(func() { close(singleEntered) }) }
		singleDone := make(chan *ClientResourceError, 1)
		singleStarted := make(chan struct{})
		go func() {
			close(singleStarted)
			_, ce := svc.CreateClient(json.RawMessage(`{"name":"race-batch-single","enable":true,"config":{"mixed":{"username":"race-batch-single","password":"pw"}}}`), "admin")
			singleDone <- ce
		}()
		if isPG {
			waitTestSignal(t, singleEntered, "single create before name lock")
		} else {
			waitTestSignal(t, singleStarted, "single create goroutine start")
		}
		singleEarly := false
		var singleCE *ClientResourceError
		select {
		case singleCE = <-singleDone:
			singleEarly = true
		case <-time.After(200 * time.Millisecond):
		}
		close(releaseBatch)
		batchCE := waitTestErrorResult(t, batchDone, "batch create result")
		if !singleEarly {
			singleCE = waitTestErrorResult(t, singleDone, "single create result")
		}
		clientBatchCreateAfterNameCheckHook = nil
		clientSingleBeforeNameLockHook = nil
		successes, conflicts := 0, 0
		for _, ce := range []*ClientResourceError{batchCE, singleCE} {
			if ce == nil {
				successes++
			} else if ce.Code == "NAME_CONFLICT" {
				conflicts++
			} else {
				t.Fatalf("unexpected batch/single error: %+v", ce)
			}
		}
		var rows int64
		db.Model(&model.Client{}).Where("name = ?", "race-batch-single").Count(&rows)
		if successes != 1 || conflicts != 1 || rows != 1 {
			t.Fatalf("batch/single same-name race: successes=%d conflicts=%d rows=%d earlySingle=%v", successes, conflicts, rows, singleEarly)
		}

		// Two concurrent batch creates with the same name.
		batchChecked2 := make(chan struct{})
		releaseBatch2 := make(chan struct{})
		var firstBatchOnce sync.Once
		clientBatchCreateAfterNameCheckHook = func() {
			firstBatchOnce.Do(func() {
				close(batchChecked2)
				<-releaseBatch2
			})
		}
		body2 := `{"action":"create","params":{"items":[{"name":"race-batch-batch","enable":true,"config":{"mixed":{"username":"race-batch-batch","password":"pw"}}}]}}`
		b1 := make(chan *ClientResourceError, 1)
		b2 := make(chan *ClientResourceError, 1)
		go func() {
			_, ce := svc.ClientBatch(json.RawMessage(body2), "admin", "batch-batch-1")
			b1 <- ce
		}()
		waitTestSignal(t, batchChecked2, "first batch create after name check")
		secondEntered := make(chan struct{})
		var secondOnce sync.Once
		clientBatchBeforeNameLockHook = func() { secondOnce.Do(func() { close(secondEntered) }) }
		b2Started := make(chan struct{})
		go func() {
			close(b2Started)
			_, ce := svc.ClientBatch(json.RawMessage(body2), "admin", "batch-batch-2")
			b2 <- ce
		}()
		if isPG {
			waitTestSignal(t, secondEntered, "second batch create before name lock")
		} else {
			waitTestSignal(t, b2Started, "second batch create goroutine start")
		}
		b2Early := false
		var b2CE *ClientResourceError
		select {
		case b2CE = <-b2:
			b2Early = true
		case <-time.After(200 * time.Millisecond):
		}
		close(releaseBatch2)
		b1CE := waitTestErrorResult(t, b1, "first batch result")
		if !b2Early {
			b2CE = waitTestErrorResult(t, b2, "second batch result")
		}
		clientBatchCreateAfterNameCheckHook = nil
		clientBatchBeforeNameLockHook = nil
		successes, conflicts = 0, 0
		for _, ce := range []*ClientResourceError{b1CE, b2CE} {
			if ce == nil {
				successes++
			} else if ce.Code == "NAME_CONFLICT" {
				conflicts++
			} else {
				t.Fatalf("unexpected batch/batch error: %+v", ce)
			}
		}
		rows = 0
		db.Model(&model.Client{}).Where("name = ?", "race-batch-batch").Count(&rows)
		if successes != 1 || conflicts != 1 || rows != 1 {
			t.Fatalf("batch/batch same-name race: successes=%d conflicts=%d rows=%d earlySecond=%v", successes, conflicts, rows, b2Early)
		}

		// Rollback after taking the name lock releases it and leaves no row for
		// a concurrent single create of the same name.
		batchRollbackChecked := make(chan struct{})
		releaseRollback := make(chan struct{})
		var rollbackOnce sync.Once
		clientBatchCreateAfterNameCheckHook = func() {
			rollbackOnce.Do(func() {
				close(batchRollbackChecked)
				<-releaseRollback
			})
		}
		rollbackBody := `{"action":"create","params":{"items":[{"name":"race-rollback","enable":true,"inbounds":[999999],"config":{"mixed":{"username":"race-rollback","password":"pw"}}}]}}`
		rollbackDone := make(chan *ClientResourceError, 1)
		go func() {
			_, ce := svc.ClientBatch(json.RawMessage(rollbackBody), "admin", "batch-rollback-race")
			rollbackDone <- ce
		}()
		waitTestSignal(t, batchRollbackChecked, "rollback batch after name check")
		rbSingleEntered := make(chan struct{})
		var rbOnce sync.Once
		clientSingleBeforeNameLockHook = func() { rbOnce.Do(func() { close(rbSingleEntered) }) }
		rbSingleDone := make(chan *ClientResourceError, 1)
		rbSingleStarted := make(chan struct{})
		go func() {
			close(rbSingleStarted)
			_, ce := svc.CreateClient(json.RawMessage(`{"name":"race-rollback","enable":true,"config":{"mixed":{"username":"race-rollback","password":"pw"}}}`), "admin")
			rbSingleDone <- ce
		}()
		if isPG {
			waitTestSignal(t, rbSingleEntered, "rollback single create before name lock")
		} else {
			waitTestSignal(t, rbSingleStarted, "rollback single create goroutine start")
		}
		select {
		case ce := <-rbSingleDone:
			close(releaseRollback)
			t.Fatalf("single create completed while rollback batch held name lock: %+v", ce)
		case <-time.After(200 * time.Millisecond):
		}
		close(releaseRollback)
		if ce := waitTestErrorResult(t, rollbackDone, "rollback batch result"); ce == nil || ce.Code != "INVALID_INBOUNDS" {
			t.Fatalf("rollback batch result = %+v", ce)
		}
		if ce := waitTestErrorResult(t, rbSingleDone, "rollback single result"); ce != nil {
			t.Fatalf("single create after batch rollback: %+v", ce)
		}
		rows = 0
		db.Model(&model.Client{}).Where("name = ?", "race-rollback").Count(&rows)
		if rows != 1 {
			t.Fatalf("rollback/single race rows = %d, want 1", rows)
		}
	})
}

func TestClientBatchCreateReplaySkipsNameLock(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		originalBody := `{"action":"create","params":{"items":[{"name":"replay-name-target","enable":true,"config":{"mixed":{"username":"replay-name-target","password":"pw"}}}]}}`
		first, ce := svc.ClientBatch(json.RawMessage(originalBody), "admin", "replay-name-key")
		if ce != nil || first.Matched != 1 {
			t.Fatalf("initial batch create = %+v %+v", first, ce)
		}
		// Another name write holds the shared name lock.
		blocked := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		clientBatchCreateAfterNameCheckHook = func() {
			once.Do(func() {
				close(blocked)
				<-release
			})
		}
		t.Cleanup(func() { clientBatchCreateAfterNameCheckHook = nil })
		otherDone := make(chan *ClientResourceError, 1)
		go func() {
			_, ce := svc.ClientBatch(json.RawMessage(`{"action":"create","params":{"items":[{"name":"other-name-write","enable":true,"config":{"mixed":{"username":"other-name-write","password":"pw"}}}]}}`), "admin", "other-name-key")
			otherDone <- ce
		}()
		waitTestSignal(t, blocked, "other batch create holding name lock")
		replayDone := make(chan *ClientResourceError, 1)
		var replayRes *ClientBatchResult
		go func() {
			res, ce := svc.ClientBatch(json.RawMessage(originalBody), "admin", "replay-name-key")
			replayRes = res
			replayDone <- ce
		}()
		select {
		case ce := <-replayDone:
			if ce != nil {
				close(release)
				t.Fatalf("replay failed: %+v", ce)
			}
		case <-time.After(1 * time.Second):
			close(release)
			t.Fatal("idempotent replay blocked behind unrelated name lock")
		}
		close(release)
		if ce := waitTestErrorResult(t, otherDone, "other batch create result"); ce != nil {
			t.Fatalf("other batch create: %+v", ce)
		}
		if replayRes == nil || replayRes.Matched != first.Matched || replayRes.Changed != first.Changed {
			t.Fatalf("replay result = %+v want %+v", replayRes, first)
		}
		var rows int64
		db.Model(&model.Client{}).Where("name = ?", "replay-name-target").Count(&rows)
		if rows != 1 {
			t.Fatalf("replay created %d rows, want 1", rows)
		}
	})
}
