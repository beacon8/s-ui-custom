package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func seedClientWriteFixtures(t *testing.T, db *gorm.DB) (*model.Inbound, *model.Outbound, *model.Outbound) {
	t.Helper()
	inbound := &model.Inbound{Type: "mixed", Tag: "write-in", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":1080}`)}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	managed := &model.Outbound{Type: "socks", Tag: "write-out-a", Options: json.RawMessage(`{"server":"198.51.100.31","server_port":1080}`)}
	if err := db.Create(managed).Error; err != nil {
		t.Fatal(err)
	}
	managed2 := &model.Outbound{Type: "socks", Tag: "write-out-b", Options: json.RawMessage(`{"server":"198.51.100.32","server_port":1080}`)}
	if err := db.Create(managed2).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("tag = ?", "direct").FirstOrCreate(&model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	config := `{"route":{"final":"direct","rules":[{"action":"sniff"},{"auth_user":["manual-only"],"action":"route","outbound":"manual-out"}]}}`
	if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "config", Value: config}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Outbound{Type: "socks", Tag: "manual-out", Options: json.RawMessage(`{"server":"198.51.100.33","server_port":1080}`)}).Error; err != nil {
		t.Fatal(err)
	}
	return inbound, managed, managed2
}

func TestClientSingleCreatePatchDeleteAndActions(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		inbound, managed, managed2 := seedClientWriteFixtures(t, db)
		svc := &ClientResourceService{}
		now := time.Now().Unix()

		createBody := fmt.Sprintf(`{"name":"  crud-user  ","enable":true,"desc":"d1","remark":"r1","group":"g1","volume":1000,"expiry":%d,"maxConns":2,"ipLimit":3,"upMbps":4,"downMbps":5,"inbounds":[%d],"config":{"mixed":{"username":"crud-user","password":"pw-secret-1"}},"links":[{"type":"local","uri":"local-secret"},{"type":"external","uri":"https://example.invalid/ext"}],"outboundId":%d}`, now+3600, inbound.Id, managed.Id)
		res, ce := svc.CreateClient(json.RawMessage(createBody), "admin")
		if ce != nil {
			t.Fatalf("create: %+v", ce)
		}
		if res.ID == 0 || res.Apply.State != "pending" {
			t.Fatalf("create result = %+v", res)
		}
		rawRes, _ := json.Marshal(res)
		for _, secret := range []string{"pw-secret-1", "local-secret", "example.invalid"} {
			if strings.Contains(string(rawRes), secret) {
				t.Fatalf("create response leaked %q: %s", secret, rawRes)
			}
		}
		var stored model.Client
		if err := db.First(&stored, res.ID).Error; err != nil {
			t.Fatal(err)
		}
		if stored.Name != "crud-user" || stored.Volume != 1000 || stored.MaxConns != 2 || stored.IPLimit != 3 || stored.UpMbps != 4 || stored.DownMbps != 5 {
			t.Fatalf("stored client = %+v", stored)
		}
		if stored.UUID == "" || strings.Contains(string(stored.Config), "local-secret") || strings.Contains(string(stored.Links), "local-secret") {
			t.Fatalf("credential/links wrong: uuid=%q config=%s links=%s", stored.UUID, stored.Config, stored.Links)
		}
		if !strings.Contains(string(stored.Config), `"mixed"`) || !strings.Contains(string(stored.Config), `"pw-secret-1"`) || !strings.Contains(string(stored.Config), stored.UUID) {
			t.Fatalf("config not normalized with unified credential: %s", stored.Config)
		}
		if !strings.Contains(string(stored.Links), "example.invalid") {
			t.Fatalf("external link dropped: %s", stored.Links)
		}
		var relCount int64
		db.Model(&model.ClientInbound{}).Where("client_id = ? AND inbound_id = ?", res.ID, inbound.Id).Count(&relCount)
		if relCount != 1 {
			t.Fatalf("inbound relation count = %d", relCount)
		}
		var bind model.ClientEgressBinding
		if err := db.Where("client_id = ?", res.ID).First(&bind).Error; err != nil || bind.OutboundId != managed.Id {
			t.Fatalf("binding = %+v err=%v", bind, err)
		}
		var usage model.ClientUsage
		if err := db.Where("client_id = ?", res.ID).First(&usage).Error; err != nil {
			t.Fatalf("usage row: %v", err)
		}
		var audit model.Changes
		if err := db.Where("key = ? AND action = ?", "clients", "create").Order("id desc").First(&audit).Error; err != nil {
			t.Fatal(err)
		}
		if audit.Actor != "admin" || strings.Contains(string(audit.Obj), "pw-secret-1") {
			t.Fatalf("audit = actor %q obj %s", audit.Actor, audit.Obj)
		}

		// Rejections leave no rows/audit.
		var directOut model.Outbound
		if err := db.Where("tag = ?", "direct").First(&directOut).Error; err != nil {
			t.Fatal(err)
		}
		var auditBefore int64
		db.Model(&model.Changes{}).Count(&auditBefore)
		badCreates := []struct {
			body string
			code string
		}{
			{`{"id": 999, "name":"bad-id"}`, "INVALID_FIELD"},
			{`{"name":"bad-null","desc":null}`, "NULL_NOT_ALLOWED"},
			{`{"name":"bad-unknown","futureField":1}`, "INVALID_FIELD"},
			{`{"name":"bad-server","up":10}`, "INVALID_FIELD"},
			{`{"name":"crud-user"}`, "NAME_CONFLICT"},
			{fmt.Sprintf(`{"name":"bad-inb","inbounds":[%d,%d]}`, inbound.Id, inbound.Id), "INVALID_INBOUNDS"},
			{`{"name":"bad-inb-2","inbounds":[999999]}`, "INVALID_INBOUNDS"},
			{fmt.Sprintf(`{"name":"bad-out-direct","outboundId":%d}`, directOut.Id), "OUTBOUND_NOT_EXCLUSIVE"},
			{`{"name":"bad-neg","maxConns":-1}`, "INVALID_FIELD"},
			{`{"name":"bad-zero-out","outboundId":0}`, "INVALID_FIELD"},
		}
		for _, tc := range badCreates {
			if _, ce := svc.CreateClient(json.RawMessage(tc.body), "admin"); ce == nil || ce.Code != tc.code {
				t.Fatalf("create %s => %+v, want code %s", tc.body, ce, tc.code)
			}
		}
		var auditAfter int64
		db.Model(&model.Changes{}).Count(&auditAfter)
		if auditAfter != auditBefore {
			t.Fatalf("failed creates wrote audit rows: %d -> %d", auditBefore, auditAfter)
		}

		// PATCH remark only: one logical write, metadata notRequired, everything
		// else (credentials, inbounds, links, binding, usage) preserved.
		oldUUID := stored.UUID
		oldConfig := string(stored.Config)
		oldLinks := string(stored.Links)
		patchRes, ce := svc.PatchClient(res.ID, json.RawMessage(`{"remark":"new remark"}`), "admin")
		if ce != nil {
			t.Fatalf("patch remark: %+v", ce)
		}
		if patchRes.ID != res.ID || patchRes.Apply.State != "notRequired" || patchRes.Changes["remark"] != "new remark" {
			t.Fatalf("patch result = %+v", patchRes)
		}
		// Explicit zero/empty clear semantics.
		zeroRes, ce := svc.PatchClient(res.ID, json.RawMessage(`{"maxConns":0,"ipLimit":0,"upMbps":0,"downMbps":0,"volume":0,"expiry":0,"desc":"","group":""}`), "admin")
		if ce != nil || zeroRes.Apply.State != "pending" {
			t.Fatalf("patch zeros = %+v %+v", zeroRes, ce)
		}
		if err := db.First(&stored, res.ID).Error; err != nil {
			t.Fatal(err)
		}
		if stored.MaxConns != 0 || stored.IPLimit != 0 || stored.UpMbps != 0 || stored.DownMbps != 0 || stored.Volume != 0 || stored.Expiry != 0 || stored.Desc != "" || stored.Group != "" || stored.Remark != "new remark" {
			t.Fatalf("zero/empty patch result = %+v", stored)
		}
		if stored.UUID != oldUUID || string(stored.Config) != oldConfig || string(stored.Links) != oldLinks {
			t.Fatalf("patch touched credentials/links: uuid %q->%q config %s links %s", oldUUID, stored.UUID, stored.Config, stored.Links)
		}
		if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", res.ID).First(&bind).Error; err != nil || bind.OutboundId != managed.Id {
			t.Fatalf("patch touched binding: %+v %v", bind, err)
		}
		// Explicit false and inbounds clear.
		clearRes, ce := svc.PatchClient(res.ID, json.RawMessage(`{"enable":false,"inbounds":[]}`), "admin")
		if ce != nil || clearRes.Changes["enable"] != false || clearRes.Apply.State != "pending" {
			t.Fatalf("clear patch = %+v %+v", clearRes, ce)
		}
		var relAfter int64
		db.Model(&model.ClientInbound{}).Where("client_id = ?", res.ID).Count(&relAfter)
		if relAfter != 0 {
			t.Fatalf("inbounds not cleared: %d", relAfter)
		}
		// Null/unknown/server/id fields rejected and no partial write.
		for _, tc := range []struct {
			body string
			code string
		}{
			{`{"remark":null}`, "NULL_NOT_ALLOWED"},
			{`{"id":1}`, "INVALID_FIELD"},
			{`{"up":5}`, "INVALID_FIELD"},
			{`{"unknown":1}`, "INVALID_FIELD"},
			{`{"outboundId":null}`, "NULL_NOT_ALLOWED"},
			{`{"outboundId":0}`, "INVALID_FIELD"},
			{`{"inbounds":[1,1]}`, "INVALID_INBOUNDS"},
			{`{}`, "NO_CHANGES"},
		} {
			if _, ce := svc.PatchClient(res.ID, json.RawMessage(tc.body), "admin"); ce == nil || ce.Code != tc.code {
				t.Fatalf("patch %s => %+v want %s", tc.body, ce, tc.code)
			}
		}

		// Rename updates config identity but keeps credentials/relations/binding.
		renameRes, ce := svc.PatchClient(res.ID, json.RawMessage(`{"name":"renamed-user","inbounds":[`+fmt.Sprint(inbound.Id)+`]}`), "admin")
		if ce != nil || renameRes.Apply.State != "pending" {
			t.Fatalf("rename patch = %+v %+v", renameRes, ce)
		}
		var renamed model.Client
		db.First(&renamed, res.ID)
		if renamed.Name != "renamed-user" || renamed.UUID != oldUUID || !strings.Contains(string(renamed.Config), `"renamed-user"`) || !strings.Contains(string(renamed.Config), "pw-secret-1") {
			t.Fatalf("rename result = %+v config=%s", renamed, renamed.Config)
		}
		var relRenamed int64
		db.Model(&model.ClientInbound{}).Where("client_id = ? AND inbound_id = ?", res.ID, inbound.Id).Count(&relRenamed)
		if relRenamed != 1 {
			t.Fatalf("rename lost inbounds: %d", relRenamed)
		}

		// Outbound conflict: combine with a valid field; whole patch must roll
		// back including the valid field.
		other, ce := svc.CreateClient(json.RawMessage(`{"name":"other-user","enable":true}`), "admin")
		if ce != nil {
			t.Fatalf("create other: %+v", ce)
		}
		if _, ce := svc.PatchClient(other.ID, json.RawMessage(fmt.Sprintf(`{"outboundId":%d}`, managed2.Id)), "admin"); ce != nil {
			t.Fatalf("bind other: %+v", ce)
		}
		conflictRes, ce := svc.PatchClient(res.ID, json.RawMessage(fmt.Sprintf(`{"desc":"must-rollback","outboundId":%d}`, managed2.Id)), "admin")
		if ce == nil || ce.Code != "OUTBOUND_CONFLICT" || conflictRes != nil {
			t.Fatalf("binding conflict = %+v %+v", conflictRes, ce)
		}
		db.First(&renamed, res.ID)
		if renamed.Desc == "must-rollback" {
			t.Fatal("conflicting patch partially applied")
		}
		// route.final pointing at an outbound rejects binding.
		var finalOut model.Outbound
		if err := db.Where("tag = ?", "write-out-b").First(&finalOut).Error; err != nil {
			t.Fatal(err)
		}
		var setting model.Setting
		db.Where("key = ?", "config").First(&setting)
		var cfg map[string]json.RawMessage
		_ = json.Unmarshal([]byte(setting.Value), &cfg)
		cfg["route"] = json.RawMessage(`{"final":"write-out-b","rules":[{"action":"sniff"}]}`)
		encoded, _ := json.Marshal(cfg)
		db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encoded))
		// other already bound to b; new client trying b hits either conflict.
		if _, ce := svc.CreateClient(json.RawMessage(fmt.Sprintf(`{"name":"final-conflict","outboundId":%d}`, finalOut.Id)), "admin"); ce == nil || ce.Code != "OUTBOUND_CONFLICT" {
			t.Fatalf("route.final binding conflict = %+v", ce)
		}
		// Manual route referencing target tag rejects binding.
		cfg["route"] = json.RawMessage(`{"final":"direct","rules":[{"action":"sniff"},{"action":"route","outbound":"write-out-a"}]}`)
		encoded, _ = json.Marshal(cfg)
		db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encoded))
		manualOut := &model.Outbound{Type: "socks", Tag: "write-out-c", Options: json.RawMessage(`{"server":"198.51.100.34","server_port":1080}`)}
		db.Create(manualOut)
		if _, ce := svc.CreateClient(json.RawMessage(fmt.Sprintf(`{"name":"manual-conflict","outboundId":%d}`, managed.Id)), "admin"); ce == nil || ce.Code != "OUTBOUND_CONFLICT" {
			t.Fatalf("manual rule binding conflict = %+v", ce)
		}
		_ = manualOut

		// Concurrent different-field patches both survive.
		var wg sync.WaitGroup
		errs := make(chan *ClientResourceError, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, e := svc.PatchClient(res.ID, json.RawMessage(`{"desc":"concurrent-desc"}`), "admin")
			errs <- e
		}()
		go func() {
			defer wg.Done()
			_, e := svc.PatchClient(res.ID, json.RawMessage(`{"remark":"concurrent-remark"}`), "admin")
			errs <- e
		}()
		wg.Wait()
		close(errs)
		for e := range errs {
			if e != nil {
				t.Fatalf("concurrent distinct-field patch: %+v", e)
			}
		}
		db.First(&renamed, res.ID)
		if renamed.Desc != "concurrent-desc" || renamed.Remark != "concurrent-remark" {
			t.Fatalf("concurrent fields lost: desc=%q remark=%q", renamed.Desc, renamed.Remark)
		}

		// Commit error: rollback business change, no audit, no replay row.
		previousCommit := clientResourceCommit
		clientResourceCommit = func(tx *gorm.DB) error { return errors.New("injected commit failure") }
		_, ce = svc.PatchClient(res.ID, json.RawMessage(`{"desc":"commit-fail"}`), "admin")
		clientResourceCommit = previousCommit
		if ce == nil || ce.Code != "DB_ERROR" {
			t.Fatalf("commit failure patch = %+v", ce)
		}
		db.First(&renamed, res.ID)
		if renamed.Desc != "concurrent-desc" {
			t.Fatalf("commit failure left change: desc=%q", renamed.Desc)
		}
		var failedAudit int64
		db.Model(&model.Changes{}).Where("obj LIKE ?", "%commit-fail%").Count(&failedAudit)
		if failedAudit != 0 {
			t.Fatalf("commit failure left audit rows: %d", failedAudit)
		}

		// Actions: resetUsage idempotent replay, conflict, cross-admin, and
		// replay after client deletion.
		if err := db.Model(&model.ClientUsage{}).Where("client_id = ?", res.ID).Updates(map[string]any{
			"total_up": 500, "total_down": 700, "base_up": 100, "base_down": 200, "cycle": 0,
		}).Error; err != nil {
			t.Fatal(err)
		}
		actionBody := json.RawMessage(`{"action":"resetUsage","params":{}}`)
		if _, ce := svc.ClientAction(res.ID, actionBody, "admin", ""); ce == nil || ce.Code != "IDEMPOTENCY_KEY_REQUIRED" {
			t.Fatalf("missing idempotency key = %+v", ce)
		}
		firstAction, ce := svc.ClientAction(res.ID, actionBody, "admin", "action-reset-1")
		if ce != nil || firstAction.Changes["resetUsage"] != true || firstAction.Apply.State != "notRequired" {
			t.Fatalf("reset action = %+v %+v", firstAction, ce)
		}
		var usageAfter model.ClientUsage
		db.Where("client_id = ?", res.ID).First(&usageAfter)
		if usageAfter.BaseUp != 500 || usageAfter.BaseDown != 700 || usageAfter.Cycle != 1 {
			t.Fatalf("reset usage = %+v", usageAfter)
		}
		replay, ce := svc.ClientAction(res.ID, actionBody, "admin", "action-reset-1")
		if ce != nil || replay.Changes["resetUsage"] != true || replay.Apply.State != firstAction.Apply.State {
			t.Fatalf("reset replay = %+v %+v", replay, ce)
		}
		db.Where("client_id = ?", res.ID).First(&usageAfter)
		if usageAfter.Cycle != 1 {
			t.Fatalf("replay executed twice, cycle=%d", usageAfter.Cycle)
		}
		if _, ce := svc.ClientAction(res.ID, json.RawMessage(`{"action":"rotateCredential","params":{}}`), "admin", "action-reset-1"); ce == nil || ce.Code != "IDEMPOTENCY_CONFLICT" {
			t.Fatalf("same key different payload = %+v", ce)
		}
		// Cross-admin isolation: another admin may reuse the same key.
		if err := db.Create(&model.User{Username: "admin2", Password: "x"}).Error; err != nil {
			t.Fatal(err)
		}
		otherAdmin, ce := svc.ClientAction(res.ID, actionBody, "admin2", "action-reset-1")
		if ce != nil || otherAdmin.ID != res.ID {
			t.Fatalf("cross-admin same key = %+v %+v", otherAdmin, ce)
		}
		db.Where("client_id = ?", res.ID).First(&usageAfter)
		if usageAfter.Cycle != 2 {
			t.Fatalf("cross-admin action did not execute separately, cycle=%d", usageAfter.Cycle)
		}

		// Replay after delete returns stored result instead of CLIENT_NOT_FOUND.
		deleteKey := "delete-later"
		if _, ce := svc.ClientAction(res.ID, actionBody, "admin", deleteKey); ce != nil {
			t.Fatalf("action before delete: %+v", ce)
		}
		delRes, ce := svc.DeleteClient(res.ID, "admin")
		if ce != nil || delRes.Apply.State != "pending" || delRes.Changes["deleted"] != true {
			t.Fatalf("delete = %+v %+v", delRes, ce)
		}
		var gone model.Client
		if err := db.First(&gone, res.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("client still exists: %v", err)
		}
		replayAfterDelete, ce := svc.ClientAction(res.ID, actionBody, "admin", deleteKey)
		if ce != nil || replayAfterDelete.ID != res.ID {
			t.Fatalf("replay after delete = %+v %+v", replayAfterDelete, ce)
		}
		if _, ce := svc.DeleteClient(res.ID, "admin"); ce == nil || ce.Code != "CLIENT_NOT_FOUND" {
			t.Fatalf("delete missing = %+v", ce)
		}

		// rotateCredential rotates every credential and never echoes secrets.
		rotate, ce := svc.CreateClient(json.RawMessage(`{"name":"rotate-user","enable":true,"config":{"mixed":{"username":"rotate-user","password":"old-mixed"},"trojan":{"password":"old-trojan"}}}`), "admin")
		if ce != nil {
			t.Fatalf("create rotate fixture: %+v", ce)
		}
		var beforeRotate model.Client
		db.First(&beforeRotate, rotate.ID)
		rotateRes, ce := svc.ClientAction(rotate.ID, json.RawMessage(`{"action":"rotateCredential","params":{}}`), "admin", "rotate-1")
		if ce != nil || rotateRes.Changes["credentialRotated"] != true || rotateRes.Apply.State != "pending" {
			t.Fatalf("rotate = %+v %+v", rotateRes, ce)
		}
		var afterRotate model.Client
		db.First(&afterRotate, rotate.ID)
		if afterRotate.UUID == beforeRotate.UUID || string(afterRotate.Config) == string(beforeRotate.Config) || strings.Contains(string(afterRotate.Config), "old-mixed") || strings.Contains(string(afterRotate.Config), "old-trojan") {
			t.Fatalf("rotate did not change credentials: before=%+v after=%+v", beforeRotate, afterRotate)
		}
		rotateRaw, _ := json.Marshal(rotateRes)
		if strings.Contains(string(rotateRaw), afterRotate.UUID) || strings.Contains(string(rotateRaw), "old-mixed") {
			t.Fatalf("rotate response leaked secret: %s", rotateRaw)
		}
		replayBefore := afterRotate.UUID
		if _, ce := svc.ClientAction(rotate.ID, json.RawMessage(`{"action":"rotateCredential","params":{}}`), "admin", "rotate-1"); ce != nil {
			t.Fatalf("rotate replay: %+v", ce)
		}
		db.First(&afterRotate, rotate.ID)
		if afterRotate.UUID != replayBefore {
			t.Fatal("rotate replay generated new credentials")
		}

		// 09-backed actions are explicitly unavailable and leave no audit.
		var beforeDep int64
		db.Model(&model.Changes{}).Count(&beforeDep)
		for _, body := range []string{
			`{"action":"kickSessions","params":{}}`,
			`{"action":"closeSession","params":{"sessionId":"42"}}`,
		} {
			if _, ce := svc.ClientAction(rotate.ID, json.RawMessage(body), "admin", "dep-"+strings.TrimSpace(strings.Split(body, ":")[1])[:10]); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
				t.Fatalf("dependency action %s = %+v", body, ce)
			}
		}
		if _, ce := svc.ClientAction(rotate.ID, json.RawMessage(`{"action":"closeSession","params":{}}`), "admin", "dep-bad"); ce == nil || ce.Code != "INVALID_PARAMS" {
			t.Fatalf("closeSession missing id = %+v", ce)
		}
		var afterDep int64
		db.Model(&model.Changes{}).Count(&afterDep)
		if afterDep != beforeDep {
			t.Fatalf("dependency actions wrote audit rows: %d -> %d", beforeDep, afterDep)
		}

		// Concurrent same-key action: one logical execution, both get the
		// same result, audit increments once.
		if err := db.Model(&model.ClientUsage{}).Where("client_id = ?", rotate.ID).Updates(map[string]any{
			"total_up": 10, "total_down": 20, "base_up": 0, "base_down": 0, "cycle": 0,
		}).Error; err != nil {
			t.Fatal(err)
		}
		var audBefore int64
		db.Model(&model.Changes{}).Where("action = ?", "resetUsage").Count(&audBefore)
		var wg2 sync.WaitGroup
		actionErrs := make(chan *ClientResourceError, 2)
		results := make(chan *ClientWriteResult, 2)
		wg2.Add(2)
		for i := 0; i < 2; i++ {
			go func() {
				defer wg2.Done()
				r, e := svc.ClientAction(rotate.ID, actionBody, "admin", "same-concurrent-key")
				results <- r
				actionErrs <- e
			}()
		}
		wg2.Wait()
		close(actionErrs)
		close(results)
		for e := range actionErrs {
			if e != nil {
				t.Fatalf("concurrent same-key action: %+v", e)
			}
		}
		for r := range results {
			if r == nil || r.ID != rotate.ID {
				t.Fatalf("concurrent result = %+v", r)
			}
		}
		var auditAfterConcurrent int64
		db.Model(&model.Changes{}).Where("action = ?", "resetUsage").Count(&auditAfterConcurrent)
		if auditAfterConcurrent != audBefore+1 {
			t.Fatalf("concurrent same-key wrote %d reset audit rows, want 1", auditAfterConcurrent-audBefore)
		}
		// Failure in a batch/action leaves no idempotency row replayable as success.
		var idemCount int64
		db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "dep-kickSessions").Count(&idemCount)
		if idemCount != 0 {
			t.Fatalf("unsupported action stored idempotency row: %d", idemCount)
		}

		// Delete another client removes DB side effects in tx.
		if _, ce := svc.PatchClient(rotate.ID, json.RawMessage(fmt.Sprintf(`{"inbounds":[%d]}`, inbound.Id)), "admin"); ce != nil {
			t.Fatalf("bind inbound for delete: %+v", ce)
		}
		if _, ce := svc.DeleteClient(rotate.ID, "admin"); ce != nil {
			t.Fatalf("delete rotate: %+v", ce)
		}
		var relGone int64
		db.Model(&model.ClientInbound{}).Where("client_id = ?", rotate.ID).Count(&relGone)
		if relGone != 0 {
			t.Fatalf("delete left inbound relations: %d", relGone)
		}
	})
}

