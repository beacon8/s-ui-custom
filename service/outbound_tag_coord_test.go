package service

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

type outboundTagResult struct {
	ok      bool
	count   int
	code    string
	errText string
	issues  map[int]string
}

func (r outboundTagResult) String() string {
	return fmt.Sprintf("{ok=%v count=%d code=%q err=%q issues=%v}", r.ok, r.count, r.code, r.errText, r.issues)
}

func outboundTagEndpointJSON(id uint, tag string) json.RawMessage {
	m := map[string]any{
		"type": "wireguard", "tag": tag,
		"address":     []string{"10.66.0.2/32"},
		"private_key": "yAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk=",
	}
	if id != 0 {
		m["id"] = id
	}
	raw, _ := json.Marshal(m)
	return raw
}

func outboundTagSocksJSON(id uint, tag string) json.RawMessage {
	m := map[string]any{
		"type": "socks", "tag": tag, "server": "198.51.100.20", "server_port": 1080, "version": "5",
	}
	if id != 0 {
		m["id"] = id
	}
	raw, _ := json.Marshal(m)
	return raw
}

func outboundTagConfigSave(obj, act string, data json.RawMessage) outboundTagResult {
	_, err := (&ConfigService{}).Save(obj, act, data, "", "admin", "panel.example")
	if err != nil {
		return outboundTagResult{errText: err.Error()}
	}
	return outboundTagResult{ok: true}
}

func outboundTagEndpointNew(tag string) outboundTagResult {
	return outboundTagConfigSave("endpoints", "new", outboundTagEndpointJSON(0, tag))
}

func outboundTagEndpointEdit(id uint, tag string) outboundTagResult {
	return outboundTagConfigSave("endpoints", "edit", outboundTagEndpointJSON(id, tag))
}

func outboundTagOutboundNew(tag string) outboundTagResult {
	return outboundTagConfigSave("outbounds", "new", outboundTagSocksJSON(0, tag))
}

func outboundTagOutboundEdit(id uint, tag string) outboundTagResult {
	return outboundTagConfigSave("outbounds", "edit", outboundTagSocksJSON(id, tag))
}

func outboundTagDirectEndpoint(db *gorm.DB, act string, data json.RawMessage) outboundTagResult {
	tx := db.Begin()
	if tx.Error != nil {
		return outboundTagResult{errText: tx.Error.Error()}
	}
	err := (&EndpointService{}).Save(tx, act, data)
	if err != nil {
		_ = tx.Rollback().Error
		return outboundTagResult{errText: err.Error()}
	}
	if commitErr := tx.Commit().Error; commitErr != nil {
		return outboundTagResult{errText: commitErr.Error()}
	}
	return outboundTagResult{ok: true}
}

func outboundTagDirectOutbound(db *gorm.DB, act string, data json.RawMessage) outboundTagResult {
	tx := db.Begin()
	if tx.Error != nil {
		return outboundTagResult{errText: tx.Error.Error()}
	}
	err := (&OutboundService{}).Save(tx, act, data)
	if err != nil {
		_ = tx.Rollback().Error
		return outboundTagResult{errText: err.Error()}
	}
	if commitErr := tx.Commit().Error; commitErr != nil {
		return outboundTagResult{errText: commitErr.Error()}
	}
	return outboundTagResult{ok: true}
}

func outboundTagBatchCall(req *OutboundBatchRequest, key string) outboundTagResult {
	res, berr := (&OutboundBatchService{}).CreateBatch(req, "admin", key)
	if berr != nil {
		out := outboundTagResult{code: berr.Code, errText: berr.Message, issues: map[int]string{}}
		for _, issue := range berr.Issues {
			if issue.Index != nil {
				out.issues[*issue.Index] = issue.Code
			}
		}
		return out
	}
	out := outboundTagResult{ok: res != nil && res.Saved}
	if res != nil {
		out.count = res.Count
	}
	return out
}

func outboundTagImportCall(req *ImportRequest, key string) outboundTagResult {
	res, ierr := (&ImportService{}).Import(req, "admin", key, "panel.example")
	if ierr != nil {
		out := outboundTagResult{code: ierr.Code, errText: ierr.Message, issues: map[int]string{}}
		for _, issue := range ierr.Errors {
			if issue.Index != nil {
				out.issues[*issue.Index] = issue.Code
			}
		}
		return out
	}
	return outboundTagResult{ok: res != nil && res.Valid, count: len(req.Nodes)}
}

func outboundTagBatchRequest(prefix, conflictTag string, count, conflictIndex int) *OutboundBatchRequest {
	items := make([]json.RawMessage, 0, count)
	for i := 0; i < count; i++ {
		tag := fmt.Sprintf("%s-%03d", prefix, i)
		if i == conflictIndex {
			tag = conflictTag
		}
		items = append(items, outboundBatchSocks(tag, fmt.Sprintf("%s-secret-%03d", prefix, i)))
	}
	return outboundBatchReq(items...)
}

func outboundTagSnapshot(t *testing.T, db *gorm.DB) map[string]int64 {
	t.Helper()
	out := make(map[string]int64)
	for name, table := range map[string]string{
		"outbounds": "outbounds", "endpoints": "endpoints", "clients": "clients",
		"changes": "changes", "import_batches": "import_batches", "bindings": "client_egress_bindings",
	} {
		var count int64
		if err := db.Table(table).Count(&count).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		out[name] = count
	}
	state, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatalf("load apply state: %v", err)
	}
	out["version"] = int64(state.Version)
	return out
}

