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

func TestClientPatchDeleteLockRowAgainstConcurrentDelete(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		in1, in2, _, _ := seedBatchFixtures(t, db)
		svc := &ClientResourceService{}

		// Patch only relations: no client-column UPDATE would notice a deleted
		// row, so an unlocked read allowed a committed orphan client_inbounds
		// relation and a false success.
		c1 := seedBatchClient(t, db, "lock-patch-client", "lk", 0, 0, []uint{in1.Id})
		delTx := db.Begin()
		if delTx.Error != nil {
			t.Fatal(delTx.Error)
		}
		if err := delTx.Where("id = ?", c1.Id).Delete(&model.Client{}).Error; err != nil {
			delTx.Rollback()
			t.Fatal(err)
		}
		type patchOut struct {
			res *ClientWriteResult
			ce  *ClientResourceError
		}
		outCh := make(chan patchOut, 1)
		go func() {
			res, ce := svc.PatchClient(c1.Id, json.RawMessage(fmt.Sprintf(`{"inbounds":[%d,%d]}`, in1.Id, in2.Id)), "admin")
			outCh <- patchOut{res, ce}
		}()
		time.Sleep(150 * time.Millisecond)
		if err := delTx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		out := <-outCh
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

		// Delete vs concurrent delete: must not report a false success/audit.
		c2 := seedBatchClient(t, db, "lock-delete-client", "lk", 0, 0, nil)
		delTx2 := db.Begin()
		if delTx2.Error != nil {
			t.Fatal(delTx2.Error)
		}
		if err := delTx2.Where("id = ?", c2.Id).Delete(&model.Client{}).Error; err != nil {
			delTx2.Rollback()
			t.Fatal(err)
		}
		delCh := make(chan *ClientResourceError, 1)
		go func() {
			_, ce := svc.DeleteClient(c2.Id, "admin")
			delCh <- ce
		}()
		time.Sleep(150 * time.Millisecond)
		if err := delTx2.Commit().Error; err != nil {
			t.Fatal(err)
		}
		ce := <-delCh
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
		var once sync.Once
		rotateDone := make(chan *ClientResourceError, 1)
		clientSingleAfterLoadHook = func() {
			once.Do(func() {
				go func() {
					_, ce := svc.ClientAction(c.Id, json.RawMessage(`{"action":"rotateCredential","params":{}}`), "admin", "rename-rotate-key")
					rotateDone <- ce
				}()
				time.Sleep(150 * time.Millisecond)
			})
		}
		t.Cleanup(func() { clientSingleAfterLoadHook = nil })
		outer, ce := svc.PatchClient(c.Id, json.RawMessage(`{"name":"rename-concurrent-new"}`), "admin")
		if ce != nil {
			clientSingleAfterLoadHook = nil
			t.Fatalf("rename patch: %+v", ce)
		}
		rotCE := <-rotateDone
		clientSingleAfterLoadHook = nil
		if rotCE != nil {
			t.Fatalf("concurrent rotate action: %+v", rotCE)
		}
		if outer.ID != c.Id {
			t.Fatalf("rename result id = %d", outer.ID)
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
		if isPG {
			clientSingleAfterNameCheckHook = func() { time.Sleep(200 * time.Millisecond) }
		}
		t.Cleanup(func() {
			clientSingleAfterNameCheckHook = nil
			clientSingleNameRaceHook = nil
		})

		// Concurrent creates with one name.
		type outcome struct {
			res *ClientWriteResult
			ce  *ClientResourceError
		}
		ch := make(chan outcome, 2)
		for i := 0; i < 2; i++ {
			go func(i int) {
				res, ce := svc.CreateClient(json.RawMessage(`{"name":"dup-race-name","enable":true,"config":{"mixed":{"username":"dup-race-name","password":"pw"}}}`), "admin")
				ch <- outcome{res, ce}
			}(i)
		}
		successes, conflicts := 0, 0
		for i := 0; i < 2; i++ {
			o := <-ch
			if o.ce == nil && o.res != nil {
				successes++
			} else if o.ce != nil && o.ce.Code == "NAME_CONFLICT" {
				conflicts++
			} else {
				t.Fatalf("concurrent create unexpected outcome: %+v %+v", o.res, o.ce)
			}
		}
		var dupCount int64
		db.Model(&model.Client{}).Where("name = ?", "dup-race-name").Count(&dupCount)
		if successes != 1 || conflicts != 1 || dupCount != 1 {
			t.Fatalf("concurrent same-name create: successes=%d conflicts=%d rows=%d (duplicate names accepted: %v)", successes, conflicts, dupCount, dupCount > 1)
		}

		// Concurrent renames to one target name.
		a := seedBatchClient(t, db, "rename-race-a", "rr", 0, 0, nil)
		b := seedBatchClient(t, db, "rename-race-b", "rr", 0, 0, nil)
		ch2 := make(chan *ClientResourceError, 2)
		for _, id := range []uint{a.Id, b.Id} {
			go func(id uint) {
				_, ce := svc.PatchClient(id, json.RawMessage(`{"name":"dup-target-name"}`), "admin")
				ch2 <- ce
			}(id)
		}
		successes, conflicts = 0, 0
		for i := 0; i < 2; i++ {
			ce := <-ch2
			if ce == nil {
				successes++
			} else if ce.Code == "NAME_CONFLICT" {
				conflicts++
			} else {
				t.Fatalf("concurrent rename unexpected error: %+v", ce)
			}
		}
		var renamed int64
		db.Model(&model.Client{}).Where("name = ?", "dup-target-name").Count(&renamed)
		if successes != 1 || conflicts != 1 || renamed != 1 {
			t.Fatalf("concurrent same-target rename: successes=%d conflicts=%d rows=%d", successes, conflicts, renamed)
		}
		_ = gorm.ErrRecordNotFound
	})
}