func TestClientPatchSensitiveFieldsApplyAndAudit(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedClientWriteFixtures(t, db)
		svc := &ClientResourceService{}
		create, ce := svc.CreateClient(json.RawMessage(`{"name":"sensitive-user","enable":true,"config":{"mixed":{"username":"sensitive-user","password":"initial-secret"}}}`), "admin")
		if ce != nil {
			t.Fatalf("create: %+v", ce)
		}
		newUUID := "55555555-5555-5555-5555-555555555555"
		patch, ce := svc.PatchClient(create.ID, json.RawMessage(fmt.Sprintf(`{"uuid":%q,"config":{"mixed":{"username":"sensitive-user","password":"changed-secret"}}}`, newUUID)), "admin")
		if ce != nil || patch.Apply.State != "pending" {
			t.Fatalf("sensitive patch = %+v %+v", patch, ce)
		}
		raw, _ := json.Marshal(patch)
		if strings.Contains(string(raw), newUUID) || strings.Contains(string(raw), "changed-secret") || strings.Contains(string(raw), "initial-secret") {
			t.Fatalf("sensitive patch response leaked secret: %s", raw)
		}
		var stored model.Client
		db.First(&stored, create.ID)
		if stored.UUID != newUUID || !strings.Contains(string(stored.Config), "changed-secret") {
			t.Fatalf("sensitive patch not stored: %+v", stored)
		}
		var audit model.Changes
		db.Where("key = ? AND action = ?", "clients", "patch").Order("id desc").First(&audit)
		if strings.Contains(string(audit.Obj), newUUID) || strings.Contains(string(audit.Obj), "changed-secret") {
			t.Fatalf("audit leaked sensitive value: %s", audit.Obj)
		}
		linksPatch, ce := svc.PatchClient(create.ID, json.RawMessage(`{"links":[{"type":"external","uri":"https://external.invalid/new"}]}`), "admin")
		if ce != nil || linksPatch.Apply.State != "notRequired" {
			t.Fatalf("links patch = %+v %+v", linksPatch, ce)
		}
		rawLinks, _ := json.Marshal(linksPatch.Changes)
		if strings.Contains(string(rawLinks), "external.invalid") {
			t.Fatalf("links patch echoed link: %s", rawLinks)
		}
	})
}