func requireOutboundTagDelta(t *testing.T, before, after, want map[string]int64, label string) {
	t.Helper()
	for key, beforeCount := range before {
		got := after[key] - beforeCount
		expected := want[key]
		if got != expected {
			t.Errorf("%s: %s delta = %d, want %d (before=%d after=%d)", label, key, got, expected, beforeCount, after[key])
		}
	}
}

func outboundTagFindOutbound(db *gorm.DB, tag string) (model.Outbound, bool) {
	var row model.Outbound
	if err := db.Where("tag = ?", tag).Limit(1).Find(&row).Error; err != nil || row.Id == 0 {
		return model.Outbound{}, false
	}
	return row, true
}

func outboundTagFindEndpoint(db *gorm.DB, tag string) (model.Endpoint, bool) {
	var row model.Endpoint
	if err := db.Where("tag = ?", tag).Limit(1).Find(&row).Error; err != nil || row.Id == 0 {
		return model.Endpoint{}, false
	}
	return row, true
}

func outboundTagCreateOutboundFixture(t *testing.T, db *gorm.DB, tag string) model.Outbound {
	t.Helper()
	res := outboundTagOutboundNew(tag)
	if !res.ok {
		t.Fatalf("create outbound fixture %q: %s", tag, res)
	}
	row, ok := outboundTagFindOutbound(db, tag)
	if !ok {
		t.Fatalf("create outbound fixture %q: row missing", tag)
	}
	return row
}

func outboundTagCreateEndpointFixture(t *testing.T, db *gorm.DB, tag string) model.Endpoint {
	t.Helper()
	res := outboundTagEndpointNew(tag)
	if !res.ok {
		t.Fatalf("create endpoint fixture %q: %s", tag, res)
	}
	row, ok := outboundTagFindEndpoint(db, tag)
	if !ok {
		t.Fatalf("create endpoint fixture %q: row missing", tag)
	}
	return row
}

// Deterministic PG barrier: pause the holder inside the write transaction
// after its lock/tag checks and before its INSERT/UPDATE, then prove the
// second writer waits on the shared advisory tag lock instead of committing.
type outboundTagBarrier struct {
	name        string
	table       string
	action      string
	reached     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
	reachedOnce sync.Once
	registered  bool
}

func outboundTagNewBarrier(t *testing.T, db *gorm.DB, table, action string) *outboundTagBarrier {
	t.Helper()
	b := &outboundTagBarrier{
		name:    fmt.Sprintf("test:outbound_tag_barrier_%s_%s", table, action),
		table:   table,
		action:  action,
		reached: make(chan struct{}),
		release: make(chan struct{}),
	}
	cb := func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Schema == nil || tx.Statement.Schema.Table != b.table {
			return
		}
		b.reachedOnce.Do(func() {
			close(b.reached)
			<-b.release
		})
	}
	var err error
	switch action {
	case "create":
		err = db.Callback().Create().Before("gorm:create").Register(b.name, cb)
	case "update":
		err = db.Callback().Update().Before("gorm:update").Register(b.name, cb)
	default:
		t.Fatalf("unknown barrier action %q", action)
	}
	if err != nil {
		t.Fatalf("register barrier callback: %v", err)
	}
	b.registered = true
	t.Cleanup(func() {
		b.unblock()
		if b.registered {
			switch action {
			case "create":
				_ = db.Callback().Create().Remove(b.name)
			case "update":
				_ = db.Callback().Update().Remove(b.name)
			}
			b.registered = false
		}
	})
	return b
}

func (b *outboundTagBarrier) unblock() {
	b.releaseOnce.Do(func() { close(b.release) })
}

func outboundTagWaitResult(t *testing.T, ch <-chan outboundTagResult, timeout time.Duration, label string) (outboundTagResult, bool) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res, true
	case <-timer.C:
		t.Errorf("timed out waiting for %s result", label)
		return outboundTagResult{errText: "timeout"}, false
	}
}

