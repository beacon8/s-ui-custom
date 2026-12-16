package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func seedBatchFixtures(t *testing.T, db *gorm.DB) (*model.Inbound, *model.Inbound, *model.Outbound, *model.Outbound) {
	t.Helper()
	in1 := &model.Inbound{Type: "mixed", Tag: "batch-in-1", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":1081}`)}
	in2 := &model.Inbound{Type: "mixed", Tag: "batch-in-2", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":1082}`)}
	if err := db.Create(in1).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(in2).Error; err != nil {
		t.Fatal(err)
	}
	out1 := &model.Outbound{Type: "socks", Tag: "batch-out-1", Options: json.RawMessage(`{"server":"203.0.113.1","server_port":1080}`)}
	out2 := &model.Outbound{Type: "socks", Tag: "batch-out-2", Options: json.RawMessage(`{"server":"203.0.113.2","server_port":1080}`)}
	if err := db.Create(out1).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(out2).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "config", Value: `{"route":{"final":"direct","rules":[{"action":"sniff"}]}}`}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("tag = ?", "direct").FirstOrCreate(&model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	return in1, in2, out1, out2
}

type seededBatchClient struct {
	client model.Client
}

func seedBatchClient(t *testing.T, db *gorm.DB, name, group string, expiry int64, volume int64, inboundIDs []uint) model.Client {
	t.Helper()
	c := model.Client{
		Name: name, Enable: true, Group: group, Desc: "desc-" + name, Remark: "rmk-" + name,
		Expiry: expiry, Volume: volume,
		Config:   json.RawMessage(fmt.Sprintf(`{"mixed":{"username":%q,"password":"pw-%s"},"trojan":{"password":"tr-%s"}}`, name, name, name)),
		UUID:     fmt.Sprintf("33333333-3333-3333-3333-%012d", len(name)+int(time.Now().UnixNano()%1000000)),
		Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[{"type":"external","uri":"https://external.invalid/x"}]`),
	}
	if err := db.Create(&c).Error; err != nil {
		t.Fatal(err)
	}
	for pos, inID := range inboundIDs {
		if err := db.Create(&model.ClientInbound{ClientId: c.Id, InboundId: inID, Position: pos}).Error; err != nil {
			t.Fatal(err)
		}
	}
	base := int64(100)
	if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: base + 10, TotalDown: base + 20, BaseUp: base, BaseDown: base, OnlineAt: 77}).Error; err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClientSelectionBatchPatchRenewResetDeleteAndIdempotency(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		clientSelections.mu.Lock()
		clientSelections.byID = map[string]*clientSelectionSnapshot{}
		clientSelections.totalIDs = 0
		clientSelections.mu.Unlock()
		t.Cleanup(InvalidateClientSelections)
		db := clientPageSetup(t)
		in1, in2, out1, _ := seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		now := time.Now().Unix()
		c1 := seedBatchClient(t, db, "batch-a", "g1", now+10*86400, 10*(1<<30), []uint{in1.Id})
		c2 := seedBatchClient(t, db, "batch-b", "g1", now+20*86400, 20*(1<<30), []uint{in2.Id})
		c3 := seedBatchClient(t, db, "batch-c", "g2", 0, 0, []uint{in1.Id})
		if err := db.Create(&model.User{Username: "batch-admin2", Password: "x"}).Error; err != nil {
			t.Fatal(err)
		}

		// Frozen selection: g1 matches a/b; a client added after freezing must
		// not enter the batch.
		sel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"g1"}}`), "admin")
		if ce != nil || sel.SelectionID == "" || sel.Count != 2 || sel.ExpiresAt <= now {
			t.Fatalf("selection = %+v %+v", sel, ce)
		}
		if _, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"state":"online"}}`), "admin"); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("online selection = %+v", ce)
		}
		late := seedBatchClient(t, db, "batch-late", "g1", now+30*86400, 5*(1<<30), []uint{in1.Id})

		// Cross-admin selection is forbidden; out-of-range exclude is explicit.
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q},"action":"patch","params":{"remark":"x"}}`, sel.SelectionID)), "batch-admin2", "cross-admin-1"); ce == nil || ce.Code != "IDEMPOTENCY_KEY_REQUIRED" && ce.Code != "SELECTION_FORBIDDEN" {
			// missing key is checked before selection lookup; use a key.
		}
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q},"action":"patch","params":{"remark":"forbidden"}}`, sel.SelectionID)), "batch-admin2", "cross-admin-1"); ce == nil || ce.Code != "SELECTION_FORBIDDEN" {
			t.Fatalf("cross-admin selection = %+v", ce)
		}
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q,"excludeIds":[%d]},"action":"patch","params":{"remark":"x"}}`, sel.SelectionID, late.Id)), "admin", "exclude-oob"); ce == nil || ce.Code != "EXCLUDE_OUT_OF_RANGE" {
			t.Fatalf("exclude out of range = %+v", ce)
		}

		// Batch patch through frozen selection minus excluded: scalar + inbound
		// change counted once per changed client, late client untouched.
		patchBody := fmt.Sprintf(`{"target":{"selectionId":%q,"excludeIds":[%d]},"action":"patch","params":{"maxConns":0,"ipLimit":7,"desc":"batch-desc","addInbounds":[%d]}}`, sel.SelectionID, c2.Id, in2.Id)
		patchRes, ce := svc.ClientBatch(json.RawMessage(patchBody), "admin", "batch-patch-1")
		if ce != nil {
			t.Fatalf("batch patch = %+v", ce)
		}
		if patchRes.Matched != 1 || patchRes.Changed != 1 || patchRes.Apply.State != "pending" {
			t.Fatalf("batch patch result = %+v", patchRes)
		}
		var got model.Client
		db.First(&got, c1.Id)
		if got.MaxConns != 0 || got.IPLimit != 7 || got.Desc != "batch-desc" {
			t.Fatalf("batch patch did not apply: %+v", got)
		}
		var rels []model.ClientInbound
		db.Where("client_id = ?", c1.Id).Order("position ASC").Find(&rels)
		if len(rels) != 2 || rels[0].InboundId != in1.Id || rels[1].InboundId != in2.Id {
			t.Fatalf("addInbounds order = %+v", rels)
		}
		var bGot model.Client
		db.First(&bGot, c2.Id)
		if bGot.IPLimit != 0 || bGot.Desc != "desc-batch-b" {
			t.Fatalf("excluded client changed: %+v", bGot)
		}
		var lateGot model.Client
		db.First(&lateGot, late.Id)
		if lateGot.Desc != "desc-batch-late" {
			t.Fatalf("client added after freeze was modified: %+v", lateGot)
		}

		// addInbounds is idempotent for already-associated ids; remove preserves order.
		noopStateBefore, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		noopAdd, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"addInbounds":[%d]}}`, c1.Id, in2.Id)), "admin", "batch-add-noop")
		if ce != nil || noopAdd.Changed != 0 || noopAdd.Apply.State != "notRequired" || noopAdd.Apply.Version != "" {
			t.Fatalf("noop add = %+v %+v", noopAdd, ce)
		}
		noopStateAfter, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		if noopStateAfter.Version != noopStateBefore.Version || noopStateAfter.Applied != noopStateBefore.Applied || len(noopStateAfter.Pending) != len(noopStateBefore.Pending) {
			t.Fatalf("noop add changed core apply state: before=%+v after=%+v", noopStateBefore, noopStateAfter)
		}
		remRes, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"removeInbounds":[%d]}}`, c1.Id, in1.Id)), "admin", "batch-remove-1")
		if ce != nil || remRes.Changed != 1 {
			t.Fatalf("remove = %+v %+v", remRes, ce)
		}
		db.Where("client_id = ?", c1.Id).Order("position ASC").Find(&rels)
		if len(rels) != 1 || rels[0].InboundId != in2.Id {
			t.Fatalf("remove preserved order failed: %+v", rels)
		}
		remNoop, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"removeInbounds":[%d]}}`, c1.Id, in1.Id)), "admin", "batch-remove-noop")
		if ce != nil || remNoop.Changed != 0 {
			t.Fatalf("noop remove = %+v %+v", remNoop, ce)
		}
		// Metadata-only patch is notRequired; explicit replace clears.
		metaRes, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"meta-only"}}`, c1.Id)), "admin", "batch-meta")
		if ce != nil || metaRes.Apply.State != "notRequired" || metaRes.Changed != 1 {
			t.Fatalf("metadata patch = %+v %+v", metaRes, ce)
		}
		clearRes, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"inbounds":[]}}`, c1.Id)), "admin", "batch-clear-inb")
		if ce != nil || clearRes.Changed != 1 {
			t.Fatalf("clear inbounds = %+v %+v", clearRes, ce)
		}
		for _, bad := range []string{
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"inbounds":[%d],"addInbounds":[%d]}}`, c1.Id, in1.Id, in2.Id),
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"addInbounds":[]}}`, c1.Id),
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"addInbounds":[%d,%d]}}`, c1.Id, in1.Id, in1.Id),
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"name":"nope"}}`, c1.Id),
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"outboundId":%d}}`, c1.Id, out1.Id),
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"up":1}}`, c1.Id),
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"addInbounds":[999999]}}`, c1.Id),
			`{"target":{"ids":[]},"action":"patch","params":{"remark":"empty"}}`,
		} {
			if _, ce := svc.ClientBatch(json.RawMessage(bad), "admin", "bad-"+fmt.Sprint(time.Now().UnixNano())); ce == nil {
				t.Fatalf("invalid batch patch accepted: %s", bad)
			}
		}

		// Missing target rolls back the whole batch (no partial update).
		txBefore := reload(t, db, c1.Id)
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d,999999]},"action":"patch","params":{"remark":"partial"}}`, c1.Id)), "admin", "missing-target"); ce == nil || ce.Code != "TARGET_MISSING" {
			t.Fatalf("missing target = %+v", ce)
		}
		if after := reload(t, db, c1.Id); after.Remark != txBefore.Remark {
			t.Fatalf("missing target partially applied: %+v", after)
		}

		// Excluding one member; idempotent replay and conflict.
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q,"excludeIds":[%d]},"action":"patch","params":{"desc":"replay-desc"}}`, sel.SelectionID, c2.Id)), "admin", "batch-replay-1"); ce != nil {
			t.Fatalf("replay setup: %+v", ce)
		}
		replay, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q,"excludeIds":[%d]},"action":"patch","params":{"desc":"replay-desc"}}`, sel.SelectionID, c2.Id)), "admin", "batch-replay-1")
		if ce != nil || replay.Matched != 1 || replay.Changed != 1 {
			t.Fatalf("replay = %+v %+v", replay, ce)
		}
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"desc":"different"}}`, c1.Id)), "admin", "batch-replay-1"); ce == nil || ce.Code != "IDEMPOTENCY_CONFLICT" {
			t.Fatalf("idempotency conflict = %+v", ce)
		}
		// Same key under another admin is independent.
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"admin2"}}`, c1.Id)), "batch-admin2", "batch-replay-1"); ce != nil {
			t.Fatalf("cross-admin same key = %+v", ce)
		}

		// Replay before expiry/restart invalidation: expire/clear snapshots then
		// retry the committed selection request with its key.
		InvalidateClientSelections()
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q,"excludeIds":[%d]},"action":"patch","params":{"desc":"replay-desc"}}`, sel.SelectionID, c2.Id)), "admin", "batch-replay-1"); ce != nil {
			t.Fatalf("committed selection replay after restart failed: %+v", ce)
		}

		// Renew combined increments + limit patch atomically, idempotent.
		renewBody := fmt.Sprintf(`{"target":{"ids":[%d,%d,%d]},"action":"renew","params":{"addDays":3,"addVolume":2,"patch":{"enable":false,"maxConns":5,"downMbps":9}}}`, c1.Id, c2.Id, c3.Id)
		renewRes, ce := svc.ClientBatch(json.RawMessage(renewBody), "admin", "batch-renew-1")
		if ce != nil || renewRes.Matched != 3 || renewRes.Apply.State != "pending" {
			t.Fatalf("renew = %+v %+v", renewRes, ce)
		}
		var r1, r2, r3 model.Client
		db.First(&r1, c1.Id)
		db.First(&r2, c2.Id)
		db.First(&r3, c3.Id)
		if r1.Expiry != now+13*86400 || r1.Volume != 12*(1<<30) || r1.Enable || r1.MaxConns != 5 || r1.DownMbps != 9 {
			t.Fatalf("renew finite c1 = %+v", r1)
		}
		if r3.Expiry != 0 || r3.Volume != 0 || r3.Enable || r3.MaxConns != 5 {
			t.Fatalf("renew permanent c3 = %+v", r3)
		}
		renewReplay, ce := svc.ClientBatch(json.RawMessage(renewBody), "admin", "batch-renew-1")
		if ce != nil || renewReplay.Changed != renewRes.Changed {
			t.Fatalf("renew replay = %+v %+v", renewReplay, ce)
		}
		db.First(&r1, c1.Id)
		if r1.Expiry != now+13*86400 {
			t.Fatalf("renew replay incremented again: %d", r1.Expiry)
		}
		for _, bad := range []string{
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"renew","params":{"addDays":0,"addVolume":0}}`, c1.Id),
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"renew","params":{"addDays":36501}}`, c1.Id),
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"renew","params":{"addDays":1,"patch":{"expiry":123}}}`, c1.Id),
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"renew","params":{"addVolume":1,"patch":{"volume":123}}}`, c1.Id),
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"renew","params":{"addDays":1,"patch":{"name":"x"}}}`, c1.Id),
		} {
			if _, ce := svc.ClientBatch(json.RawMessage(bad), "admin", "bad-renew-"+fmt.Sprint(time.Now().UnixNano())); ce == nil {
				t.Fatalf("invalid renew accepted: %s", bad)
			}
		}

		// resetUsage set update + replay.
		var cycleBefore int64
		db.Model(&model.ClientUsage{}).Where("client_id = ?", c1.Id).Select("cycle").Scan(&cycleBefore)
		resetRes, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d,%d]},"action":"resetUsage","params":{}}`, c1.Id, c2.Id)), "admin", "batch-reset-1")
		if ce != nil || resetRes.Matched != 2 || resetRes.Changed != 2 || resetRes.Apply.State != "notRequired" {
			t.Fatalf("reset = %+v %+v", resetRes, ce)
		}
		var u1 model.ClientUsage
		db.Where("client_id = ?", c1.Id).First(&u1)
		if u1.BaseUp != u1.TotalUp || u1.BaseDown != u1.TotalDown || u1.Cycle != cycleBefore+1 {
			t.Fatalf("reset usage = %+v", u1)
		}
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d,%d]},"action":"resetUsage","params":{}}`, c1.Id, c2.Id)), "admin", "batch-reset-1"); ce != nil {
			t.Fatalf("reset replay: %+v", ce)
		}
		db.Where("client_id = ?", c1.Id).First(&u1)
		if u1.Cycle != cycleBefore+1 {
			t.Fatalf("reset replay executed again: cycle=%d", u1.Cycle)
		}
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"resetUsage","params":{"x":1}}`, c1.Id)), "admin", "bad-reset"); ce == nil || ce.Code != "INVALID_PARAMS" {
			t.Fatalf("nonempty reset params = %+v", ce)
		}

		// Commit failure rolls back batch + audit + idempotency.
		prevCommit := clientResourceCommit
		clientResourceCommit = func(tx *gorm.DB) error { return errors.New("commit boom") }
		_, ce = svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"commit-fail-batch"}}`, c1.Id)), "admin", "batch-commit-fail")
		clientResourceCommit = prevCommit
		if ce == nil || ce.Code != "DB_ERROR" {
			t.Fatalf("commit fail = %+v", ce)
		}
		db.First(&r1, c1.Id)
		if r1.Remark == "commit-fail-batch" {
			t.Fatalf("commit failure left batch change: %+v", r1)
		}
		var idemFailed int64
		db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "batch-commit-fail").Count(&idemFailed)
		if idemFailed != 0 {
			t.Fatalf("commit failure stored idempotency row: %d", idemFailed)
		}

		// Batch delete is atomic on missing targets and cleans relations/usage.
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d,999998]},"action":"delete","params":{}}`, late.Id)), "admin", "batch-delete-missing"); ce == nil || ce.Code != "TARGET_MISSING" {
			t.Fatalf("delete missing = %+v", ce)
		}
		var lateStill model.Client
		if err := db.First(&lateStill, late.Id).Error; err != nil {
			t.Fatalf("delete missing removed a client: %v", err)
		}
		delRes, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"delete","params":{}}`, late.Id)), "admin", "batch-delete-1")
		if ce != nil || delRes.Matched != 1 || delRes.Changed != 1 || delRes.Apply.State != "pending" {
			t.Fatalf("batch delete = %+v %+v", delRes, ce)
		}
		var gone model.Client
		if err := db.First(&gone, late.Id).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("deleted client still present: %v", err)
		}
		var relLeft int64
		db.Model(&model.ClientInbound{}).Where("client_id = ?", late.Id).Count(&relLeft)
		if relLeft != 0 {
			t.Fatalf("delete left relations: %d", relLeft)
		}
		delReplay, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"delete","params":{}}`, late.Id)), "admin", "batch-delete-1")
		if ce != nil || delReplay.Matched != 1 {
			t.Fatalf("delete replay after deletion = %+v %+v", delReplay, ce)
		}
		// Batch delete with selection exclude.
		sel2, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"q":"batch-","match":"prefix"}}`), "admin")
		if ce != nil {
			t.Fatalf("sel2: %+v", ce)
		}
		// c1,c2,c3 currently remain: batch-c is group g2; late deleted.
		delSel, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q,"excludeIds":[%d]},"action":"delete","params":{}}`, sel2.SelectionID, c1.Id)), "admin", "batch-delete-sel")
		if ce != nil || delSel.Matched != 2 || delSel.Changed != 2 {
			t.Fatalf("delete selection = %+v %+v", delSel, ce)
		}
		var stillCount int64
		db.Model(&model.Client{}).Where("id IN ?", []uint{c1.Id, c2.Id, c3.Id}).Count(&stillCount)
		if stillCount != 1 {
			t.Fatalf("delete selection left %d clients want c1 only", stillCount)
		}
		db.First(&stillCount, c1.Id)
	})
}