func TestClientResourceCommitFailureDoesNotPublishMarker(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedClientWriteFixtures(t, db)
		svc := &ClientResourceService{}
		original := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, original) })
		atomic.StoreInt64(&LastUpdate, 123)
		created, ce := svc.CreateClient(json.RawMessage(`{"name":"marker-user","enable":true,"config":{"mixed":{"username":"marker-user","password":"pw"}}}`), "admin")
		if ce != nil {
			t.Fatalf("create: %+v", ce)
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 123 {
			t.Fatalf("successful create did not publish LastUpdate: %d", got)
		}
		prevCommit := clientResourceCommit
		clientResourceCommit = func(tx *gorm.DB) error { return errors.New("injected commit failure") }
		before := atomic.LoadInt64(&LastUpdate)
		_, ce = svc.PatchClient(created.ID, json.RawMessage(`{"remark":"marker-fail"}`), "admin")
		if ce == nil || ce.Code != "DB_ERROR" {
			clientResourceCommit = prevCommit
			t.Fatalf("patch commit fail = %+v", ce)
		}
		if got := atomic.LoadInt64(&LastUpdate); got != before {
			clientResourceCommit = prevCommit
			t.Fatalf("failed patch published LastUpdate: %d -> %d", before, got)
		}
		_, ce = svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"marker-batch-fail"}}`, created.ID)), "admin", "marker-batch-fail-key")
		if ce == nil || ce.Code != "DB_ERROR" {
			clientResourceCommit = prevCommit
			t.Fatalf("batch commit fail = %+v", ce)
		}
		if got := atomic.LoadInt64(&LastUpdate); got != before {
			clientResourceCommit = prevCommit
			t.Fatalf("failed batch published LastUpdate: %d -> %d", before, got)
		}
		_, ce = svc.DeleteClient(created.ID, "admin")
		if ce == nil || ce.Code != "DB_ERROR" {
			clientResourceCommit = prevCommit
			t.Fatalf("delete commit fail = %+v", ce)
		}
		if got := atomic.LoadInt64(&LastUpdate); got != before {
			clientResourceCommit = prevCommit
			t.Fatalf("failed delete published LastUpdate: %d -> %d", before, got)
		}
		clientResourceCommit = prevCommit
		// Failed writes left no partial business change/audit/idempotency.
		var stored model.Client
		db.First(&stored, created.ID)
		if stored.Remark == "marker-fail" || stored.Remark == "marker-batch-fail" {
			t.Fatalf("failed writes changed client: %+v", stored)
		}
		var idem int64
		db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "marker-batch-fail-key").Count(&idem)
		if idem != 0 {
			t.Fatalf("failed batch stored idempotency row: %d", idem)
		}
	})
}