func outboundTagWaitPGAdvisoryWaiter(t *testing.T, secondDone <-chan struct{}, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		select {
		case <-secondDone:
			return false
		default:
		}
		var count int64
		if err := database.GetDB().Raw(outboundTagAdvisoryWaiterSQL, outboundTagWriteLockKey).Scan(&count).Error; err != nil {
			return false
		}
		if count > 0 {
			return true
		}
		if time.Now().After(deadline) {
			t.Errorf("timed out waiting for second writer to block on PG advisory tag lock key %d", outboundTagWriteLockKey)
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
}

var outboundTagAdvisoryWaiterSQL = `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND objsubid = 1 AND ((classid::bigint << 32) | objid::bigint) = ?`

func runOutboundTagBarrierPG(t *testing.T, db *gorm.DB, table, action string, holder, second func() outboundTagResult) (outboundTagResult, outboundTagResult) {
	t.Helper()
	barrier := outboundTagNewBarrier(t, db, table, action)
	holderCh := make(chan outboundTagResult, 1)
	go func() { holderCh <- holder() }()
	select {
	case <-barrier.reached:
	case res := <-holderCh:
		barrier.unblock()
		t.Errorf("holder finished before %s %s write barrier: %s", action, table, res)
		return res, outboundTagResult{}
	case <-time.After(10 * time.Second):
		barrier.unblock()
		t.Errorf("timed out waiting for holder to reach %s %s barrier", action, table)
		return outboundTagResult{}, outboundTagResult{}
	}
	secondCh := make(chan outboundTagResult, 1)
	secondDone := make(chan struct{})
	go func() {
		secondCh <- second()
		close(secondDone)
	}()
	blocked := outboundTagWaitPGAdvisoryWaiter(t, secondDone, 10*time.Second)
	barrier.unblock()
	holderRes, holderOK := outboundTagWaitResult(t, holderCh, 20*time.Second, "holder")
	secondRes, secondOK := outboundTagWaitResult(t, secondCh, 20*time.Second, "second")
	if !holderOK || !secondOK {
		return holderRes, secondRes
	}
	if !blocked {
		t.Errorf("second writer did not wait on the outbound tag lock while holder paused before %s %s write: holder=%s second=%s", action, table, holderRes, secondRes)
	} else {
		t.Logf("PG barrier: second waited on outbound tag lock key=%d while holder paused before %s %s write", outboundTagWriteLockKey, action, table)
	}
	return holderRes, secondRes
}

func requireOutboundTagErr(t *testing.T, res outboundTagResult, substrs ...string) {
	t.Helper()
	if res.ok || res.errText == "" {
		t.Errorf("expected rejected writer, got %s", res)
		return
	}
	for _, substr := range substrs {
		if !strings.Contains(res.errText, substr) {
			t.Errorf("error %q does not contain %q", res.errText, substr)
		}
	}
}

func TestOutboundTagCoordinationBarrierPG(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if os.Getenv("SUI_DB_TYPE") != config.DBPostgres {
			t.Skip("PostgreSQL-only deterministic barrier")
		}
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		db := clientPageSetup(t)

		t.Run("endpoint_new_blocks_batch_102", func(t *testing.T) {
			tag := "race-bar-ep-batch-a"
			req := outboundTagBatchRequest("raceba", tag, 102, 101)
			before := outboundTagSnapshot(t, db)
			holderRes, secondRes := runOutboundTagBarrierPG(t, db, "endpoints", "create",
				func() outboundTagResult { return outboundTagEndpointNew(tag) },
				func() outboundTagResult { return outboundTagBatchCall(req, "race-bar-key-a") })
			if !holderRes.ok {
				t.Errorf("endpoint holder failed: %s", holderRes)
			}
			if secondRes.ok || secondRes.code != "VALIDATION_FAILED" || secondRes.issues[101] != "ENDPOINT_TAG_CONFLICT" {
				t.Errorf("batch rejection wrong: %s", secondRes)
			}
			if _, ok := outboundTagFindOutbound(db, tag); ok {
				t.Errorf("rejected batch inserted conflicting outbound %q", tag)
			}
			requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{"endpoints": 1, "changes": 1, "version": 1}, "endpoint first vs batch 102")
		})

		t.Run("batch_102_blocks_endpoint_new", func(t *testing.T) {
			tag := "race-bar-ep-batch-b"
			req := outboundTagBatchRequest("racebb", tag, 102, 101)
			before := outboundTagSnapshot(t, db)
			holderRes, secondRes := runOutboundTagBarrierPG(t, db, "outbounds", "create",
				func() outboundTagResult { return outboundTagBatchCall(req, "race-bar-key-b") },
				func() outboundTagResult { return outboundTagEndpointNew(tag) })
			if !holderRes.ok || holderRes.count != 102 {
				t.Errorf("batch holder failed: %s", holderRes)
			}
			requireOutboundTagErr(t, secondRes, "endpoint tag", "already in use")
			if _, ok := outboundTagFindEndpoint(db, tag); ok {
				t.Errorf("rejected endpoint inserted conflicting endpoint %q", tag)
			}
			requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{"outbounds": 102, "import_batches": 1, "changes": 1, "version": 1}, "batch 102 first vs endpoint")
		})

		t.Run("endpoint_new_blocks_outbound_rename", func(t *testing.T) {
			base := outboundTagCreateOutboundFixture(t, db, "race-ren-base-a")
			tag := "race-ren-target-a"
			before := outboundTagSnapshot(t, db)
			holderRes, secondRes := runOutboundTagBarrierPG(t, db, "endpoints", "create",
				func() outboundTagResult { return outboundTagEndpointNew(tag) },
				func() outboundTagResult {
					return outboundTagDirectOutbound(db, "edit", outboundTagSocksJSON(base.Id, tag))
				})
			if !holderRes.ok {
				t.Errorf("endpoint holder failed: %s", holderRes)
			}
			requireOutboundTagErr(t, secondRes, "outbound tag", "already in use")
			row, ok := outboundTagFindOutbound(db, base.Tag)
			if !ok || row.Id != base.Id {
				t.Errorf("rejected rename changed outbound row: %+v ok=%v", row, ok)
			}
			if _, ok := outboundTagFindOutbound(db, tag); ok {
				t.Errorf("rejected rename inserted outbound %q", tag)
			}
			requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{"endpoints": 1, "changes": 1, "version": 1}, "endpoint first vs outbound rename")
		})

		t.Run("outbound_rename_blocks_endpoint_new", func(t *testing.T) {
			base := outboundTagCreateOutboundFixture(t, db, "race-ren-base-b")
			tag := "race-ren-target-b"
			before := outboundTagSnapshot(t, db)
			holderRes, secondRes := runOutboundTagBarrierPG(t, db, "outbounds", "update",
				func() outboundTagResult {
					return outboundTagDirectOutbound(db, "edit", outboundTagSocksJSON(base.Id, tag))
				},
				func() outboundTagResult { return outboundTagEndpointNew(tag) })
			if !holderRes.ok {
				t.Errorf("outbound rename holder failed: %s", holderRes)
			}
			requireOutboundTagErr(t, secondRes, "endpoint tag", "already in use")
			if row, ok := outboundTagFindOutbound(db, tag); !ok || row.Id != base.Id {
				t.Errorf("committed rename missing: %+v ok=%v", row, ok)
			}
			if _, ok := outboundTagFindEndpoint(db, tag); ok {
				t.Errorf("rejected endpoint inserted conflicting endpoint %q", tag)
			}
			requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{}, "outbound rename first vs endpoint")
		})

		// Single writer pairs bypass ConfigService's in-process coreCommitMu on
		// both sides (equivalent to two panel processes sharing PostgreSQL).
		t.Run("single_new_pair_both_orders", func(t *testing.T) {
			prev := corePtr
			corePtr = core.NewCore()
			defer func() { corePtr = prev }()

			tagA := "race-single-new-a"
			beforeA := outboundTagSnapshot(t, db)
			holderA, secondA := runOutboundTagBarrierPG(t, db, "endpoints", "create",
				func() outboundTagResult {
					return outboundTagDirectEndpoint(db, "new", outboundTagEndpointJSON(0, tagA))
				},
				func() outboundTagResult { return outboundTagDirectOutbound(db, "new", outboundTagSocksJSON(0, tagA)) })
			if !holderA.ok {
				t.Errorf("endpoint direct holder failed: %s", holderA)
			}
			requireOutboundTagErr(t, secondA, "outbound tag", "already in use")
			if _, ok := outboundTagFindOutbound(db, tagA); ok {
				t.Errorf("rejected outbound new inserted %q", tagA)
			}
			requireOutboundTagDelta(t, beforeA, outboundTagSnapshot(t, db), map[string]int64{"endpoints": 1}, "direct endpoint first vs outbound new")

			tagB := "race-single-new-b"
			beforeB := outboundTagSnapshot(t, db)
			holderB, secondB := runOutboundTagBarrierPG(t, db, "outbounds", "create",
				func() outboundTagResult { return outboundTagDirectOutbound(db, "new", outboundTagSocksJSON(0, tagB)) },
				func() outboundTagResult {
					return outboundTagDirectEndpoint(db, "new", outboundTagEndpointJSON(0, tagB))
				})
			if !holderB.ok {
				t.Errorf("outbound direct holder failed: %s", holderB)
			}
			requireOutboundTagErr(t, secondB, "endpoint tag", "already in use")
			if _, ok := outboundTagFindEndpoint(db, tagB); ok {
				t.Errorf("rejected endpoint new inserted %q", tagB)
			}
			requireOutboundTagDelta(t, beforeB, outboundTagSnapshot(t, db), map[string]int64{"outbounds": 1}, "direct outbound first vs endpoint new")
		})

		t.Run("single_rename_pair_both_orders", func(t *testing.T) {
			prev := corePtr
			corePtr = core.NewCore()
			defer func() { corePtr = prev }()

			epA := outboundTagCreateEndpointFixture(t, db, "race-ren-ep-old-a")
			tagA := "race-ren-ep-new-a"
			beforeA := outboundTagSnapshot(t, db)
			holderA, secondA := runOutboundTagBarrierPG(t, db, "endpoints", "update",
				func() outboundTagResult {
					return outboundTagDirectEndpoint(db, "edit", outboundTagEndpointJSON(epA.Id, tagA))
				},
				func() outboundTagResult { return outboundTagDirectOutbound(db, "new", outboundTagSocksJSON(0, tagA)) })
			if !holderA.ok {
				t.Errorf("endpoint rename direct holder failed: %s", holderA)
			}
			requireOutboundTagErr(t, secondA, "outbound tag", "already in use")
			if _, ok := outboundTagFindOutbound(db, tagA); ok {
				t.Errorf("rejected outbound new inserted %q", tagA)
			}
			if _, ok := outboundTagFindEndpoint(db, tagA); !ok {
				t.Errorf("endpoint rename did not commit %q", tagA)
			}
			if _, ok := outboundTagFindEndpoint(db, epA.Tag); ok {
				t.Errorf("old endpoint tag %q still present after rename", epA.Tag)
			}
			requireOutboundTagDelta(t, beforeA, outboundTagSnapshot(t, db), map[string]int64{}, "endpoint rename first vs outbound new")

			outB := outboundTagCreateOutboundFixture(t, db, "race-ren-out-old-b")
			tagB := "race-ren-out-new-b"
			beforeB := outboundTagSnapshot(t, db)
			holderB, secondB := runOutboundTagBarrierPG(t, db, "outbounds", "update",
				func() outboundTagResult {
					return outboundTagDirectOutbound(db, "edit", outboundTagSocksJSON(outB.Id, tagB))
				},
				func() outboundTagResult {
					return outboundTagDirectEndpoint(db, "new", outboundTagEndpointJSON(0, tagB))
				})
			if !holderB.ok {
				t.Errorf("outbound rename direct holder failed: %s", holderB)
			}
			requireOutboundTagErr(t, secondB, "endpoint tag", "already in use")
			if _, ok := outboundTagFindEndpoint(db, tagB); ok {
				t.Errorf("rejected endpoint new inserted %q", tagB)
			}
			if _, ok := outboundTagFindOutbound(db, tagB); !ok {
				t.Errorf("outbound rename did not commit %q", tagB)
			}
			requireOutboundTagDelta(t, beforeB, outboundTagSnapshot(t, db), map[string]int64{}, "outbound rename first vs endpoint new")

			epC := outboundTagCreateEndpointFixture(t, db, "race-epren-old-c")
			tagC := "race-epren-new-c"
			beforeC := outboundTagSnapshot(t, db)
			holderC, secondC := runOutboundTagBarrierPG(t, db, "outbounds", "create",
				func() outboundTagResult { return outboundTagDirectOutbound(db, "new", outboundTagSocksJSON(0, tagC)) },
				func() outboundTagResult {
					return outboundTagDirectEndpoint(db, "edit", outboundTagEndpointJSON(epC.Id, tagC))
				})
			if !holderC.ok {
				t.Errorf("outbound new direct holder failed: %s", holderC)
			}
			requireOutboundTagErr(t, secondC, "endpoint tag", "already in use")
			if row, ok := outboundTagFindEndpoint(db, epC.Tag); !ok || row.Id != epC.Id {
				t.Errorf("rejected endpoint rename changed old endpoint: %+v ok=%v", row, ok)
			}
			requireOutboundTagDelta(t, beforeC, outboundTagSnapshot(t, db), map[string]int64{"outbounds": 1}, "outbound new first vs endpoint rename")
		})
	})
}