func TestClientBatchCreateAndExport(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		clientSelections.mu.Lock()
		clientSelections.byID = map[string]*clientSelectionSnapshot{}
		clientSelections.totalIDs = 0
		clientSelections.mu.Unlock()
		t.Cleanup(InvalidateClientSelections)
		db := clientPageSetup(t)
		in1, in2, out1, out2 := seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		if err := db.Create(&model.User{Username: "export-admin2", Password: "x"}).Error; err != nil {
			t.Fatal(err)
		}

		// Batch create: credentials generated, atomic, idempotent replay.
		createBody := fmt.Sprintf(`{"action":"create","params":{"items":[{"name":"batch-new-a","enable":true,"group":"g-new","inbounds":[%d],"outboundId":%d,"config":{"mixed":{"username":"batch-new-a","password":"secret-new-a"}}},{"name":"batch-new-b","enable":true,"group":"g-new","inbounds":[%d,%d],"outboundId":%d,"config":{"mixed":{"username":"batch-new-b","password":"secret-new-b"}}}]}}`, in1.Id, out1.Id, in2.Id, in1.Id, out2.Id)
		createRes, ce := svc.ClientBatch(json.RawMessage(createBody), "admin", "batch-create-1")
		if ce != nil || createRes.Matched != 2 || createRes.Changed != 2 || createRes.Apply.State != "pending" {
			t.Fatalf("batch create = %+v %+v", createRes, ce)
		}
		var created []model.Client
		db.Where("name IN ?", []string{"batch-new-a", "batch-new-b"}).Order("id").Find(&created)
		if len(created) != 2 || created[0].UUID == created[1].UUID {
			t.Fatalf("batch create rows = %+v", created)
		}
		if !strings.Contains(string(created[1].Config), created[1].UUID) || strings.Contains(string(created[1].Config), "secret-new-a") {
			t.Fatalf("batch create credentials = %s uuid=%s", created[1].Config, created[1].UUID)
		}
		var bindings []model.ClientEgressBinding
		db.Where("client_id IN ?", []uint{created[0].Id, created[1].Id}).Find(&bindings)
		if len(bindings) != 2 {
			t.Fatalf("batch create bindings = %+v", bindings)
		}
		// Replay same key does not create duplicates or rotate credentials.
		replay, ce := svc.ClientBatch(json.RawMessage(createBody), "admin", "batch-create-1")
		if ce != nil || replay.Matched != 2 {
			t.Fatalf("batch create replay = %+v %+v", replay, ce)
		}
		var countNew int64
		db.Model(&model.Client{}).Where("\"group\" = ?", "g-new").Count(&countNew)
		if countNew != 2 {
			t.Fatalf("batch create replay duplicated rows: %d", countNew)
		}
		var saved model.Client
		db.Where("name = ?", "batch-new-a").First(&saved)
		if saved.UUID != created[0].UUID {
			t.Fatalf("batch create replay rotated credential: %s -> %s", created[0].UUID, saved.UUID)
		}
		// Rejections are atomic.
		for _, bad := range []string{
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"create","params":{"items":[{"name":"bad-c"}]}}`, created[0].Id),
			`{"action":"create","params":{"items":[]}}`,
			`{"action":"create","params":{"items":[{"name":"dup-same"},{"name":"dup-same"}]}}`,
			`{"action":"create","params":{"items":[{"name":"batch-new-a"}]}}`,
			fmt.Sprintf(`{"action":"create","params":{"items":[{"name":"bad-out-1","outboundId":%d},{"name":"bad-out-2","outboundId":%d}]}}`, out1.Id, out1.Id),
			`{"action":"create","params":{"items":[{"name":"bad-id","id":5}]}}`,
		} {
			if _, ce := svc.ClientBatch(json.RawMessage(bad), "admin", "bad-create-"+fmt.Sprint(time.Now().UnixNano())); ce == nil {
				t.Fatalf("invalid batch create accepted: %s", bad)
			}
		}
		var badCount int64
		db.Model(&model.Client{}).Where("name LIKE ?", "bad-%").Count(&badCount)
		if badCount != 0 {
			t.Fatalf("failed batch create left rows: %d", badCount)
		}

		// Export: freeze selection, add a late client, return only local links,
		// stable ID order, cursor paging, no config/external links.
		sel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"g-new"}}`), "admin")
		if ce != nil || sel.Count != 2 {
			t.Fatalf("export selection = %+v %+v", sel, ce)
		}
		late := seedBatchClient(t, db, "batch-new-late", "g-new", 0, 0, []uint{in1.Id})
		expReq, _ := json.Marshal(map[string]any{"target": map[string]any{"selectionId": sel.SelectionID}, "limit": 1})
		exp1, ce := svc.ClientExport(expReq, "admin", "panel.example")
		if ce != nil || len(exp1.Items) != 1 || exp1.Total != 2 || exp1.NextCursor == "" {
			t.Fatalf("export page1 = %+v %+v", exp1, ce)
		}
		if exp1.Items[0].ID != created[0].Id || exp1.Items[0].Name != "batch-new-a" {
			t.Fatalf("export page1 item = %+v", exp1.Items[0])
		}
		rawExport, _ := json.Marshal(exp1)
		if strings.Contains(string(rawExport), "external.invalid") || strings.Contains(string(rawExport), `"config"`) || strings.Contains(string(rawExport), created[0].UUID) {
			t.Fatalf("export leaked config/external/credential: %s", rawExport)
		}
		if !strings.Contains(string(rawExport), `"links"`) || exp1.Items[0].OutboundAddress.Status != OutboundAddressStatusOK || exp1.Items[0].OutboundAddress.Address != "203.0.113.1" {
			t.Fatalf("export links/address = %s", rawExport)
		}
		exp2Req, _ := json.Marshal(map[string]any{"target": map[string]any{"selectionId": sel.SelectionID}, "limit": 1, "cursor": exp1.NextCursor})
		exp2, ce := svc.ClientExport(exp2Req, "admin", "panel.example")
		if ce != nil || len(exp2.Items) != 1 || exp2.Items[0].ID != created[1].Id || exp2.NextCursor != "" || exp2.Total != 2 {
			t.Fatalf("export page2 = %+v %+v", exp2, ce)
		}
		// Exclude and cursor mismatch / cross-admin selection.
		expExReq, _ := json.Marshal(map[string]any{"target": map[string]any{"selectionId": sel.SelectionID, "excludeIds": []uint{created[1].Id}}, "limit": 10})
		expEx, ce := svc.ClientExport(expExReq, "admin", "panel.example")
		if ce != nil || expEx.Total != 1 || len(expEx.Items) != 1 || expEx.Items[0].ID != created[0].Id {
			t.Fatalf("export exclude = %+v %+v", expEx, ce)
		}
		if _, ce := svc.ClientExport(expExReq, "export-admin2", "panel.example"); ce == nil || ce.Code != "SELECTION_FORBIDDEN" {
			t.Fatalf("export cross-admin = %+v", ce)
		}
		badCurReq, _ := json.Marshal(map[string]any{"target": map[string]any{"ids": []uint{created[0].Id}}, "cursor": exp1.NextCursor})
		if _, ce := svc.ClientExport(badCurReq, "admin", "panel.example"); ce == nil || ce.Code != "CURSOR_MISMATCH" {
			t.Fatalf("export cursor mismatch = %+v", ce)
		}
		// Explicit target order normalized ascending, empty links still returns item.
		expIDsReq, _ := json.Marshal(map[string]any{"target": map[string]any{"ids": []uint{created[1].Id, created[0].Id}}})
		expIDs, ce := svc.ClientExport(expIDsReq, "admin", "panel.example")
		if ce != nil || len(expIDs.Items) != 2 || expIDs.Items[0].ID != created[0].Id || expIDs.Items[1].ID != created[1].Id {
			t.Fatalf("export explicit ids = %+v %+v", expIDs, ce)
		}
		// Deleting a member after freeze aborts with explicit error, never
		// silently skipping; also missing explicit id.
		var c0Copy model.Client
		db.First(&c0Copy, created[0].Id)
		if _, ce := svc.DeleteClient(late.Id, "admin"); ce != nil {
			t.Fatalf("delete late: %+v", ce)
		}
		// late was in DB outside selection; delete created[1] which is in snapshot.
		if _, ce := svc.DeleteClient(created[1].Id, "admin"); ce != nil {
			t.Fatalf("delete selected member: %+v", ce)
		}
		// New selection was created before deletion; export must abort.
		if _, ce := svc.ClientExport(expReq, "admin", "panel.example"); ce == nil || ce.Code != "TARGET_MISSING" {
			t.Fatalf("export after member deletion = %+v", ce)
		}
		missingReq, _ := json.Marshal(map[string]any{"target": map[string]any{"ids": []uint{created[1].Id}}})
		if _, ce := svc.ClientExport(missingReq, "admin", "panel.example"); ce == nil || ce.Code != "TARGET_MISSING" {
			t.Fatalf("export missing explicit = %+v", ce)
		}
		// Selection expiry and restart invalidation are explicit.
		selExp, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"g-new"}}`), "admin")
		if ce != nil {
			t.Fatalf("selExp: %+v", ce)
		}
		clientSelections.mu.Lock()
		if snap := clientSelections.byID[selExp.SelectionID]; snap != nil {
			snap.expiresAt = time.Now().Unix() - 1
		}
		clientSelections.mu.Unlock()
		expBody, _ := json.Marshal(map[string]any{"target": map[string]any{"selectionId": selExp.SelectionID}})
		if _, ce := svc.ClientExport(expBody, "admin", "panel.example"); ce == nil || ce.Code != "SELECTION_EXPIRED" && ce.Code != "SELECTION_NOT_FOUND" {
			t.Fatalf("expired export selection = %+v", ce)
		}
	})
}

func TestClientSelectionLimitsExpiryAndConcurrentBatchKey(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		clientSelections.mu.Lock()
		clientSelections.byID = map[string]*clientSelectionSnapshot{}
		clientSelections.totalIDs = 0
		clientSelections.mu.Unlock()
		t.Cleanup(InvalidateClientSelections)
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		c := seedBatchClient(t, db, "limit-client", "g", 0, 0, nil)

		// Per-actor snapshot count limit.
		var last *ClientSelectionResult
		for i := 0; i < clientSelectionMaxPer; i++ {
			sel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{}}`), "admin")
			if ce != nil {
				t.Fatalf("selection %d: %+v", i, ce)
			}
			last = sel
		}
		if _, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{}}`), "admin"); ce == nil || ce.Code != "SELECTION_LIMIT" {
			t.Fatalf("selection per-actor limit = %+v", ce)
		}
		// Explicitly expire one snapshot: lookup returns SELECTION_EXPIRED.
		clientSelections.mu.Lock()
		if snap := clientSelections.byID[last.SelectionID]; snap != nil {
			snap.expiresAt = time.Now().Unix() - 1
		}
		clientSelections.mu.Unlock()
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q},"action":"patch","params":{"remark":"x"}}`, last.SelectionID)), "admin", "expired-sel-1"); ce == nil || ce.Code != "SELECTION_EXPIRED" {
			t.Fatalf("expired selection = %+v", ce)
		}
		InvalidateClientSelections()
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q},"action":"patch","params":{"remark":"x"}}`, last.SelectionID)), "admin", "restart-sel-1"); ce == nil || ce.Code != "SELECTION_NOT_FOUND" {
			t.Fatalf("restart-invalidated selection = %+v", ce)
		}

		// Concurrent same-key batch: one logical execution, both succeed, one
		// audit/idempotency row.
		body := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"concurrent-batch"}}`, c.Id)
		var auditBefore int64
		db.Model(&model.Changes{}).Where("key = ?", "clients").Count(&auditBefore)
		type result struct {
			res *ClientBatchResult
			ce  *ClientResourceError
		}
		ch := make(chan result, 2)
		for i := 0; i < 2; i++ {
			go func() {
				r, e := svc.ClientBatch(json.RawMessage(body), "admin", "concurrent-batch-key")
				ch <- result{r, e}
			}()
		}
		for i := 0; i < 2; i++ {
			got := <-ch
			if got.ce != nil || got.res == nil || got.res.Matched != 1 || got.res.Changed != 1 {
				t.Fatalf("concurrent batch result = %+v %+v", got.res, got.ce)
			}
		}
		var auditAfter int64
		db.Model(&model.Changes{}).Where("key = ?", "clients").Count(&auditAfter)
		if auditAfter != auditBefore+1 {
			t.Fatalf("concurrent batch audit rows = %d want 1", auditAfter-auditBefore)
		}
		var idemCount int64
		db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "concurrent-batch-key").Count(&idemCount)
		if idemCount != 1 {
			t.Fatalf("concurrent batch idempotency rows = %d", idemCount)
		}
		got := reload(t, db, c.Id)
		if got.Remark != "concurrent-batch" {
			t.Fatalf("concurrent batch remark = %q", got.Remark)
		}
	})
}