func TestOutboundImportTagCoordinationBarrierPG(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if os.Getenv("SUI_DB_TYPE") != config.DBPostgres {
			t.Skip("PostgreSQL-only deterministic barrier")
		}
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		inbound, db := setupBindingTest(t)
		applyImportCore = func() error { return nil }
		defer func() { applyImportCore = nil }()

		t.Run("import_first_blocks_endpoint_new", func(t *testing.T) {
			req := importTestRequest(inbound.Id, "203.0.2.11:1080:bar-user-one:bar-pw-one")
			req.Prefix = "BAR"
			tag := "out-BAR-001"
			before := outboundTagSnapshot(t, db)
			holderRes, secondRes := runOutboundTagBarrierPG(t, db, "outbounds", "create",
				func() outboundTagResult { return outboundTagImportCall(req, "race-import-key-a") },
				func() outboundTagResult { return outboundTagEndpointNew(tag) })
			if !holderRes.ok || holderRes.count != 1 {
				t.Errorf("import holder failed: %s", holderRes)
			}
			requireOutboundTagErr(t, secondRes, "endpoint tag", "already in use")
			if _, ok := outboundTagFindEndpoint(db, tag); ok {
				t.Errorf("rejected endpoint inserted conflicting endpoint %q", tag)
			}
			requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{
				"clients": 1, "outbounds": 1, "bindings": 1, "import_batches": 1, "changes": 1, "version": 1,
			}, "import first vs endpoint")
		})

		t.Run("batch_first_preserves_shared_idempotency_conflict", func(t *testing.T) {
			req := importTestRequest(inbound.Id, "203.0.2.13:1080:idem-user:idem-pw")
			req.Prefix = "IDM"
			batch := outboundBatchReq(outboundBatchSocks("out-IDM-001", "synthetic"))
			const key = "race-shared-idem-key"
			before := outboundTagSnapshot(t, db)
			holder, second := runOutboundTagBarrierPG(t, db, "outbounds", "create",
				func() outboundTagResult { return outboundTagBatchCall(batch, key) },
				func() outboundTagResult { return outboundTagImportCall(req, key) })
			if !holder.ok || second.ok || second.code != "IDEMPOTENCY_CONFLICT" {
				t.Errorf("shared idempotency key: batch=%s import=%s", holder, second)
			}
			requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{
				"outbounds": 1, "import_batches": 1, "changes": 1, "version": 1,
			}, "batch first vs import with same key")
		})

		t.Run("endpoint_first_blocks_import", func(t *testing.T) {
			req := importTestRequest(inbound.Id, "203.0.2.12:1080:baz-user-one:baz-pw-one")
			req.Prefix = "BAZ"
			tag := "out-BAZ-001"
			before := outboundTagSnapshot(t, db)
			holderRes, secondRes := runOutboundTagBarrierPG(t, db, "endpoints", "create",
				func() outboundTagResult { return outboundTagEndpointNew(tag) },
				func() outboundTagResult { return outboundTagImportCall(req, "race-import-key-b") })
			if !holderRes.ok {
				t.Errorf("endpoint holder failed: %s", holderRes)
			}
			if secondRes.ok || secondRes.code != "VALIDATION_FAILED" || secondRes.issues[0] != "ENDPOINT_TAG_CONFLICT" {
				t.Errorf("import rejection wrong: %s", secondRes)
			}
			if _, ok := outboundTagFindOutbound(db, tag); ok {
				t.Errorf("rejected import inserted outbound %q", tag)
			}
			requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{
				"endpoints": 1, "changes": 1, "version": 1,
			}, "endpoint first vs import")
		})
	})
}

func TestImportEndpointTagConflictAt101BothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		inbound, db := setupBindingTest(t)
		applyImportCore = func() error { return nil }
		defer func() { applyImportCore = nil }()

		lines := make([]string, 0, 102)
		for i := 0; i < 102; i++ {
			lines = append(lines, fmt.Sprintf("203.0.2.%d:1080:c01-user-%03d:c01-pw-%03d", 10+i, i, i))
		}
		req := importTestRequest(inbound.Id, lines...)
		req.Prefix = "C01"
		if _, ok := outboundTagFindOutbound(db, "out-C01-102"); ok {
			t.Fatal("fixture tag unexpectedly exists")
		}
		epTag := "out-C01-102"
		epOptions, _ := json.Marshal(map[string]any{
			"address": []string{"10.66.0.4/32"}, "private_key": "yAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk=",
		})
		if err := db.Create(&model.Endpoint{Type: "wireguard", Tag: epTag, Options: epOptions}).Error; err != nil {
			t.Fatal(err)
		}
		before := outboundTagSnapshot(t, db)
		dry := *req
		dry.DryRun = true
		dryRes, dryErr := (&ImportService{}).Import(&dry, "admin", "c01-dry-key", "panel.example")
		if dryErr != nil || dryRes == nil || dryRes.Valid {
			t.Fatalf("dryRun endpoint tag conflict not rejected: res=%+v err=%+v", dryRes, dryErr)
		}
		foundDry := false
		for _, issue := range dryRes.Errors {
			if issue.Index != nil && *issue.Index == 101 && issue.Code == "ENDPOINT_TAG_CONFLICT" {
				foundDry = true
			}
		}
		if !foundDry {
			t.Fatalf("dryRun missing ENDPOINT_TAG_CONFLICT at 101: %+v", dryRes.Errors)
		}
		res, ierr := (&ImportService{}).Import(req, "admin", "c01-real-key", "panel.example")
		if res != nil || ierr == nil || ierr.Code != "VALIDATION_FAILED" {
			t.Fatalf("import endpoint tag conflict wrong: res=%+v err=%+v", res, ierr)
		}
		foundReal := false
		for _, issue := range ierr.Errors {
			if issue.Index != nil && *issue.Index == 101 && issue.Code == "ENDPOINT_TAG_CONFLICT" {
				foundReal = true
			}
		}
		if !foundReal {
			t.Fatalf("import missing ENDPOINT_TAG_CONFLICT at 101: %+v", ierr.Errors)
		}
		requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{}, "import endpoint conflict at 101")
	})
}

func TestOutboundTagSteadyStateBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		db := clientPageSetup(t)

		t.Run("endpoint_new_then_outbound_new_rejects", func(t *testing.T) {
			tag := "steady-ep-first-new"
			_ = outboundTagCreateEndpointFixture(t, db, tag)
			before := outboundTagSnapshot(t, db)
			res := outboundTagOutboundNew(tag)
			requireOutboundTagErr(t, res, "outbound tag", "already in use")
			requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{}, "endpoint first steady")
		})

		t.Run("outbound_new_then_endpoint_new_rejects", func(t *testing.T) {
			tag := "steady-out-first-new"
			_ = outboundTagCreateOutboundFixture(t, db, tag)
			before := outboundTagSnapshot(t, db)
			res := outboundTagEndpointNew(tag)
			requireOutboundTagErr(t, res, "endpoint tag", "already in use")
			requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{}, "outbound first steady")
		})

		t.Run("outbound_rename_to_endpoint_tag_rejects", func(t *testing.T) {
			epTag := "steady-ep-target-rename"
			_ = outboundTagCreateEndpointFixture(t, db, epTag)
			base := outboundTagCreateOutboundFixture(t, db, "steady-out-rename-base")
			before := outboundTagSnapshot(t, db)
			res := outboundTagOutboundEdit(base.Id, epTag)
			requireOutboundTagErr(t, res, "outbound tag", "already in use")
			row, ok := outboundTagFindOutbound(db, base.Tag)
			if !ok || row.Id != base.Id || !strings.Contains(string(row.Options), "198.51.100.20") {
				t.Errorf("rejected outbound rename changed row: %+v ok=%v", row, ok)
			}
			requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{}, "outbound rename steady")
		})

		t.Run("endpoint_rename_to_outbound_tag_rejects", func(t *testing.T) {
			outTag := "steady-out-target-rename"
			_ = outboundTagCreateOutboundFixture(t, db, outTag)
			ep := outboundTagCreateEndpointFixture(t, db, "steady-ep-rename-base")
			before := outboundTagSnapshot(t, db)
			res := outboundTagEndpointEdit(ep.Id, outTag)
			requireOutboundTagErr(t, res, "endpoint tag", "already in use")
			row, ok := outboundTagFindEndpoint(db, ep.Tag)
			if !ok || row.Id != ep.Id {
				t.Errorf("rejected endpoint rename changed row: %+v ok=%v", row, ok)
			}
			requireOutboundTagDelta(t, before, outboundTagSnapshot(t, db), map[string]int64{}, "endpoint rename steady")
		})

		t.Run("historical_conflict_remains_repairable_and_delete_compatible", func(t *testing.T) {
			tag := "steady-historical-dup"
			epOptions, _ := json.Marshal(map[string]any{
				"address": []string{"10.66.0.5/32"}, "private_key": "yAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk=",
			})
			outRow := &model.Outbound{Type: "socks", Tag: tag, Options: json.RawMessage(`{"server":"198.51.100.21","server_port":1080}`)}
			epRow := &model.Endpoint{Type: "wireguard", Tag: tag, Options: epOptions}
			if err := db.Create(outRow).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(epRow).Error; err != nil {
				t.Fatal(err)
			}
			// Same-tag edits remain possible on legacy duplicates.
			if res := outboundTagOutboundEdit(outRow.Id, tag); !res.ok {
				t.Errorf("historical duplicate outbound same-tag edit failed: %s", res)
			}
			if res := outboundTagEndpointEdit(epRow.Id, tag); !res.ok {
				t.Errorf("historical duplicate endpoint same-tag edit failed: %s", res)
			}
			// Renaming one side away frees the tag for the other side's repair.
			fixedEpTag := "steady-historical-ep-fixed"
			if res := outboundTagEndpointEdit(epRow.Id, fixedEpTag); !res.ok {
				t.Errorf("historical duplicate endpoint rename away failed: %s", res)
			}
			fixedOutTag := "steady-historical-out-fixed"
			if res := outboundTagOutboundEdit(outRow.Id, fixedOutTag); !res.ok {
				t.Errorf("historical duplicate outbound rename away failed: %s", res)
			}
			if res := outboundTagEndpointNew(tag); !res.ok {
				t.Errorf("freed historical tag could not be reused: %s", res)
			}
			// Deletes keep their existing behaviour.
			if res := outboundTagConfigSave("endpoints", "del", json.RawMessage(`"`+fixedEpTag+`"`)); !res.ok {
				t.Errorf("endpoint delete failed: %s", res)
			}
			if res := outboundTagOutboundNew(fixedEpTag); !res.ok {
				t.Errorf("tag freed by endpoint delete could not be reused: %s", res)
			}
			if res := outboundTagConfigSave("outbounds", "del", json.RawMessage(`"`+fixedOutTag+`"`)); !res.ok {
				t.Errorf("outbound delete failed: %s", res)
			}
			if _, ok := outboundTagFindOutbound(db, fixedOutTag); ok {
				t.Errorf("deleted outbound %q remains", fixedOutTag)
			}
		})
	})
}