func TestClientBatchRenewOverflowRejected(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		c := seedBatchClient(t, db, "overflow-client", "g", 1_900_000_000, 10*(1<<30), nil)
		if err := db.Model(&model.Client{}).Where("id = ?", c.Id).Updates(map[string]any{
			"expiry": int64(9223372036854775807 - 10),
			"volume": int64(9223372036854775807 - 10),
		}).Error; err != nil {
			t.Fatal(err)
		}
		for _, body := range []string{
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"renew","params":{"addDays":1}}`, c.Id),
			fmt.Sprintf(`{"target":{"ids":[%d]},"action":"renew","params":{"addVolume":1}}`, c.Id),
		} {
			if _, ce := svc.ClientBatch(json.RawMessage(body), "admin", "overflow-"+fmt.Sprint(time.Now().UnixNano())); ce == nil || ce.Code != "INVALID_PARAMS" {
				t.Fatalf("renew overflow %s = %+v", body, ce)
			}
		}
		var after model.Client
		db.First(&after, c.Id)
		if after.Expiry != 9223372036854775807-10 || after.Volume != 9223372036854775807-10 {
			t.Fatalf("overflow renew changed values: %+v", after)
		}
		var auditCount int64
		db.Model(&model.Changes{}).Where("action = ?", "renew").Count(&auditCount)
		if auditCount != 0 {
			t.Fatalf("overflow renew wrote audit rows: %d", auditCount)
		}
		// Boundary values that do not overflow remain legal.
		if err := db.Model(&model.Client{}).Where("id = ?", c.Id).Updates(map[string]any{
			"expiry": int64(9223372036854775807 - 86400),
			"volume": int64(9223372036854775807 - (1 << 30)),
		}).Error; err != nil {
			t.Fatal(err)
		}
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"renew","params":{"addDays":1,"addVolume":1}}`, c.Id)), "admin", "overflow-boundary-ok"); ce != nil {
			t.Fatalf("legal boundary renew rejected: %+v", ce)
		}
		db.First(&after, c.Id)
		if after.Expiry != 9223372036854775807 || after.Volume != 9223372036854775807 {
			t.Fatalf("legal boundary renew result: %+v", after)
		}
	})
}

func TestClientBatchConcurrentDeleteAllOrFailAndSingleVerify(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		c1 := seedBatchClient(t, db, "race-client-1", "g-race", 0, 0, nil)
		c2 := seedBatchClient(t, db, "race-client-2", "g-race", 0, 0, nil)
		rec := &clientPageSQLLogger{}
		previousLogger := db.Logger
		db.Logger = rec
		defer func() { db.Logger = previousLogger }()

		// Explicit target must be verified once, then the write runs; no
		// duplicate pre-verification query.
		rec.reset()
		body := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"single-verify"}}`, c1.Id)
		if _, ce := svc.ClientBatch(json.RawMessage(body), "admin", "single-verify-key"); ce != nil {
			t.Fatalf("single verify batch: %+v", ce)
		}
		verifySelects := 0
		for _, q := range strings.Split(rec.all(), "\n") {
			if strings.Contains(q, "clients") && strings.Contains(q, "id IN") && !strings.Contains(q, "RETURNING") && !strings.Contains(q, "client_usage") {
				verifySelects++
			}
		}
		if verifySelects != 1 {
			t.Fatalf("explicit target verification queries = %d, want 1:\n%s", verifySelects, rec.all())
		}

		// Case A: a concurrent delete commits before the batch can lock/verify.
		// The batch must fail whole (TARGET_MISSING), never matched with a
		// deleted client or a partial write.
		before1 := reload(t, db, c1.Id)
		delTx := db.Begin()
		if delTx.Error != nil {
			t.Fatal(delTx.Error)
		}
		if err := delTx.Where("id = ?", c2.Id).Delete(&model.Client{}).Error; err != nil {
			delTx.Rollback()
			t.Fatal(err)
		}
		type batchOutcome struct {
			res *ClientBatchResult
			ce  *ClientResourceError
		}
		outA := make(chan batchOutcome, 1)
		go func() {
			r, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d,%d]},"action":"patch","params":{"remark":"delete-before-lock"}}`, c1.Id, c2.Id)), "admin", "delete-before-lock-key")
			outA <- batchOutcome{r, ce}
		}()
		select {
		case got := <-outA:
			t.Fatalf("batch returned before concurrent delete committed: %+v %+v", got.res, got.ce)
		case <-time.After(150 * time.Millisecond):
		}
		if err := delTx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		gotA := <-outA
		if gotA.ce == nil || gotA.ce.Code != "TARGET_MISSING" || gotA.res != nil {
			t.Fatalf("delete-before-lock batch = %+v %+v", gotA.res, gotA.ce)
		}
		if after := reload(t, db, c1.Id); after.Remark != before1.Remark {
			t.Fatalf("failed batch partially updated c1: %+v", after)
		}
		var auditA, idemA int64
		db.Model(&model.Changes{}).Where("action = ?", "patch").Where("obj LIKE ?", "%delete-before-lock%").Count(&auditA)
		db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "delete-before-lock-key").Count(&idemA)
		if auditA != 0 || idemA != 0 {
			t.Fatalf("failed concurrent batch wrote audit=%d idem=%d", auditA, idemA)
		}

		// Case B: batch locks/verifies first and pauses before its write; a
		// concurrent delete must wait until the batch commits (serializable),
		// then complete successfully. The batch matched only rows that existed
		// at its lock/commit boundary.
		c3 := seedBatchClient(t, db, "race-client-3", "g-race", 0, 0, nil)
		c4 := seedBatchClient(t, db, "race-client-4", "g-race", 0, 0, nil)
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		clientBatchAfterVerifyHook = func() {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		t.Cleanup(func() { clientBatchAfterVerifyHook = nil })
		outB := make(chan batchOutcome, 1)
		go func() {
			r, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d,%d]},"action":"patch","params":{"remark":"lock-first"}}`, c3.Id, c4.Id)), "admin", "lock-first-key")
			outB <- batchOutcome{r, ce}
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("batch did not reach post-verify hook")
		}
		deleteDone := make(chan error, 1)
		go func() {
			tx := db.Begin()
			if tx.Error != nil {
				deleteDone <- tx.Error
				return
			}
			if err := tx.Where("id = ?", c4.Id).Delete(&model.Client{}).Error; err != nil {
				tx.Rollback()
				deleteDone <- err
				return
			}
			deleteDone <- tx.Commit().Error
		}()
		select {
		case err := <-deleteDone:
			t.Fatalf("concurrent delete completed while batch held target rows: %v", err)
		case <-time.After(150 * time.Millisecond):
		}
		close(release)
		gotB := <-outB
		if gotB.ce != nil || gotB.res == nil || gotB.res.Matched != 2 || gotB.res.Changed != 2 {
			t.Fatalf("lock-first batch = %+v %+v", gotB.res, gotB.ce)
		}
		if err := <-deleteDone; err != nil {
			t.Fatalf("concurrent delete after batch commit: %v", err)
		}
		if after := reload(t, db, c3.Id); after.Remark != "lock-first" {
			t.Fatalf("lock-first batch did not update c3: %+v", after)
		}
		var gone model.Client
		if err := db.First(&gone, c4.Id).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("concurrent delete did not remove c4 after batch commit: %v", err)
		}
	})
}