func TestOutboundTagLockOrderAndIndependencePG(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if os.Getenv("SUI_DB_TYPE") != config.DBPostgres {
			t.Skip("PostgreSQL-only advisory lock test")
		}
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		inbound, db := setupBindingTest(t)
		applyImportCore = func() error { return nil }
		defer func() { applyImportCore = nil }()

		// While the outbound tag lock is held, unrelated client-name writes
		// must not block and the holder must not own the client-name lock.
		txTag := db.Begin()
		if txTag.Error != nil {
			t.Fatal(txTag.Error)
		}
		if err := txTag.Exec("SELECT pg_advisory_xact_lock(?)", outboundTagWriteLockKey).Error; err != nil {
			_ = txTag.Rollback().Error
			t.Fatal(err)
		}
		var tagHolderPID int
		if err := txTag.Raw("SELECT pg_backend_pid()").Scan(&tagHolderPID).Error; err != nil {
			_ = txTag.Rollback().Error
			t.Fatal(err)
		}
		var nameLocks, tagLocks int64
		db.Raw(`SELECT count(*) FROM pg_locks WHERE pid = ? AND locktype = 'advisory' AND granted AND objsubid = 1 AND ((classid::bigint << 32) | objid::bigint) = ?`, tagHolderPID, clientNameWriteLockKey).Scan(&nameLocks)
		db.Raw(`SELECT count(*) FROM pg_locks WHERE pid = ? AND locktype = 'advisory' AND granted AND objsubid = 1 AND ((classid::bigint << 32) | objid::bigint) = ?`, tagHolderPID, outboundTagWriteLockKey).Scan(&tagLocks)
		if tagLocks != 1 || nameLocks != 0 {
			t.Errorf("tag lock holder owns tag_locks=%d name_locks=%d, want 1/0", tagLocks, nameLocks)
		}
		clientPayload, err := coordClientPayload(0, "tag-lock-independent-client")
		if err != nil {
			_ = txTag.Rollback().Error
			t.Fatal(err)
		}
		clientDone := make(chan error, 1)
		go func() {
			_, err := (&ConfigService{}).Save("clients", "new", clientPayload, "", "admin", "panel.example")
			clientDone <- err
		}()
		select {
		case err := <-clientDone:
			if err != nil {
				t.Errorf("unrelated client create failed while tag lock held: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("unrelated client create blocked while only the outbound tag lock was held")
		}
		if err := txTag.Rollback().Error; err != nil {
			t.Fatal(err)
		}

		seed, seedErr := (&ImportService{}).Import(importTestRequest(inbound.Id, "203.0.2.61:1080:ord-user:ord-pw"), "admin", "ord-seed-key", "panel.example")
		if seedErr != nil || seed == nil || len(seed.Items) != 1 {
			t.Fatalf("bound outbound seed import failed: %+v %+v", seed, seedErr)
		}
		targetTag := seed.Items[0].OutboundTag
		var target model.Outbound
		if err := db.Where("tag = ?", targetTag).First(&target).Error; err != nil {
			t.Fatal(err)
		}

		txTag2 := db.Begin()
		if err := txTag2.Exec("SELECT pg_advisory_xact_lock(?)", outboundTagWriteLockKey).Error; err != nil {
			_ = txTag2.Rollback().Error
			t.Fatal(err)
		}
		var txTagPID int
		if err := txTag2.Raw("SELECT pg_backend_pid()").Scan(&txTagPID).Error; err != nil {
			_ = txTag2.Rollback().Error
			t.Fatal(err)
		}
		txRow := db.Begin()
		if err := txRow.Raw("SELECT id FROM outbounds WHERE id = ? FOR UPDATE", target.Id).Scan(&struct{ Id uint }{}).Error; err != nil {
			_ = txRow.Rollback().Error
			_ = txTag2.Rollback().Error
			t.Fatal(err)
		}
		var txRowPID int
		if err := txRow.Raw("SELECT pg_backend_pid()").Scan(&txRowPID).Error; err != nil {
			_ = txRow.Rollback().Error
			_ = txTag2.Rollback().Error
			t.Fatal(err)
		}
		txRoute := db.Begin()
		if err := txRoute.Exec("SELECT pg_advisory_xact_lock(1414089025, 6)").Error; err != nil {
			_ = txRoute.Rollback().Error
			_ = txRow.Rollback().Error
			_ = txTag2.Rollback().Error
			t.Fatal(err)
		}
		var txRoutePID int
		if err := txRoute.Raw("SELECT pg_backend_pid()").Scan(&txRoutePID).Error; err != nil {
			_ = txRoute.Rollback().Error
			_ = txRow.Rollback().Error
			_ = txTag2.Rollback().Error
			t.Fatal(err)
		}
		editPayload := outboundTagSocksJSON(target.Id, target.Tag)
		editDone := make(chan error, 1)
		go func() {
			_, err := (&ConfigService{}).Save("outbounds", "edit", editPayload, "", "admin", "panel.example")
			editDone <- err
		}()

		waiters := outboundLockWaitBlockedBy(t, txTagPID, 1, 10*time.Second)
		if len(waiters) != 1 || waiters[0].waitEvt != "advisory" || !strings.Contains(waiters[0].query, "pg_advisory_xact_lock") || strings.Contains(strings.ToUpper(waiters[0].query), "FOR UPDATE") {
			t.Fatalf("bound outbound edit did not wait first on outbound tag advisory lock: %+v", waiters)
		}
		if err := txTag2.Rollback().Error; err != nil {
			t.Fatal(err)
		}
		waiters = outboundLockWaitBlockedBy(t, txRowPID, 1, 10*time.Second)
		if len(waiters) != 1 || waiters[0].waitEvt != "transactionid" {
			t.Fatalf("bound outbound edit did not wait next on ordered outbound row lock: %+v", waiters)
		}
		assertOutboundRowLockQuery(t, waiters[0].query)
		if err := txRow.Rollback().Error; err != nil {
			t.Fatal(err)
		}
		waiters = outboundLockWaitBlockedBy(t, txRoutePID, 1, 10*time.Second)
		if len(waiters) != 1 || waiters[0].waitEvt != "advisory" || !strings.Contains(waiters[0].query, "pg_advisory_xact_lock_shared(1414089025, 6)") {
			t.Fatalf("bound outbound edit did not wait next on shared route lock: %+v", waiters)
		}
		if err := txRoute.Rollback().Error; err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-editDone:
			if err != nil {
				t.Fatalf("bound outbound edit failed after lock release: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("timed out waiting for bound outbound edit after lock releases")
		}
		var updated model.Outbound
		if err := db.Where("id = ?", target.Id).First(&updated).Error; err != nil {
			t.Fatal(err)
		}
		if updated.Tag != target.Tag {
			t.Fatalf("bound outbound edit changed tag: %q -> %q", target.Tag, updated.Tag)
		}
	})
}

func TestOutboundTagExtraQueriesBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		db := clientPageSetup(t)
		rec := &clientPageSQLLogger{}
		prevLogger := db.Logger
		db.Logger = rec
		defer func() { db.Logger = prevLogger }()

		measure := func(label string, fn func() outboundTagResult) {
			rec.reset()
			res := fn()
			t.Logf("OUTBOUND_TAG_SQL backend=%s op=%s queries=%d ok=%v", db.Dialector.Name(), label, rec.count(), res.ok)
			if rec.count() > 40 {
				t.Errorf("%s ran unexpectedly many queries: %d", label, rec.count())
			}
		}

		epTag := "budget-endpoint-a"
		measure("endpoint_new", func() outboundTagResult { return outboundTagEndpointNew(epTag) })
		_ = outboundTagCreateOutboundFixture(t, db, "budget-out-conflict")
		measure("endpoint_new_conflict_outbound", func() outboundTagResult {
			return outboundTagEndpointNew("budget-out-conflict")
		})
		measure("outbound_new_conflict_endpoint", func() outboundTagResult {
			return outboundTagOutboundNew(epTag)
		})
		base := outboundTagCreateOutboundFixture(t, db, "budget-out-base")
		measure("outbound_rename_conflict_endpoint", func() outboundTagResult {
			return outboundTagOutboundEdit(base.Id, epTag)
		})
		measure("outbound_edit_same_tag", func() outboundTagResult {
			return outboundTagOutboundEdit(base.Id, base.Tag)
		})
		measure("endpoint_edit_same_tag", func() outboundTagResult {
			ep, ok := outboundTagFindEndpoint(db, epTag)
			if !ok {
				t.Fatalf("endpoint fixture %q missing", epTag)
			}
			return outboundTagEndpointEdit(ep.Id, epTag)
		})
	})
}
