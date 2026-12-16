package service

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func clientApplyVersionString(t *testing.T, apply ClientApply, wantState string) uint64 {
	t.Helper()
	if apply.State != wantState {
		t.Fatalf("apply.state = %q, want %q (apply=%+v)", apply.State, wantState, apply)
	}
	if wantState == "notRequired" {
		if apply.Version != "" {
			t.Fatalf("notRequired apply must not carry a version: %+v", apply)
		}
		return 0
	}
	if apply.Version == "" {
		t.Fatalf("apply.state=%q missing version: %+v", wantState, apply)
	}
	v, err := strconv.ParseUint(apply.Version, 10, 64)
	if err != nil || v == 0 || strconv.FormatUint(v, 10) != apply.Version {
		t.Fatalf("apply.version = %q, want canonical positive decimal string", apply.Version)
	}
	return v
}

func clientApplyStateParts(t *testing.T, db *gorm.DB) (coreApplyState, error) {
	t.Helper()
	state, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatalf("load core apply state: %v", err)
	}
	return state, nil
}

func clientApplyExpectResultState(t *testing.T, version uint64, want string) {
	t.Helper()
	res := CoreApplyResultOf(version)
	if res.State != want {
		t.Fatalf("CoreApplyResultOf(%d).State = %q, want %q (res=%+v)", version, res.State, want, res)
	}
}

func clientApplyExpectIdleApplied(t *testing.T, db *gorm.DB, version uint64) {
	t.Helper()
	state, _ := clientApplyStateParts(t, db)
	if len(state.Pending) != 0 || state.Applied != state.Version || state.Version < version {
		t.Fatalf("core apply state after applied version %d = version:%d applied:%d pending:%d", version, state.Version, state.Applied, len(state.Pending))
	}
}

func clientApplyAuditCount(t *testing.T, db *gorm.DB, action, substr string) int64 {
	t.Helper()
	var n int64
	q := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", action)
	if substr != "" {
		q = q.Where("obj LIKE ?", "%"+substr+"%")
	}
	if err := q.Count(&n).Error; err != nil {
		t.Fatalf("count audit %s/%s: %v", action, substr, err)
	}
	return n
}
func clientApplyTableCount(t *testing.T, tx *gorm.DB, label string) int64 {
	t.Helper()
	var n int64
	if err := tx.Count(&n).Error; err != nil {
		t.Fatalf("count %s: %v", label, err)
	}
	return n
}

type clientApplyFixtureSnapshot struct {
	Clients   []string
	Relations []string
	Usage     []string
	Bindings  []string
	Outbounds []string
	Changes   []string
}

func clientApplySnapshot(t *testing.T, db *gorm.DB) clientApplyFixtureSnapshot {
	t.Helper()
	var snap clientApplyFixtureSnapshot
	var clients []struct {
		Id     uint
		Name   string
		Enable bool
	}
	if err := db.Model(&model.Client{}).Select("id, name, enable").Order("id ASC").Find(&clients).Error; err != nil {
		t.Fatalf("snapshot clients: %v", err)
	}
	for _, c := range clients {
		snap.Clients = append(snap.Clients, fmt.Sprintf("%d:%s:%t", c.Id, c.Name, c.Enable))
	}
	var relations []model.ClientInbound
	if err := db.Order("client_id ASC, inbound_id ASC").Find(&relations).Error; err != nil {
		t.Fatalf("snapshot client_inbounds: %v", err)
	}
	for _, r := range relations {
		snap.Relations = append(snap.Relations, fmt.Sprintf("%d:%d:%d", r.ClientId, r.InboundId, r.Position))
	}
	var usages []model.ClientUsage
	if err := db.Order("client_id ASC").Find(&usages).Error; err != nil {
		t.Fatalf("snapshot client_usage: %v", err)
	}
	for _, u := range usages {
		snap.Usage = append(snap.Usage, fmt.Sprintf("%d:%d:%d:%d:%d:%d:%d", u.ClientId, u.TotalUp, u.TotalDown, u.BaseUp, u.BaseDown, u.OnlineAt, u.Cycle))
	}
	var bindings []model.ClientEgressBinding
	if err := db.Order("client_id ASC, outbound_id ASC").Find(&bindings).Error; err != nil {
		t.Fatalf("snapshot client_egress_bindings: %v", err)
	}
	for _, b := range bindings {
		snap.Bindings = append(snap.Bindings, fmt.Sprintf("%d:%d", b.ClientId, b.OutboundId))
	}
	var outbounds []model.Outbound
	if err := db.Select("id", "tag").Order("id ASC").Find(&outbounds).Error; err != nil {
		t.Fatalf("snapshot outbounds: %v", err)
	}
	for _, o := range outbounds {
		snap.Outbounds = append(snap.Outbounds, fmt.Sprintf("%d:%s", o.Id, o.Tag))
	}
	var changes []model.Changes
	if err := db.Select("id", "key", "action").Order("id ASC").Find(&changes).Error; err != nil {
		t.Fatalf("snapshot changes: %v", err)
	}
	for _, c := range changes {
		snap.Changes = append(snap.Changes, fmt.Sprintf("%d:%s:%s", c.Id, c.Key, c.Action))
	}
	return snap
}

func clientApplySnapshotEqual(t *testing.T, before, after clientApplyFixtureSnapshot, label string) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("%s fixture tables changed: before=%+v after=%+v", label, before, after)
	}
}

func clientApplyStoredRoute(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var row model.Setting
	if err := db.Where("key = ?", "config").Limit(1).Find(&row).Error; err != nil {
		t.Fatalf("load stored config: %v", err)
	}
	return row.Value
}

func clientApplyVLESSBody(t *testing.T, name, uuid string, inbounds []uint, extra map[string]any) json.RawMessage {
	t.Helper()
	body := map[string]any{
		"name": name, "enable": true, "remark": name, "uuid": uuid,
		"config":   map[string]any{"vless": map[string]any{"name": name, "uuid": uuid, "flow": ""}},
		"inbounds": inbounds,
		"links":    []map[string]string{},
	}
	for k, v := range extra {
		body[k] = v
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func clientApplyCreateVLESS(t *testing.T, svc *ClientResourceService, name, uuid string, inbounds []uint, extra map[string]any) *ClientWriteResult {
	t.Helper()
	res, ce := svc.CreateClient(clientApplyVLESSBody(t, name, uuid, inbounds, extra), "admin")
	if ce != nil {
		t.Fatalf("CreateClient(%s): %+v", name, ce)
	}
	return res
}

func clientApplyOpenSmuxStream(t *testing.T, serverPort int, uuid string, echoPort int, msg string) (*iv306aEchoConn, int) {
	t.Helper()
	socksPort := startApplySmuxClient(t, serverPort, uuid)
	conn := iv306aOpenSocks(t, socksPort, echoPort)
	if msg != "" {
		conn.exchange(t, msg)
	}
	return conn, socksPort
}

func clientApplyProbeLine(t *testing.T, serverPort int, uuid string, targetPort int, msg string) string {
	t.Helper()
	socksPort := startApplySmuxClient(t, serverPort, uuid)
	conn := iv306aOpenSocks(t, socksPort, targetPort)
	_ = conn.conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.conn.Write([]byte(msg + "\n")); err != nil {
		t.Fatalf("probe write: %v", err)
	}
	line, err := conn.r.ReadString('\n')
	if err != nil {
		t.Fatalf("probe read: %v", err)
	}
	return strings.TrimSpace(line)
}

func clientApplyCreateOutbound(t *testing.T, tag string, port int, user, pass string) uint {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"type": "socks", "tag": tag,
		"server": "127.0.0.1", "server_port": port,
		"username": user, "password": pass,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&ConfigService{}).Save("outbounds", "new", payload, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save outbound %s: %v", tag, err)
	}
	var row model.Outbound
	if err := database.GetDB().Where("tag = ?", tag).First(&row).Error; err != nil {
		t.Fatalf("load outbound %s: %v", tag, err)
	}
	return row.Id
}

func clientApplyEffectiveRuleOutbound(t *testing.T, user string) (string, bool) {
	t.Helper()
	raw, err := (&ConfigService{}).GetConfig("")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	var cfg struct {
		Route struct {
			Final string            `json:"final"`
			Rules []json.RawMessage `json:"rules"`
		} `json:"route"`
	}
	if err := json.Unmarshal(*raw, &cfg); err != nil {
		t.Fatalf("parse effective config: %v", err)
	}
	for _, rule := range cfg.Route.Rules {
		action, outbound, ok := database.RouteRuleSummary(rule)
		if !ok || action != "route" {
			continue
		}
		for _, candidate := range database.RouteRuleAuthUsers(rule) {
			if candidate == user {
				return outbound, true
			}
		}
	}
	return "", false
}

// clientApplyStartMockSocks is a loopback-only persistent SOCKS exit used to
// keep one real VLESS stream open across bound-client edits while proving which
// exclusive outbound served it. It never dials outside 127.0.0.1.
func clientApplyStartMockSocks(t *testing.T, label, wantUser, wantPass string) (int, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mock socks %s listen: %v", label, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var hits atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				head := make([]byte, 2)
				if _, err := io.ReadFull(conn, head); err != nil || head[0] != 0x05 {
					return
				}
				methods := make([]byte, int(head[1]))
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				offered := false
				for _, m := range methods {
					if m == 0x02 {
						offered = true
					}
				}
				if !offered {
					_, _ = conn.Write([]byte{0x05, 0xff})
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x02})
				authHead := make([]byte, 2)
				if _, err := io.ReadFull(conn, authHead); err != nil || authHead[0] != 0x01 {
					return
				}
				user := make([]byte, int(authHead[1]))
				if _, err := io.ReadFull(conn, user); err != nil {
					return
				}
				plen := make([]byte, 1)
				if _, err := io.ReadFull(conn, plen); err != nil {
					return
				}
				pass := make([]byte, int(plen[0]))
				if _, err := io.ReadFull(conn, pass); err != nil {
					return
				}
				if string(user) != wantUser || string(pass) != wantPass {
					_, _ = conn.Write([]byte{0x01, 0x01})
					return
				}
				_, _ = conn.Write([]byte{0x01, 0x00})
				reqHead := make([]byte, 4)
				if _, err := io.ReadFull(conn, reqHead); err != nil || reqHead[0] != 0x05 || reqHead[1] != 0x01 {
					return
				}
				switch reqHead[3] {
				case 0x01:
					b := make([]byte, 4)
					_, _ = io.ReadFull(conn, b)
				case 0x03:
					l := make([]byte, 1)
					_, _ = io.ReadFull(conn, l)
					b := make([]byte, int(l[0]))
					_, _ = io.ReadFull(conn, b)
				case 0x04:
					b := make([]byte, 16)
					_, _ = io.ReadFull(conn, b)
				default:
					return
				}
				portBuf := make([]byte, 2)
				if _, err := io.ReadFull(conn, portBuf); err != nil {
					return
				}
				if _, err := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
					return
				}
				hits.Add(1)
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					_ = line
					if _, err := conn.Write([]byte("EXIT-" + label + "\n")); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, &hits
}

// TestClientResourceApplyCrudRunningCore covers the three real single-client
// CRUD paths against a running production core: create, metadata/limits patches,
// rename, enable/disable, multi-inbound shrink, credential change, delete and
// same-name recreate. It also asserts minimal pending requests where publish is
// skipped and checks real VLESS TCP/smux connections and unrelated long streams.
func TestClientResourceApplyCrudRunningCore(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound1, port1 := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		inbound2, port2 := addProductionInboundWithOptions(t, "apply-in-2", map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		svc := &ClientResourceService{}
		boxBefore := corePtr.GetInstance()
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		atomic.StoreInt64(&LastUpdate, 100)

		const (
			uuidBob        = "a1000001-0001-4001-8001-000000000001"
			uuidAlice      = "a1000001-0001-4001-8001-000000000002"
			uuidAliceNew   = "a1000001-0001-4001-8001-000000000003"
			uuidAliceAgain = "a1000001-0001-4001-8001-000000000004"
		)

		// Create bob without a binding: normal 05 apply, no lifecycle gate.
		auditStart := clientApplyAuditCount(t, db, "create", "")
		bob := clientApplyCreateVLESS(t, svc, "apply-bob", uuidBob, []uint{inbound1.Id}, nil)
		bobVer := clientApplyVersionString(t, bob.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, bobVer)
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after create = %d, want > 100", got)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("plain create reloaded the whole core")
		}
		if clientApplyAuditCount(t, db, "create", "apply-bob") != auditStart+1 {
			t.Fatal("create audit missing for apply-bob")
		}
		var audit model.Changes
		if err := db.Where("key = ? AND action = ? AND obj LIKE ?", "clients", "create", "%apply-bob%").Order("id desc").First(&audit).Error; err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(audit.Obj), uuidBob) || strings.Contains(string(audit.Obj), "flow") {
			t.Fatalf("create audit leaked credential/config: %s", audit.Obj)
		}
		bobLong, _ := clientApplyOpenSmuxStream(t, port1, uuidBob, echoPort, "bob-init")
		iv306aWaitSession(t, corePtr, "apply-bob", uint64(bob.ID))

		// Create alice with two inbounds.
		alice := clientApplyCreateVLESS(t, svc, "apply-alice", uuidAlice, []uint{inbound1.Id, inbound2.Id}, nil)
		aliceVer := clientApplyVersionString(t, alice.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, aliceVer)
		if alice.ID == bob.ID || corePtr.GetInstance() != boxBefore {
			t.Fatalf("alice create id=%d box changed=%v", alice.ID, corePtr.GetInstance() != boxBefore)
		}
		aliceLong1, _ := clientApplyOpenSmuxStream(t, port1, uuidAlice, echoPort, "alice-a-init")
		aliceLong2, _ := clientApplyOpenSmuxStream(t, port2, uuidAlice, echoPort, "alice-b-init")
		iv306aWaitSession(t, corePtr, "apply-alice", uint64(alice.ID))

		// Metadata/quota/expiry-only patch: notRequired, no version/apply/no disconnect.
		stateBeforeMeta, _ := clientApplyStateParts(t, db)
		atomic.StoreInt64(&LastUpdate, 100)
		var hookCalls int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			atomic.AddInt32(&hookCalls, 1)
			return nil
		}
		defer func() { coreApplyApplyHook = nil }()
		metaRes, ce := svc.PatchClient(alice.ID, json.RawMessage(`{"remark":"meta-only","desc":"desc","group":"grp","volume":9999,"expiry":1999999999,"links":[{"type":"external","uri":"https://example.invalid/secret-link"}]}`), "admin")
		if ce != nil {
			t.Fatalf("metadata patch: %+v", ce)
		}
		clientApplyVersionString(t, metaRes.Apply, "notRequired")
		if atomic.LoadInt32(&hookCalls) != 0 {
			t.Fatalf("metadata patch invoked core apply hooks %d times", hookCalls)
		}
		stateAfterMeta, _ := clientApplyStateParts(t, db)
		if stateAfterMeta.Version != stateBeforeMeta.Version || len(stateAfterMeta.Pending) != 0 {
			t.Fatalf("metadata patch changed core apply state: before=%+v after=%+v", stateBeforeMeta, stateAfterMeta)
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after metadata patch = %d, want > 100", got)
		}
		metaJSON, _ := json.Marshal(metaRes)
		for _, secret := range []string{uuidAlice, "secret-link", "example.invalid"} {
			if strings.Contains(string(metaJSON), secret) {
				t.Fatalf("metadata patch response leaked %q: %s", secret, metaJSON)
			}
		}
		aliceLong1.exchange(t, "alice-a-after-meta")
		aliceLong2.exchange(t, "alice-b-after-meta")
		bobLong.exchange(t, "bob-after-meta")
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("metadata patch reloaded the whole core")
		}
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "reload_config" {
				atomic.AddInt32(&hookCalls, 1)
			}
			return nil
		}

		// Limits/dynamic patch with publish skipped: minimal persistent pending
		// request is SyncLimits only, then StartCore/watchdog drain applies it.
		atomic.StoreInt64(&LastUpdate, 100)
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		defer func() { coreApplySkipPublishHook = nil }()
		limitRes, ce := svc.PatchClient(alice.ID, json.RawMessage(`{"maxConns":5,"ipLimit":3,"upMbps":4,"downMbps":6,"dynamicDownEnabled":true,"dynamicDownThresholdMbps":100,"dynamicDownTriggerSeconds":5,"dynamicDownLimitMbps":20,"dynamicDownLimitSeconds":10}`), "admin")
		if ce != nil {
			t.Fatalf("limits patch: %+v", ce)
		}
		limitVer := clientApplyVersionString(t, limitRes.Apply, "pending")
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after pending limits patch = %d, want > 100", got)
		}
		statePending, _ := clientApplyStateParts(t, db)
		if len(statePending.Pending) != 1 || statePending.Pending[0].Version != limitVer {
			t.Fatalf("pending limits task = %+v", statePending.Pending)
		}
		req := statePending.Pending[0].Req
		if !req.SyncLimits || len(req.InboundIDs) != 0 || req.IdentityChanged || req.ReloadConfig || len(req.RevokeClientIDs) != 0 {
			t.Fatalf("limits CoreApplyRequest not minimal: %+v", req)
		}
		coreApplySkipPublishHook = nil
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore drain limits: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, limitVer)
		clientApplyExpectResultState(t, limitVer, "applied")
		aliceLong1.exchange(t, "alice-a-after-limits")
		aliceLong2.exchange(t, "alice-b-after-limits")
		bobLong.exchange(t, "bob-after-limits")
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("limits patch reloaded the whole core")
		}

		// Disable: real stable-id revocation cuts alice streams, bob stays.
		disableRes, ce := svc.PatchClient(alice.ID, json.RawMessage(`{"enable":false}`), "admin")
		if ce != nil {
			t.Fatalf("disable patch: %+v", ce)
		}
		disableVer := clientApplyVersionString(t, disableRes.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, disableVer)
		if _, ok := corePtr.ClientIdentities()["apply-alice"]; ok {
			t.Fatal("disabled identity still mapped")
		}
		clientApplyAssertEstablishedStreamClosed(t, aliceLong1, "alice-long-1-after-disable", "alice long stream 1 after disable")
		clientApplyAssertEstablishedStreamClosed(t, aliceLong2, "alice-long-2-after-disable", "alice long stream 2 after disable")
		clientApplyRejectNewMuxCredential(t, port1, uuidAlice, echoPort, "disabled alice credential after disable")
		bobLong.exchange(t, "bob-after-disable")
		bobExtra, _ := clientApplyOpenSmuxStream(t, port1, uuidBob, echoPort, "bob-extra-after-disable")
		defer bobExtra.conn.Close()

		// Re-enable.
		enableRes, ce := svc.PatchClient(alice.ID, json.RawMessage(`{"enable":true}`), "admin")
		if ce != nil {
			t.Fatalf("enable patch: %+v", ce)
		}
		enableVer := clientApplyVersionString(t, enableRes.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, enableVer)
		if corePtr.ClientIdentities()["apply-alice"] != uint64(alice.ID) {
			t.Fatalf("re-enabled identity = %+v", corePtr.ClientIdentities())
		}
		aliceReLong, _ := clientApplyOpenSmuxStream(t, port1, uuidAlice, echoPort, "alice-re-enabled")
		defer aliceReLong.conn.Close()
		bobLong.exchange(t, "bob-after-enable")
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("enable/disable reloaded the whole core")
		}

		// Unbound rename: no reload, identity name changes, old carrier cut and
		// new name works.
		atomic.StoreInt32(&hookCalls, 0)
		renameRes, ce := svc.PatchClient(alice.ID, json.RawMessage(`{"name":"apply-alice-renamed"}`), "admin")
		if ce != nil {
			t.Fatalf("rename patch: %+v", ce)
		}
		renameVer := clientApplyVersionString(t, renameRes.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, renameVer)
		if atomic.LoadInt32(&hookCalls) != 0 {
			t.Fatalf("unbound rename invoked reload_config %d times", hookCalls)
		}
		coreApplyApplyHook = nil
		if _, old := corePtr.ClientIdentities()["apply-alice"]; old || corePtr.ClientIdentities()["apply-alice-renamed"] != uint64(alice.ID) {
			t.Fatalf("rename identities = %+v", corePtr.ClientIdentities())
		}
		clientApplyAssertEstablishedStreamClosed(t, aliceReLong, "alice-old-name-carrier", "alice old-name carrier after rename")
		aliceRenamedLong, _ := clientApplyOpenSmuxStream(t, port1, uuidAlice, echoPort, "alice-renamed")
		defer aliceRenamedLong.conn.Close()
		bobLong.exchange(t, "bob-after-rename")
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("unbound rename reloaded the whole core")
		}

		aliceRenamedLong, aliceRenamedSocks := clientApplyOpenSmuxStream(t, port1, uuidAlice, echoPort, "alice-renamed-after")
		aliceBeforeShrink2, _ := clientApplyOpenSmuxStream(t, port2, uuidAlice, echoPort, "alice-b-before-shrink")

		// Inbound shrink [inbound1, inbound2] -> [inbound1]: inbound2 stream cut,
		// same stable ID on inbound1 survives and stays authorized.
		shrinkRes, ce := svc.PatchClient(alice.ID, json.RawMessage(fmt.Sprintf(`{"inbounds":[%d]}`, inbound1.Id)), "admin")
		if ce != nil {
			t.Fatalf("shrink inbounds patch: %+v", ce)
		}
		shrinkVer := clientApplyVersionString(t, shrinkRes.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, shrinkVer)
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("inbound shrink reloaded the whole core")
		}
		clientApplyAssertEstablishedStreamClosed(t, aliceBeforeShrink2, "alice-inbound2-after-shrink", "alice inbound2 stream after shrink")
		clientApplyRejectNewMuxCredential(t, port2, uuidAlice, echoPort, "credential for removed inbound2")
		aliceRenamedLong.exchange(t, "alice-inbound1-after-shrink")
		extraInbound1 := iv306aOpenSocks(t, aliceRenamedSocks, echoPort)
		extraInbound1.exchange(t, "alice-inbound1-extra-after-shrink")
		bobLong.exchange(t, "bob-after-shrink")
		if corePtr.ClientIdentities()["apply-alice-renamed"] != uint64(alice.ID) {
			t.Fatalf("shrink changed stable identity: %+v", corePtr.ClientIdentities())
		}

		// Credential rotation on the same stable ID: only invalid auth
		// generations are revoked (no whole-client revoke hook), old carrier and
		// stream are cut, new credential works and bob stays live.
		var revokeClientCalls int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "revoke_client_sessions" {
				atomic.AddInt32(&revokeClientCalls, 1)
			}
			return nil
		}
		defer func() { coreApplyApplyHook = nil }()
		credRes, ce := svc.PatchClient(alice.ID, json.RawMessage(fmt.Sprintf(`{"uuid":%q,"config":{"vless":{"name":"apply-alice-renamed","uuid":%q,"flow":""}}}`, uuidAliceNew, uuidAliceNew)), "admin")
		if ce != nil {
			t.Fatalf("credential patch: %+v", ce)
		}
		credVer := clientApplyVersionString(t, credRes.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, credVer)
		if atomic.LoadInt32(&revokeClientCalls) != 0 {
			t.Fatalf("credential rotation called whole-client revoke %d times", revokeClientCalls)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("credential rotation reloaded the whole core")
		}
		clientApplyAssertEstablishedStreamClosed(t, aliceRenamedLong, "alice-old-credential-stream", "alice old-credential stream after rotation")
		clientApplyAssertTargetRejected(t, aliceRenamedSocks, echoPort, 4*time.Second, "old same-id smux carrier after credential rotation")
		clientApplyRejectNewMuxCredential(t, port1, uuidAlice, echoPort, "rotated-out credential after credential rotation")
		aliceNewCredLong, _ := clientApplyOpenSmuxStream(t, port1, uuidAliceNew, echoPort, "alice-new-cred")
		defer aliceNewCredLong.conn.Close()
		bobLong.exchange(t, "bob-after-credential-rotation")
		if corePtr.ClientIdentities()["apply-alice-renamed"] != uint64(alice.ID) {
			t.Fatalf("credential rotation changed stable identity: %+v", corePtr.ClientIdentities())
		}

		// Delete and same-name recreate: old stream cut, old credential
		// rejected, new stable id and new credential served.
		deleteRes, ce := svc.DeleteClient(alice.ID, "admin")
		if ce != nil {
			t.Fatalf("delete client: %+v", ce)
		}
		deleteVer := clientApplyVersionString(t, deleteRes.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, deleteVer)
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("unbound delete reloaded the whole core")
		}
		clientApplyAssertEstablishedStreamClosed(t, aliceNewCredLong, "alice-deleted-stream", "alice deleted stream")
		clientApplyRejectNewMuxCredential(t, port1, uuidAliceNew, echoPort, "deleted credential after delete")
		if _, ok := corePtr.ClientIdentities()["apply-alice-renamed"]; ok {
			t.Fatalf("deleted identity survived: %+v", corePtr.ClientIdentities())
		}
		if err := db.First(&model.Client{}, alice.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("deleted client row still present: %v", err)
		}
		bobLong.exchange(t, "bob-after-delete")
		// Legacy query confirms subscription/usage cleanup remains in the same committed path.
		if remains := clientApplyTableCount(t, db.Model(&model.ClientUsage{}).Where("client_id = ?", alice.ID), "deleted client usage"); remains != 0 {
			t.Fatalf("deleted client usage rows = %d", remains)
		}

		recreated := clientApplyCreateVLESS(t, svc, "apply-alice-renamed", uuidAliceAgain, []uint{inbound1.Id}, nil)
		recreateVer := clientApplyVersionString(t, recreated.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, recreateVer)
		if recreated.ID == alice.ID || recreated.ID == 0 {
			t.Fatalf("same-name recreate reused id %d", alice.ID)
		}
		if corePtr.ClientIdentities()["apply-alice-renamed"] != uint64(recreated.ID) {
			t.Fatalf("recreated identity = %+v, want id %d", corePtr.ClientIdentities(), recreated.ID)
		}
		clientApplyRejectNewMuxCredential(t, port1, uuidAliceNew, echoPort, "pre-delete credential after same-name recreate")
		recreatedLong, _ := clientApplyOpenSmuxStream(t, port1, uuidAliceAgain, echoPort, "alice-recreated")
		defer recreatedLong.conn.Close()
		bobLong.exchange(t, "bob-after-recreate")
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("same-name recreate reloaded the whole core")
		}
	})
}

func clientApplyRawLine(t *testing.T, conn *iv306aEchoConn, msg string) string {
	t.Helper()
	_ = conn.conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.conn.Write([]byte(msg + "\n")); err != nil {
		t.Fatalf("raw route write: %v", err)
	}
	line, err := conn.r.ReadString('\n')
	if err != nil {
		t.Fatalf("raw route read: %v", err)
	}
	return strings.TrimSpace(line)
}

func clientApplyAssertTargetRejected(t *testing.T, socksPort, targetPort int, timeout time.Duration, label string) {
	t.Helper()
	rejected, detail, err := routeGuardCheckRejected(socksPort, targetPort, timeout)
	if err != nil {
		t.Fatalf("%s: rejection probe failed before an explicit target result: %s: %v", label, detail, err)
	}
	if !rejected {
		t.Fatalf("%s: credential was not rejected: %s", label, detail)
	}
	t.Logf("%s: explicit target rejection observed (%s)", label, detail)
}

func clientApplyRejectNewMuxCredential(t *testing.T, inboundPort int, uuid string, targetPort int, label string) {
	t.Helper()
	clientApplyAssertTargetRejected(t, startApplySmuxClient(t, inboundPort, uuid), targetPort, 4*time.Second, label)
}

// clientApplyAssertEstablishedStreamClosed verifies that an already-established
// echoed long stream closes only via a non-timeout remote EOF/reset/disconnect.
// Local closure, deadlines, short writes, unclear I/O errors and any returned
// response bytes fail the assertion instead of being treated as revocation.
func clientApplyAssertEstablishedStreamClosed(t *testing.T, conn *iv306aEchoConn, msg, label string) {
	t.Helper()
	if conn == nil || conn.conn == nil || conn.r == nil {
		t.Fatalf("%s: no established connection", label)
	}
	_ = conn.conn.SetDeadline(time.Now().Add(5 * time.Second))
	request := []byte(msg + "\n")
	n, writeErr := conn.conn.Write(request)
	if writeErr != nil {
		if routeGuardIsTimeout(writeErr) {
			t.Fatalf("%s: timeout is not revocation evidence: %v", label, writeErr)
		}
		if errors.Is(writeErr, net.ErrClosed) {
			t.Fatalf("%s: local net.ErrClosed is not revocation evidence: %v", label, writeErr)
		}
		if n > 0 && n < len(request) {
			t.Fatalf("%s: short write %d/%d is not revocation evidence: %v", label, n, len(request), writeErr)
		}
		if routeGuardIsNonTimeoutDisconnect(writeErr) {
			t.Logf("%s: non-timeout peer disconnect on write (%d bytes written): %v", label, n, writeErr)
			return
		}
		t.Fatalf("%s: unclear write error is not revocation evidence: n=%d err=%v", label, n, writeErr)
	}
	if n != len(request) {
		t.Fatalf("%s: short write %d/%d without error", label, n, len(request))
	}
	buf := make([]byte, 1)
	n, readErr := conn.r.Read(buf)
	if n > 0 {
		t.Fatalf("%s: connection returned %d response byte(s) after revocation", label, n)
	}
	if readErr == nil {
		t.Fatalf("%s: zero-byte read without close is not revocation evidence", label)
	}
	if routeGuardIsTimeout(readErr) {
		t.Fatalf("%s: read timeout is not revocation evidence: %v", label, readErr)
	}
	if errors.Is(readErr, net.ErrClosed) {
		t.Fatalf("%s: local net.ErrClosed is not revocation evidence: %v", label, readErr)
	}
	if routeGuardIsNonTimeoutDisconnect(readErr) {
		t.Logf("%s: non-timeout peer disconnect on read: %v", label, readErr)
		return
	}
	t.Fatalf("%s: unclear read error is not revocation evidence: %v", label, readErr)
}

// TestClientResourceApplyRouteGuardMaintenanceAndStopped checks the temporary
// route-change lifecycle boundary: running core rejection with full rollback,
// lifecycleMu.TryLock refusal, stopped/maintenance persistence with ReloadConfig,
// startup loading the target managed route/actual mock exit, unchanged-binding
// edits while running, and stopped delete route cleanup.
func TestClientResourceApplyRouteGuardMaintenanceAndStopped(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, vlessPort := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		mockAPort, hitsA := clientApplyStartMockSocks(t, "A", "ru", "rp")
		mockBPort, hitsB := clientApplyStartMockSocks(t, "B", "ru", "rp")
		outA := clientApplyCreateOutbound(t, "apply-route-a", mockAPort, "ru", "rp")
		outB := clientApplyCreateOutbound(t, "apply-route-b", mockBPort, "ru", "rp")
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		const (
			uuidBound = "b2000001-0001-4001-8001-000000000001"
			uuidPlain = "b2000001-0001-4001-8001-000000000002"
			uuidBusy  = "b2000001-0001-4001-8001-000000000003"
			uuidNew   = "b2000001-0001-4001-8001-000000000004"
		)

		// Stable stopped maintenance is proven under lifecycleMu; an idle/held
		// lifecycle lock refuses route-changing writes without touching the DB.
		if err := (&ConfigService{}).SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("core still running in maintenance")
		}
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeBusy, _ := clientApplyStateParts(t, db)
		auditBeforeBusy := clientApplyAuditCount(t, db, "create", "")
		lifecycleMu.Lock()
		locked := true
		defer func() {
			if locked {
				lifecycleMu.Unlock()
			}
		}()
		busyPayload := clientApplyVLESSBody(t, "route-lifecycle-busy", uuidBusy, []uint{inbound.Id}, map[string]any{"outboundId": outA})
		if res, ce := svc.CreateClient(busyPayload, "admin"); res != nil || ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("route create while lifecycle busy = res:%+v ce:%+v, want DEPENDENCY_UNAVAILABLE", res, ce)
		}
		lifecycleMu.Unlock()
		locked = false
		stateAfterBusy, _ := clientApplyStateParts(t, db)
		if stateAfterBusy.Version != stateBeforeBusy.Version || len(stateAfterBusy.Pending) != 0 {
			t.Fatalf("lifecycle-busy rejection changed core state: before=%+v after=%+v", stateBeforeBusy, stateAfterBusy)
		}
		if atomic.LoadInt64(&LastUpdate) != 100 || clientApplyAuditCount(t, db, "create", "") != auditBeforeBusy {
			t.Fatal("lifecycle-busy rejection wrote LastUpdate/audit")
		}
		if busyRows := clientApplyTableCount(t, db.Model(&model.Client{}).Where("name = ?", "route-lifecycle-busy"), "lifecycle-busy client"); busyRows != 0 {
			t.Fatalf("lifecycle-busy rejection left a client row: %d", busyRows)
		}

		// Commit seam failure on a stopped route write must roll back the client,
		// binding, audit, pending version and release lifecycleMu for the next write.
		previousCommit := clientResourceCommit
		clientResourceCommit = func(tx *gorm.DB) error { return errors.New("injected route commit failure") }
		stateBeforeRouteCommit, _ := clientApplyStateParts(t, db)
		auditBeforeRouteCommit := clientApplyAuditCount(t, db, "create", "")
		atomic.StoreInt64(&LastUpdate, 100)
		commitFailPayload := clientApplyVLESSBody(t, "route-commit-fail", uuidBusy, []uint{inbound.Id}, map[string]any{"outboundId": outA})
		if res, ce := svc.CreateClient(commitFailPayload, "admin"); res != nil || ce == nil || ce.Code != "DB_ERROR" {
			clientResourceCommit = previousCommit
			t.Fatalf("route commit failure = res:%+v ce:%+v", res, ce)
		}
		clientResourceCommit = previousCommit
		stateAfterRouteCommit, _ := clientApplyStateParts(t, db)
		if stateAfterRouteCommit.Version != stateBeforeRouteCommit.Version || len(stateAfterRouteCommit.Pending) != 0 {
			t.Fatalf("route commit failure changed core state: before=%+v after=%+v", stateBeforeRouteCommit, stateAfterRouteCommit)
		}
		if atomic.LoadInt64(&LastUpdate) != 100 || clientApplyAuditCount(t, db, "create", "") != auditBeforeRouteCommit {
			t.Fatal("route commit failure changed LastUpdate/audit")
		}
		if n := clientApplyTableCount(t, db.Model(&model.Client{}).Where("name = ?", "route-commit-fail"), "route commit-fail client"); n != 0 {
			t.Fatalf("route commit failure left client rows: %d", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientEgressBinding{}), "route commit-fail bindings"); n != 0 {
			t.Fatalf("route commit failure left binding rows: %d", n)
		}

		// Stopped route write: persistent ReloadConfig pending version; no core
		// or identity side effects before startup.
		bound := clientApplyCreateVLESS(t, svc, "route-bound", uuidBound, []uint{inbound.Id}, map[string]any{"outboundId": outA})
		boundVer := clientApplyVersionString(t, bound.Apply, "pending")
		statePending, _ := clientApplyStateParts(t, db)
		if len(statePending.Pending) != 1 || statePending.Pending[0].Version != boundVer {
			t.Fatalf("stopped route pending tasks = %+v", statePending.Pending)
		}
		req := statePending.Pending[0].Req
		if !req.ReloadConfig || !req.IdentityChanged || !req.SyncLimits || fmt.Sprint(req.InboundIDs) != fmt.Sprint([]uint{inbound.Id}) {
			t.Fatalf("stopped route CoreApplyRequest = %+v", req)
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after stopped route create = %d, want > 100", got)
		}
		var binding model.ClientEgressBinding
		if err := db.Where("client_id = ?", bound.ID).First(&binding).Error; err != nil || binding.OutboundId != outA {
			t.Fatalf("stopped route binding = %+v err=%v", binding, err)
		}
		if corePtr.IsRunning() {
			t.Fatal("stopped route write started the core")
		}
		if _, ok := corePtr.ClientIdentities()["route-bound"]; ok {
			t.Fatal("stopped route write published identities before start")
		}

		// Plain unbound write while stopped is also pending with a version but no
		// ReloadConfig; both drain on maintenance-off startup.
		plain := clientApplyCreateVLESS(t, svc, "route-plain", uuidPlain, []uint{inbound.Id}, nil)
		plainVer := clientApplyVersionString(t, plain.Apply, "pending")
		statePending, _ = clientApplyStateParts(t, db)
		if len(statePending.Pending) != 2 {
			t.Fatalf("stopped pending tasks = %+v", statePending.Pending)
		}
		foundPlain := false
		for _, task := range statePending.Pending {
			if task.Version == plainVer {
				foundPlain = true
				if task.Req.ReloadConfig || len(task.Req.InboundIDs) != 1 || !task.Req.IdentityChanged || !task.Req.SyncLimits {
					t.Fatalf("plain stopped task request = %+v", task.Req)
				}
			}
		}
		if !foundPlain {
			t.Fatalf("plain pending task not found: %+v", statePending.Pending)
		}
		if err := (&ConfigService{}).SetMaintenance(false); err != nil {
			t.Fatalf("maintenance off: %v", err)
		}
		if !corePtr.IsRunning() {
			t.Fatal("core did not start on maintenance off")
		}
		clientApplyExpectIdleApplied(t, db, boundVer)
		clientApplyExpectIdleApplied(t, db, plainVer)
		if corePtr.ClientIdentities()["route-bound"] != uint64(bound.ID) || corePtr.ClientIdentities()["route-plain"] != uint64(plain.ID) {
			t.Fatalf("start identities = %+v", corePtr.ClientIdentities())
		}
		if rule, ok := clientApplyEffectiveRuleOutbound(t, "route-bound"); !ok || rule != "apply-route-a" {
			t.Fatalf("effective managed route for route-bound = %q ok=%v", rule, ok)
		}
		if got := clientApplyProbeLine(t, vlessPort, uuidBound, echoPort, "bound-route-probe"); got != "EXIT-A" {
			t.Fatalf("bound route reply = %q, want EXIT-A", got)
		}
		if hitsA.Load() != 1 || hitsB.Load() != 0 {
			t.Fatalf("bound route hits A/B = %d/%d, want 1/0", hitsA.Load(), hitsB.Load())
		}
		if got := clientApplyProbeLine(t, vlessPort, uuidPlain, echoPort, "plain-route-probe"); got != "plain-route-probe!" {
			t.Fatalf("unbound route reply = %q, want direct echo", got)
		}
		if hitsA.Load() != 1 || hitsB.Load() != 0 {
			t.Fatalf("unbound route leaked to mock exits A/B = %d/%d", hitsA.Load(), hitsB.Load())
		}

		// Running core: unchanged-binding edits and limits still work via normal
		// 05 without lifecycle rejection; bound traffic stays on the same exit.
		boxRunning := corePtr.GetInstance()
		boundSocks := startApplySmuxClient(t, vlessPort, uuidBound)
		boundLong := iv306aOpenSocks(t, boundSocks, echoPort)
		if got := clientApplyRawLine(t, boundLong, "bound-long-init"); got != "EXIT-A" {
			t.Fatalf("bound long init reply = %q", got)
		}
		if hitsA.Load() != 2 {
			t.Fatalf("hitsA after bound init = %d, want 2", hitsA.Load())
		}
		plainSocks := iv306aStartClientCore(t, vlessPort, uuidPlain)
		plainLong := iv306aOpenSocks(t, plainSocks, echoPort)
		plainLong.exchange(t, "plain-long-init")

		atomic.StoreInt64(&LastUpdate, 100)
		sameBind, ce := svc.PatchClient(bound.ID, json.RawMessage(fmt.Sprintf(`{"outboundId":%d,"remark":"bound-same-remark"}`, outA)), "admin")
		if ce != nil {
			t.Fatalf("same-binding patch: %+v", ce)
		}
		clientApplyVersionString(t, sameBind.Apply, "notRequired")
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after bound metadata = %d", got)
		}
		if got := clientApplyRawLine(t, boundLong, "bound-long-after-meta"); got != "EXIT-A" {
			t.Fatalf("bound long after meta reply = %q", got)
		}
		noopPatchBefore := clientApplyAuditCount(t, db, "patch", "")
		noopOutbound, ce := svc.PatchClient(bound.ID, json.RawMessage(fmt.Sprintf(`{"outboundId":%d}`, outA)), "admin")
		if ce != nil {
			t.Fatalf("same outbound explicit no-op: %+v", ce)
		}
		clientApplyVersionString(t, noopOutbound.Apply, "notRequired")
		noopInbound, ce := svc.PatchClient(bound.ID, json.RawMessage(fmt.Sprintf(`{"inbounds":[%d]}`, inbound.Id)), "admin")
		if ce != nil {
			t.Fatalf("same inbounds explicit no-op: %+v", ce)
		}
		clientApplyVersionString(t, noopInbound.Apply, "notRequired")
		if clientApplyAuditCount(t, db, "patch", "") != noopPatchBefore {
			t.Fatal("explicit no-op patch wrote audit rows")
		}
		limitPatch, ce := svc.PatchClient(bound.ID, json.RawMessage(`{"maxConns":2}`), "admin")
		if ce != nil {
			t.Fatalf("bound limits patch: %+v", ce)
		}
		boundLimitVer := clientApplyVersionString(t, limitPatch.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, boundLimitVer)
		if corePtr.GetInstance() != boxRunning {
			t.Fatal("bound limits patch reloaded the whole core")
		}
		if got := clientApplyRawLine(t, boundLong, "bound-long-after-limits"); got != "EXIT-A" {
			t.Fatalf("bound long after limits reply = %q", got)
		}
		plainLong.exchange(t, "plain-long-after-bound-edit")

		// Running route-changing writes must reject and roll back completely.
		stateBeforeReject, _ := clientApplyStateParts(t, db)
		auditPatchBefore := clientApplyAuditCount(t, db, "patch", "")
		auditCreateBefore := clientApplyAuditCount(t, db, "create", "")
		auditDeleteBefore := clientApplyAuditCount(t, db, "delete", "")
		atomic.StoreInt64(&LastUpdate, 100)
		beforeBound := v7ReloadClient(t, db, bound.ID)
		identityBefore := v7IdentitySnapshot()

		if res, ce := svc.PatchClient(bound.ID, json.RawMessage(fmt.Sprintf(`{"outboundId":%d}`, outB)), "admin"); res != nil || ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("running switch binding = res:%+v ce:%+v", res, ce)
		}
		if res, ce := svc.PatchClient(bound.ID, json.RawMessage(`{"name":"route-bound-renamed","desc":"must-rollback"}`), "admin"); res != nil || ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("running rename bound = res:%+v ce:%+v", res, ce)
		}
		if res, ce := svc.CreateClient(clientApplyVLESSBody(t, "route-new-bound", uuidNew, []uint{inbound.Id}, map[string]any{"outboundId": outB}), "admin"); res != nil || ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("running create bound = res:%+v ce:%+v", res, ce)
		}
		if res, ce := svc.DeleteClient(bound.ID, "admin"); res != nil || ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("running delete bound = res:%+v ce:%+v", res, ce)
		}

		afterBound := v7ReloadClient(t, db, bound.ID)
		if afterBound.Name != beforeBound.Name || afterBound.Desc != beforeBound.Desc || afterBound.Remark != beforeBound.Remark || afterBound.Enable != beforeBound.Enable || afterBound.MaxConns != beforeBound.MaxConns {
			t.Fatalf("rejected route writes changed bound client: before=%+v after=%+v", beforeBound, afterBound)
		}
		var bindingAfter model.ClientEgressBinding
		if err := db.Where("client_id = ?", bound.ID).First(&bindingAfter).Error; err != nil || bindingAfter.OutboundId != outA {
			t.Fatalf("rejected route writes changed binding: %+v err=%v", bindingAfter, err)
		}
		stateAfterReject, _ := clientApplyStateParts(t, db)
		if stateAfterReject.Version != stateBeforeReject.Version || len(stateAfterReject.Pending) != 0 {
			t.Fatalf("rejected route writes changed core state: before=%+v after=%+v", stateBeforeReject, stateAfterReject)
		}
		if atomic.LoadInt64(&LastUpdate) != 100 ||
			clientApplyAuditCount(t, db, "patch", "") != auditPatchBefore ||
			clientApplyAuditCount(t, db, "create", "") != auditCreateBefore ||
			clientApplyAuditCount(t, db, "delete", "") != auditDeleteBefore {
			t.Fatal("rejected running route writes changed LastUpdate or audit")
		}
		if fmt.Sprint(v7IdentitySnapshot()) != fmt.Sprint(identityBefore) {
			t.Fatalf("rejected running route writes changed identities: before=%v after=%v", identityBefore, v7IdentitySnapshot())
		}
		if newBoundRows := clientApplyTableCount(t, db.Model(&model.Client{}).Where("name IN ?", []string{"route-new-bound", "route-bound-renamed"}), "rejected route new client rows"); newBoundRows != 0 {
			t.Fatalf("rejected route writes created rows = %d", newBoundRows)
		}
		if got := clientApplyRawLine(t, boundLong, "bound-long-after-rejects"); got != "EXIT-A" {
			t.Fatalf("bound long after rejected changes = %q", got)
		}
		plainLong.exchange(t, "plain-long-after-rejects")
		if hitsB.Load() != 0 {
			t.Fatalf("bound traffic accidentally used mock B: %d", hitsB.Load())
		}

		hitsABeforeSwitch := hitsA.Load()
		hitsBBeforeSwitch := hitsB.Load()

		// Stopped switch binding: persists ReloadConfig; startup loads the new
		// route and real traffic uses the target mock exit, not the old tag/default.
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("stop before switch: %v", err)
		}
		atomic.StoreInt64(&LastUpdate, 100)
		switchRes, ce := svc.PatchClient(bound.ID, json.RawMessage(fmt.Sprintf(`{"outboundId":%d}`, outB)), "admin")
		if ce != nil {
			t.Fatalf("stopped switch binding: %+v", ce)
		}
		switchVer := clientApplyVersionString(t, switchRes.Apply, "pending")
		stateSwitch, _ := clientApplyStateParts(t, db)
		if len(stateSwitch.Pending) != 1 || stateSwitch.Pending[0].Version != switchVer || !stateSwitch.Pending[0].Req.ReloadConfig {
			t.Fatalf("stopped switch pending = %+v", stateSwitch.Pending)
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after stopped switch = %d", got)
		}
		var switchedBinding model.ClientEgressBinding
		if err := db.Where("client_id = ?", bound.ID).First(&switchedBinding).Error; err != nil || switchedBinding.OutboundId != outB {
			t.Fatalf("stopped switch binding = %+v err=%v", switchedBinding, err)
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("start after stopped switch: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, switchVer)
		clientApplyExpectResultState(t, switchVer, "applied")
		if rule, ok := clientApplyEffectiveRuleOutbound(t, "route-bound"); !ok || rule != "apply-route-b" {
			t.Fatalf("effective switched managed route = %q ok=%v", rule, ok)
		}
		if got := clientApplyProbeLine(t, vlessPort, uuidBound, echoPort, "bound-switch-probe"); got != "EXIT-B" {
			t.Fatalf("switched bound reply = %q, want EXIT-B", got)
		}
		if hitsB.Load() != hitsBBeforeSwitch+1 || hitsA.Load() != hitsABeforeSwitch {
			t.Fatalf("switch hits A/B = %d/%d, want A=%d B=%d", hitsA.Load(), hitsB.Load(), hitsABeforeSwitch, hitsBBeforeSwitch+1)
		}
		if got := clientApplyProbeLine(t, vlessPort, uuidPlain, echoPort, "plain-after-switch"); got != "plain-after-switch!" {
			t.Fatalf("plain after switch = %q", got)
		}

		// Stopped rename of a bound client: managed auth_user rule must move to
		// the new name on startup and old name must no longer route to mock B.
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("stop before bound rename: %v", err)
		}
		renameBound, ce := svc.PatchClient(bound.ID, json.RawMessage(`{"name":"route-bound-renamed"}`), "admin")
		if ce != nil {
			t.Fatalf("stopped bound rename: %+v", ce)
		}
		renameBoundVer := clientApplyVersionString(t, renameBound.Apply, "pending")
		stateRename, _ := clientApplyStateParts(t, db)
		if len(stateRename.Pending) != 1 || stateRename.Pending[0].Version != renameBoundVer {
			t.Fatalf("stopped bound rename pending = %+v", stateRename.Pending)
		}
		renameReq := stateRename.Pending[0].Req
		if !renameReq.ReloadConfig || !renameReq.IdentityChanged || fmt.Sprint(renameReq.InboundIDs) != fmt.Sprint([]uint{inbound.Id}) {
			t.Fatalf("stopped bound rename request = %+v", renameReq)
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("start after bound rename: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, renameBoundVer)
		clientApplyExpectResultState(t, renameBoundVer, "applied")
		if rule, ok := clientApplyEffectiveRuleOutbound(t, "route-bound-renamed"); !ok || rule != "apply-route-b" {
			t.Fatalf("renamed bound managed route = %q ok=%v", rule, ok)
		}
		if _, ok := clientApplyEffectiveRuleOutbound(t, "route-bound"); ok {
			t.Fatal("old bound name managed rule survived rename restart")
		}
		if corePtr.ClientIdentities()["route-bound-renamed"] != uint64(bound.ID) {
			t.Fatalf("renamed bound identity = %+v", corePtr.ClientIdentities())
		}
		hitsBBeforeRenameProbe := hitsB.Load()
		if got := clientApplyProbeLine(t, vlessPort, uuidBound, echoPort, "bound-renamed-probe"); got != "EXIT-B" {
			t.Fatalf("renamed bound reply = %q, want EXIT-B", got)
		}
		if hitsB.Load() != hitsBBeforeRenameProbe+1 {
			t.Fatalf("renamed bound mock B hits = %d, want %d", hitsB.Load(), hitsBBeforeRenameProbe+1)
		}
		if got := clientApplyProbeLine(t, vlessPort, uuidPlain, echoPort, "plain-after-rename-bound"); got != "plain-after-rename-bound!" {
			t.Fatalf("plain after bound rename = %q", got)
		}

		// Stop core, then delete the bound client: actual route cleanup registers
		// ReloadConfig pending with affected inbound/identity/limit intent; restart
		// loads the cleaned config without the old route/outbound credential.
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("stop core: %v", err)
		}
		atomic.StoreInt64(&LastUpdate, 100)
		hitsBBeforeDelete := hitsB.Load()
		delBound, ce := svc.DeleteClient(bound.ID, "admin")
		if ce != nil {
			t.Fatalf("stopped delete bound: %+v", ce)
		}
		delBoundVer := clientApplyVersionString(t, delBound.Apply, "pending")
		stateDel, _ := clientApplyStateParts(t, db)
		if len(stateDel.Pending) != 1 || stateDel.Pending[0].Version != delBoundVer {
			t.Fatalf("stopped delete bound pending = %+v", stateDel.Pending)
		}
		delReq := stateDel.Pending[0].Req
		if !delReq.ReloadConfig || !delReq.IdentityChanged || !delReq.SyncLimits || fmt.Sprint(delReq.InboundIDs) != fmt.Sprint([]uint{inbound.Id}) {
			t.Fatalf("stopped delete bound CoreApplyRequest = %+v", delReq)
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after stopped delete bound = %d", got)
		}
		var bindingGone model.ClientEgressBinding
		if err := db.Where("client_id = ?", bound.ID).First(&bindingGone).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("stopped delete left binding: %+v err=%v", bindingGone, err)
		}
		if outBLive := clientApplyTableCount(t, db.Model(&model.Outbound{}).Where("id = ?", outB), "kept/removed outbound B rows"); outBLive != 0 {
			t.Fatalf("stopped delete left unbound exclusive outbound B rows=%d", outBLive)
		}
		if clientApplyAuditCount(t, db, "delete", "route-bound-renamed") != auditDeleteBefore+1 {
			t.Fatal("stopped delete bound audit missing")
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("start after stopped delete bound: %v", err)
		}
		if !corePtr.IsRunning() {
			t.Fatal("core did not start after stopped delete bound")
		}
		clientApplyExpectIdleApplied(t, db, delBoundVer)
		clientApplyExpectResultState(t, delBoundVer, "applied")
		if _, ok := corePtr.ClientIdentities()["route-bound-renamed"]; ok {
			t.Fatalf("deleted bound identity survived restart: %+v", corePtr.ClientIdentities())
		}
		if _, ok := clientApplyEffectiveRuleOutbound(t, "route-bound-renamed"); ok {
			t.Fatal("deleted bound managed route survived restart")
		}
		clientApplyRejectNewMuxCredential(t, vlessPort, uuidBound, echoPort, "deleted bound credential after cleanup restart")
		if got := clientApplyProbeLine(t, vlessPort, uuidPlain, echoPort, "plain-after-delete-bound"); got != "plain-after-delete-bound!" {
			t.Fatalf("plain direct route after cleanup = %q", got)
		}
		if hitsB.Load() != hitsBBeforeDelete {
			t.Fatalf("deleted bound route hit mock B after cleanup: %d -> %d", hitsBBeforeDelete, hitsB.Load())
		}
	})
}

func TestClientResourceApplyPrevalidationAndCommitFailureRollback(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		const (
			uuidBob   = "c3000001-0001-4001-8001-000000000001"
			uuidAlice = "c3000001-0001-4001-8001-000000000002"
		)
		bob := clientApplyCreateVLESS(t, svc, "apply-bob", uuidBob, []uint{inbound.Id}, nil)
		bobVer := clientApplyVersionString(t, bob.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, bobVer)
		bobLong, _ := clientApplyOpenSmuxStream(t, port, uuidBob, echoPort, "bob-init")
		iv306aWaitSession(t, corePtr, "apply-bob", uint64(bob.ID))
		boxBefore := corePtr.GetInstance()

		// Pre-validation failure: corrupt an inbound row only in DB so the
		// transaction's core validation rejects before commit; nothing persists
		// and the running core keeps serving bob.
		var original model.Inbound
		if err := db.First(&original, inbound.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("type", "not-a-protocol").Error; err != nil {
			t.Fatal(err)
		}
		snapBeforePre := clientApplySnapshot(t, db)
		stateBeforePre, _ := clientApplyStateParts(t, db)
		atomic.StoreInt64(&LastUpdate, 100)
		auditBeforePre := clientApplyAuditCount(t, db, "create", "")
		identityBeforePre := v7IdentitySnapshot()
		preRes, ce := svc.CreateClient(clientApplyVLESSBody(t, "apply-prevalidate", uuidAlice, []uint{inbound.Id}, nil), "admin")
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("type", original.Type).Error; err != nil {
			t.Fatal(err)
		}
		if preRes != nil || ce == nil || ce.Code != "CONFIG_INVALID" {
			t.Fatalf("prevalidation failure = res:%+v ce:%+v, want CONFIG_INVALID", preRes, ce)
		}
		clientApplySnapshotEqual(t, snapBeforePre, clientApplySnapshot(t, db), "prevalidation failure")
		stateAfterPre, _ := clientApplyStateParts(t, db)
		if stateAfterPre.Version != stateBeforePre.Version || len(stateAfterPre.Pending) != 0 {
			t.Fatalf("prevalidation failure changed core state: before=%+v after=%+v", stateBeforePre, stateAfterPre)
		}
		if atomic.LoadInt64(&LastUpdate) != 100 || clientApplyAuditCount(t, db, "create", "") != auditBeforePre {
			t.Fatal("prevalidation failure changed LastUpdate/audit")
		}
		if fmt.Sprint(v7IdentitySnapshot()) != fmt.Sprint(identityBeforePre) {
			t.Fatalf("prevalidation failure changed identities: before=%v after=%v", identityBeforePre, v7IdentitySnapshot())
		}
		if n := clientApplyTableCount(t, db.Model(&model.Client{}).Where("name = ?", "apply-prevalidate"), "prevalidation client rows"); n != 0 {
			t.Fatalf("prevalidation failure left client rows: %d", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientInbound{}).Where("client_id NOT IN (SELECT id FROM clients)"), "orphan client_inbounds after prevalidation"); n != 0 {
			t.Fatalf("prevalidation failure left orphan relation rows: %d", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientUsage{}).Where("client_id NOT IN (SELECT id FROM clients)"), "orphan client_usage after prevalidation"); n != 0 {
			t.Fatalf("prevalidation failure left orphan usage rows: %d", n)
		}
		bobLong.exchange(t, "bob-after-prevalidation-failure")
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("prevalidation failure replaced the running core box")
		}
		// Restoring the fixture lets the same write succeed cleanly.
		retryCreate := clientApplyCreateVLESS(t, svc, "apply-prevalidate", uuidAlice, []uint{inbound.Id}, nil)
		retryVer := clientApplyVersionString(t, retryCreate.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, retryVer)
		retryLong, _ := clientApplyOpenSmuxStream(t, port, uuidAlice, echoPort, "alice-after-prevalidation")
		defer retryLong.conn.Close()
		bobLong.exchange(t, "bob-after-retry-create")

		// Commit seam failure on create/patch/delete leaves no business/audit/
		// version/LastUpdate/auth side effects and keeps live authorization.
		previousCommit := clientResourceCommit
		defer func() { clientResourceCommit = previousCommit }()
		clientResourceCommit = func(tx *gorm.DB) error { return errors.New("injected client resource commit failure") }
		snapBeforeCommit := clientApplySnapshot(t, db)
		stateBeforeCommit, _ := clientApplyStateParts(t, db)
		atomic.StoreInt64(&LastUpdate, 100)
		auditCreateBeforeCommit := clientApplyAuditCount(t, db, "create", "")
		auditPatchBeforeCommit := clientApplyAuditCount(t, db, "patch", "")
		auditDeleteBeforeCommit := clientApplyAuditCount(t, db, "delete", "")
		identityBeforeCommit := v7IdentitySnapshot()
		beforeBob := v7ReloadClient(t, db, bob.ID)

		if res, ce := svc.CreateClient(clientApplyVLESSBody(t, "apply-commit-fail", "c3000001-0001-4001-8001-000000000009", []uint{inbound.Id}, nil), "admin"); res != nil || ce == nil || ce.Code != "DB_ERROR" {
			t.Fatalf("commit-fail create = res:%+v ce:%+v", res, ce)
		}
		if res, ce := svc.PatchClient(bob.ID, json.RawMessage(`{"enable":false,"remark":"commit-fail"}`), "admin"); res != nil || ce == nil || ce.Code != "DB_ERROR" {
			t.Fatalf("commit-fail patch = res:%+v ce:%+v", res, ce)
		}
		if res, ce := svc.DeleteClient(bob.ID, "admin"); res != nil || ce == nil || ce.Code != "DB_ERROR" {
			t.Fatalf("commit-fail delete = res:%+v ce:%+v", res, ce)
		}
		clientResourceCommit = previousCommit

		clientApplySnapshotEqual(t, snapBeforeCommit, clientApplySnapshot(t, db), "commit failure rollback")
		stateAfterCommit, _ := clientApplyStateParts(t, db)
		if stateAfterCommit.Version != stateBeforeCommit.Version || len(stateAfterCommit.Pending) != 0 {
			t.Fatalf("commit failure changed core state: before=%+v after=%+v", stateBeforeCommit, stateAfterCommit)
		}
		if atomic.LoadInt64(&LastUpdate) != 100 ||
			clientApplyAuditCount(t, db, "create", "") != auditCreateBeforeCommit ||
			clientApplyAuditCount(t, db, "patch", "") != auditPatchBeforeCommit ||
			clientApplyAuditCount(t, db, "delete", "") != auditDeleteBeforeCommit {
			t.Fatal("commit failure changed LastUpdate/audit")
		}
		if fmt.Sprint(v7IdentitySnapshot()) != fmt.Sprint(identityBeforeCommit) {
			t.Fatalf("commit failure changed identities: before=%v after=%v", identityBeforeCommit, v7IdentitySnapshot())
		}
		afterBob := v7ReloadClient(t, db, bob.ID)
		if afterBob.Enable != beforeBob.Enable || afterBob.Remark != beforeBob.Remark {
			t.Fatalf("commit failure changed bob: before=%+v after=%+v", beforeBob, afterBob)
		}
		if commitFailRows := clientApplyTableCount(t, db.Model(&model.Client{}).Where("name = ?", "apply-commit-fail"), "commit-fail created client"); commitFailRows != 0 {
			t.Fatalf("commit failure left created client rows: %d", commitFailRows)
		}
		bobLong.exchange(t, "bob-after-commit-failures")
		if ok, _ := tryOpenSocks(t, startApplySmuxClient(t, port, uuidBob), echoPort); !ok {
			t.Fatal("bob credential failed after commit failures")
		}
		retryLong.exchange(t, "alice-after-commit-failures")
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("commit failure replaced the running core box")
		}
	})
}

func TestClientResourceApplyDeleteLegacyRouteCleanupGuard(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		const uuidLegacy = "e5000001-0001-4001-8001-000000000001"
		legacy := clientApplyCreateVLESS(t, svc, "legacy-route-client", uuidLegacy, []uint{inbound.Id}, nil)
		legacyVer := clientApplyVersionString(t, legacy.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, legacyVer)
		rootConn, _ := clientApplyOpenSmuxStream(t, port, uuidLegacy, echoPort, "legacy-init")
		defer rootConn.conn.Close()

		// Seed a legacy generated route/outbound pair in stored config without a
		// current binding row. DeleteClients will remove it (changed=true), and the
		// route guard must judge the real transaction state, not only input fields
		// or changed.
		outbound := &model.Outbound{Type: "socks", Tag: "out-legacy-route-client", Options: json.RawMessage(`{"server":"127.0.0.1","server_port":1}`)}
		if err := db.Create(outbound).Error; err != nil {
			t.Fatal(err)
		}
		var setting model.Setting
		if err := db.Where("key = ?", "config").Limit(1).Find(&setting).Error; err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(setting.Value), &cfg); err != nil {
			t.Fatalf("parse stored config: %v", err)
		}
		route, _ := cfg["route"].(map[string]any)
		if route == nil {
			route = map[string]any{"final": "direct"}
		}
		rules, _ := route["rules"].([]any)
		rules = append(rules, map[string]any{"auth_user": []string{"legacy-route-client"}, "action": "route", "outbound": "out-legacy-route-client"})
		route["rules"] = rules
		cfg["route"] = route
		encoded, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encoded)).Error; err != nil {
			t.Fatal(err)
		}

		stateBefore, _ := clientApplyStateParts(t, db)
		auditDeleteBefore := clientApplyAuditCount(t, db, "delete", "")
		atomic.StoreInt64(&LastUpdate, 100)
		if res, ce := svc.DeleteClient(legacy.ID, "admin"); res != nil || ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("running legacy route delete = res:%+v ce:%+v", res, ce)
		}
		if n := clientApplyTableCount(t, db.Model(&model.Client{}).Where("id = ?", legacy.ID), "legacy route client after reject"); n != 1 {
			t.Fatalf("running legacy route delete removed client rows=%d", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.Outbound{}).Where("id = ?", outbound.Id), "legacy route outbound after reject"); n != 1 {
			t.Fatalf("running legacy route delete removed outbound rows=%d", n)
		}
		if !strings.Contains(clientApplyStoredRoute(t, db), "out-legacy-route-client") {
			t.Fatal("running legacy route delete removed stored route rule")
		}
		stateAfter, _ := clientApplyStateParts(t, db)
		if stateAfter.Version != stateBefore.Version || len(stateAfter.Pending) != 0 || atomic.LoadInt64(&LastUpdate) != 100 || clientApplyAuditCount(t, db, "delete", "") != auditDeleteBefore {
			t.Fatal("running legacy route delete changed state/LastUpdate/audit")
		}
		rootConn.exchange(t, "legacy-after-reject")

		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("stop core: %v", err)
		}
		atomic.StoreInt64(&LastUpdate, 100)
		delRes, ce := svc.DeleteClient(legacy.ID, "admin")
		if ce != nil {
			t.Fatalf("stopped legacy route delete: %+v", ce)
		}
		delVer := clientApplyVersionString(t, delRes.Apply, "pending")
		stateDel, _ := clientApplyStateParts(t, db)
		if len(stateDel.Pending) != 1 || stateDel.Pending[0].Version != delVer || !stateDel.Pending[0].Req.ReloadConfig {
			t.Fatalf("stopped legacy route delete pending = %+v", stateDel.Pending)
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after stopped legacy route delete = %d", got)
		}
		if strings.Contains(clientApplyStoredRoute(t, db), "out-legacy-route-client") {
			t.Fatal("stopped legacy route delete kept stored route rule")
		}
		if n := clientApplyTableCount(t, db.Model(&model.Outbound{}).Where("id = ?", outbound.Id), "legacy route outbound after stopped delete"); n != 0 {
			t.Fatalf("stopped legacy route delete kept outbound rows=%d", n)
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("start after legacy route delete: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, delVer)
		clientApplyExpectResultState(t, delVer, "applied")
		clientApplyRejectNewMuxCredential(t, port, uuidLegacy, echoPort, "deleted legacy route credential after restart")
	})
}

func TestClientResourceApplyDeleteBindingKeepsReferencedOutbound(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, _ := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		const uuidBound = "a7000001-0001-4001-8001-000000000001"
		outboundID := clientApplyCreateOutbound(t, "keep-bound-out", 1, "u", "p")
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("stop before bound fixture create: %v", err)
		}
		bound := clientApplyCreateVLESS(t, svc, "bound-keep-out", uuidBound, []uint{inbound.Id}, map[string]any{"outboundId": outboundID})
		boundVer := clientApplyVersionString(t, bound.Apply, "pending")
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("start bound fixture: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, boundVer)

		// Make the stored base config reference the bound outbound as route.final
		// (legacy/manual snapshot fixture): deleting the binding must still be
		// recognized as a route change and guarded even though cleanup keeps the
		// outbound row.
		var setting model.Setting
		if err := db.Where("key = ?", "config").Limit(1).Find(&setting).Error; err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(setting.Value), &cfg); err != nil {
			t.Fatal(err)
		}
		route, _ := cfg["route"].(map[string]any)
		if route == nil {
			route = map[string]any{}
		}
		route["final"] = "keep-bound-out"
		cfg["route"] = route
		encoded, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encoded)).Error; err != nil {
			t.Fatal(err)
		}

		boxBefore := corePtr.GetInstance()
		stateBefore, _ := clientApplyStateParts(t, db)
		auditDeleteBefore := clientApplyAuditCount(t, db, "delete", "bound-keep-out")
		identityBefore := v7IdentitySnapshot()
		atomic.StoreInt64(&LastUpdate, 100)
		if res, ce := svc.DeleteClient(bound.ID, "admin"); res != nil || ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("running delete bound kept outbound = res:%+v ce:%+v", res, ce)
		}
		if n := clientApplyTableCount(t, db.Model(&model.Client{}).Where("id = ?", bound.ID), "client after rejected kept-outbound delete"); n != 1 {
			t.Fatalf("rejected kept-outbound delete client rows = %d", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientEgressBinding{}).Where("client_id = ? AND outbound_id = ?", bound.ID, outboundID), "binding after rejected kept-outbound delete"); n != 1 {
			t.Fatalf("rejected kept-outbound delete binding rows = %d", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.Outbound{}).Where("id = ?", outboundID), "outbound after rejected kept-outbound delete"); n != 1 {
			t.Fatalf("rejected kept-outbound delete outbound rows = %d", n)
		}
		if !strings.Contains(clientApplyStoredRoute(t, db), "keep-bound-out") {
			t.Fatal("rejected kept-outbound delete removed stored route.final reference")
		}
		stateAfter, _ := clientApplyStateParts(t, db)
		if stateAfter.Version != stateBefore.Version || len(stateAfter.Pending) != 0 ||
			atomic.LoadInt64(&LastUpdate) != 100 ||
			clientApplyAuditCount(t, db, "delete", "bound-keep-out") != auditDeleteBefore ||
			fmt.Sprint(v7IdentitySnapshot()) != fmt.Sprint(identityBefore) ||
			corePtr.GetInstance() != boxBefore {
			t.Fatal("rejected kept-outbound delete changed state/LastUpdate/audit/identity/core")
		}

		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("stop before kept-outbound delete: %v", err)
		}
		atomic.StoreInt64(&LastUpdate, 100)
		delRes, ce := svc.DeleteClient(bound.ID, "admin")
		if ce != nil {
			t.Fatalf("stopped delete bound kept outbound: %+v", ce)
		}
		delVer := clientApplyVersionString(t, delRes.Apply, "pending")
		stateDel, _ := clientApplyStateParts(t, db)
		if len(stateDel.Pending) != 1 || stateDel.Pending[0].Version != delVer || !stateDel.Pending[0].Req.ReloadConfig {
			t.Fatalf("stopped kept-outbound delete pending = %+v", stateDel.Pending)
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after stopped kept-outbound delete = %d", got)
		}
		if n := clientApplyTableCount(t, db.Model(&model.Client{}).Where("id = ?", bound.ID), "client after stopped kept-outbound delete"); n != 0 {
			t.Fatalf("stopped kept-outbound delete left client rows = %d", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", bound.ID), "binding after stopped kept-outbound delete"); n != 0 {
			t.Fatalf("stopped kept-outbound delete left binding rows = %d", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.Outbound{}).Where("id = ?", outboundID), "kept outbound rows after delete"); n != 1 {
			t.Fatalf("kept outbound rows = %d, want 1", n)
		}
		if !strings.Contains(clientApplyStoredRoute(t, db), "keep-bound-out") {
			t.Fatal("kept-outbound delete lost stored route.final reference")
		}
		if clientApplyAuditCount(t, db, "delete", "bound-keep-out") != auditDeleteBefore+1 {
			t.Fatal("stopped kept-outbound delete audit missing")
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("start after kept-outbound delete: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, delVer)
		clientApplyExpectResultState(t, delVer, "applied")
		if _, ok := corePtr.ClientIdentities()["bound-keep-out"]; ok {
			t.Fatalf("kept-outbound deleted identity survived restart: %+v", corePtr.ClientIdentities())
		}
		if n := clientApplyTableCount(t, db.Model(&model.Outbound{}).Where("id = ?", outboundID), "kept outbound after restart"); n != 1 {
			t.Fatalf("kept outbound after restart rows = %d", n)
		}
	})
}

func TestClientResourceApplyPostCommitFailureRetry(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		const (
			uuidBob   = "d4000001-0001-4001-8001-000000000001"
			uuidAlice = "d4000001-0001-4001-8001-000000000002"
			uuidCarol = "d4000001-0001-4001-8001-000000000003"
		)
		bob := clientApplyCreateVLESS(t, svc, "apply-bob", uuidBob, []uint{inbound.Id}, nil)
		bobVer := clientApplyVersionString(t, bob.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, bobVer)
		alice := clientApplyCreateVLESS(t, svc, "apply-alice", uuidAlice, []uint{inbound.Id}, nil)
		aliceVer := clientApplyVersionString(t, alice.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, aliceVer)
		bobLong, _ := clientApplyOpenSmuxStream(t, port, uuidBob, echoPort, "bob-init")
		aliceLong, _ := clientApplyOpenSmuxStream(t, port, uuidAlice, echoPort, "alice-init")
		iv306aWaitSession(t, corePtr, "apply-bob", uint64(bob.ID))
		iv306aWaitSession(t, corePtr, "apply-alice", uint64(alice.ID))

		// Post-commit apply failure on DELETE: business commit stays, apply is
		// reported failed with its committed version, actual ID revocation still
		// runs, and retry reconciles applied without duplicating audit.
		auditDeleteBefore := clientApplyAuditCount(t, db, "delete", "apply-alice")
		atomic.StoreInt64(&LastUpdate, 100)
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "revoke_client_sessions" {
				return errors.New("injected revoke hook failure")
			}
			return nil
		}
		delRes, ce := svc.DeleteClient(alice.ID, "admin")
		if ce != nil {
			coreApplyApplyHook = nil
			t.Fatalf("delete with apply failure returned business error: %+v", ce)
		}
		delVer := clientApplyVersionString(t, delRes.Apply, "failed")
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("committed delete apply failure did not update LastUpdate: %d", got)
		}
		clientApplyExpectResultState(t, delVer, "failed")
		stateFailed, _ := clientApplyStateParts(t, db)
		if len(stateFailed.Pending) != 1 || stateFailed.Pending[0].Version != delVer {
			t.Fatalf("failed delete pending = %+v", stateFailed.Pending)
		}
		if clientApplyAuditCount(t, db, "delete", "apply-alice") != auditDeleteBefore+1 {
			t.Fatal("failed delete lost committed audit")
		}
		if err := db.First(&model.Client{}, alice.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("failed delete rolled back business row: %v", err)
		}
		clientApplyAssertEstablishedStreamClosed(t, aliceLong, "alice-after-failed-delete", "alice stream after failed delete apply")
		clientApplyRejectNewMuxCredential(t, port, uuidAlice, echoPort, "old credential after failed delete apply")
		bobLong.exchange(t, "bob-after-failed-delete")
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("RetryCoreApply after failed delete = %+v err=%v", retried, err)
		}
		clientApplyExpectIdleApplied(t, db, delVer)
		clientApplyExpectResultState(t, delVer, "applied")
		if clientApplyAuditCount(t, db, "delete", "apply-alice") != auditDeleteBefore+1 {
			t.Fatal("delete retry duplicated audit")
		}
		clientApplyRejectNewMuxCredential(t, port, uuidAlice, echoPort, "deleted credential after retry")
		bobLong.exchange(t, "bob-after-delete-retry")

		// Post-commit apply failure on PATCH disable: committed disabled state is
		// visible as failed+version, old access is revoked, retry reconciles.
		carol := clientApplyCreateVLESS(t, svc, "apply-carol", uuidCarol, []uint{inbound.Id}, nil)
		carolVer := clientApplyVersionString(t, carol.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, carolVer)
		carolLong, _ := clientApplyOpenSmuxStream(t, port, uuidCarol, echoPort, "carol-init")
		auditPatchBefore := clientApplyAuditCount(t, db, "patch", "apply-carol")
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "revoke_client_sessions" {
				return errors.New("injected revoke hook failure")
			}
			return nil
		}
		disableRes, ce := svc.PatchClient(carol.ID, json.RawMessage(`{"enable":false}`), "admin")
		if ce != nil {
			coreApplyApplyHook = nil
			t.Fatalf("disable with apply failure returned business error: %+v", ce)
		}
		disableVer := clientApplyVersionString(t, disableRes.Apply, "failed")
		clientApplyExpectResultState(t, disableVer, "failed")
		if clientApplyAuditCount(t, db, "patch", "apply-carol") != auditPatchBefore+1 {
			t.Fatal("failed disable lost committed audit")
		}
		if got := v7ReloadClient(t, db, carol.ID); got.Enable {
			t.Fatal("failed disable did not keep committed disabled state")
		}
		clientApplyAssertEstablishedStreamClosed(t, carolLong, "carol-after-failed-disable", "carol stream after failed disable apply")
		clientApplyRejectNewMuxCredential(t, port, uuidCarol, echoPort, "disabled credential after failed apply")
		bobLong.exchange(t, "bob-after-failed-disable")
		coreApplyApplyHook = nil
		retried, err = RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("RetryCoreApply after failed disable = %+v err=%v", retried, err)
		}
		clientApplyExpectIdleApplied(t, db, disableVer)
		clientApplyExpectResultState(t, disableVer, "applied")
		if got := v7ReloadClient(t, db, carol.ID); got.Enable {
			t.Fatal("disable retry re-enabled client")
		}
		bobLong.exchange(t, "bob-after-disable-retry")
		if corePtr.GetInstance() == nil {
			t.Fatal("core box lost after apply failure retry")
		}
	})
}

func TestClientResourceApplyCommitAckLostUncertainReconcile(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		previousCommit := clientResourceCommit
		t.Cleanup(func() { clientResourceCommit = previousCommit })
		lostAck := func(tx *gorm.DB) error {
			if err := tx.Commit().Error; err != nil {
				return err
			}
			return errors.New("injected lost commit acknowledgement")
		}
		const (
			uuidBob   = "f6000001-0001-4001-8001-000000000001"
			uuidAlice = "f6000001-0001-4001-8001-000000000002"
			uuidCarol = "f6000001-0001-4001-8001-000000000003"
			uuidBound = "f6000001-0001-4001-8001-000000000004"
		)
		bob := clientApplyCreateVLESS(t, svc, "apply-bob", uuidBob, []uint{inbound.Id}, nil)
		bobVer := clientApplyVersionString(t, bob.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, bobVer)
		bobLong, _ := clientApplyOpenSmuxStream(t, port, uuidBob, echoPort, "bob-init")
		iv306aWaitSession(t, corePtr, "apply-bob", uint64(bob.ID))
		boxBefore := corePtr.GetInstance()

		// Real commit succeeded, but the commit acknowledgement is lost. The
		// caller must get COMMIT_UNCERTAIN (never safe-to-retry DB_ERROR, never
		// success); the committed write/version/audit exist but are not published.
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeCreate, _ := clientApplyStateParts(t, db)
		auditCreateBefore := clientApplyAuditCount(t, db, "create", "apply-uncertain-alice")
		clientResourceCommit = lostAck
		createRes, ce := svc.CreateClient(clientApplyVLESSBody(t, "apply-uncertain-alice", uuidAlice, []uint{inbound.Id}, nil), "admin")
		clientResourceCommit = previousCommit
		if createRes != nil || ce == nil || ce.Code != "COMMIT_UNCERTAIN" {
			t.Fatalf("lost-ack create = res:%+v ce:%+v, want COMMIT_UNCERTAIN", createRes, ce)
		}
		if strings.Contains(strings.ToLower(ce.Message), "no changes were committed") || strings.Contains(ce.Message, "injected") {
			t.Fatalf("lost-ack create message is unsafe or leaks internals: %q", ce.Message)
		}
		if got := atomic.LoadInt64(&LastUpdate); got != 100 {
			t.Fatalf("lost-ack create forged LastUpdate = %d, want 100", got)
		}
		var storedAlice model.Client
		if err := db.Where("name = ?", "apply-uncertain-alice").First(&storedAlice).Error; err != nil {
			t.Fatalf("committed client missing after lost ack: %v", err)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientInbound{}).Where("client_id = ?", storedAlice.Id), "relations after lost-ack create"); n != 1 {
			t.Fatalf("lost-ack create relations = %d, want 1", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientUsage{}).Where("client_id = ?", storedAlice.Id), "usage after lost-ack create"); n != 1 {
			t.Fatalf("lost-ack create usage = %d, want 1", n)
		}
		if n := clientApplyAuditCount(t, db, "create", "apply-uncertain-alice"); n != auditCreateBefore+1 {
			t.Fatalf("lost-ack create audit = %d, want %d", n, auditCreateBefore+1)
		}
		stateCreate, _ := clientApplyStateParts(t, db)
		if stateCreate.Version != stateBeforeCreate.Version+1 || len(stateCreate.Pending) != 1 || stateCreate.Pending[0].Version != stateCreate.Version {
			t.Fatalf("lost-ack create core state = version:%d pending:%+v (before=%d)", stateCreate.Version, stateCreate.Pending, stateBeforeCreate.Version)
		}
		createVersion := stateCreate.Pending[0].Version
		if _, ok := corePtr.ClientIdentities()["apply-uncertain-alice"]; ok {
			t.Fatal("lost-ack create directly published identity")
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("lost-ack create replaced the core box")
		}
		clientApplyRejectNewMuxCredential(t, port, uuidAlice, echoPort, "lost-ack create authorization before reconciliation")
		bobLong.exchange(t, "bob-after-lost-ack-create")
		// Watchdog/StartCore reconciles the persisted pending task; no duplicate
		// write/audit is produced and LastUpdate stays unconfirmed rather than forged.
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore reconcile lost-ack create: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, createVersion)
		clientApplyExpectResultState(t, createVersion, "applied")
		if corePtr.ClientIdentities()["apply-uncertain-alice"] != uint64(storedAlice.Id) {
			t.Fatalf("identity after lost-ack create reconcile = %+v", corePtr.ClientIdentities())
		}
		aliceLong, _ := clientApplyOpenSmuxStream(t, port, uuidAlice, echoPort, "alice-after-lost-ack-reconcile")
		if n := clientApplyTableCount(t, db.Model(&model.Client{}).Where("name = ?", "apply-uncertain-alice"), "client count after reconcile"); n != 1 {
			t.Fatalf("lost-ack create duplicated clients: %d", n)
		}
		if n := clientApplyAuditCount(t, db, "create", "apply-uncertain-alice"); n != auditCreateBefore+1 {
			t.Fatalf("lost-ack create reconcile duplicated audit: %d", n)
		}
		if got := atomic.LoadInt64(&LastUpdate); got != 100 {
			t.Fatalf("lost-ack create reconcile forged LastUpdate = %d, want 100", got)
		}
		bobLong.exchange(t, "bob-after-lost-ack-create-reconcile")

		// Lost ack on PATCH disable: committed disabled state, pending version,
		// old authorization stays until RetryCoreApply reconciles.
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforePatch, _ := clientApplyStateParts(t, db)
		auditPatchBefore := clientApplyAuditCount(t, db, "patch", "apply-uncertain-alice")
		clientResourceCommit = lostAck
		patchRes, ce := svc.PatchClient(storedAlice.Id, json.RawMessage(`{"enable":false}`), "admin")
		clientResourceCommit = previousCommit
		if patchRes != nil || ce == nil || ce.Code != "COMMIT_UNCERTAIN" {
			t.Fatalf("lost-ack patch = res:%+v ce:%+v, want COMMIT_UNCERTAIN", patchRes, ce)
		}
		if got := atomic.LoadInt64(&LastUpdate); got != 100 {
			t.Fatalf("lost-ack patch forged LastUpdate = %d", got)
		}
		if got := v7ReloadClient(t, db, storedAlice.Id); got.Enable {
			t.Fatal("lost-ack patch did not commit disabled state")
		}
		if n := clientApplyAuditCount(t, db, "patch", "apply-uncertain-alice"); n != auditPatchBefore+1 {
			t.Fatalf("lost-ack patch audit = %d, want %d", n, auditPatchBefore+1)
		}
		statePatch, _ := clientApplyStateParts(t, db)
		if statePatch.Version != stateBeforePatch.Version+1 || len(statePatch.Pending) != 1 {
			t.Fatalf("lost-ack patch state = version:%d pending:%d", statePatch.Version, len(statePatch.Pending))
		}
		patchVersion := statePatch.Pending[0].Version
		if corePtr.ClientIdentities()["apply-uncertain-alice"] != uint64(storedAlice.Id) {
			t.Fatal("lost-ack patch directly published disabled identity")
		}
		aliceLong.exchange(t, "alice-old-still-live-before-patch-reconcile")
		if ok, _ := tryOpenSocks(t, startApplySmuxClient(t, port, uuidAlice), echoPort); !ok {
			t.Fatal("lost-ack patch published revocation before reconcile")
		}
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("RetryCoreApply lost-ack patch = %+v err=%v", retried, err)
		}
		clientApplyExpectIdleApplied(t, db, patchVersion)
		clientApplyExpectResultState(t, patchVersion, "applied")
		clientApplyAssertEstablishedStreamClosed(t, aliceLong, "alice-after-lost-ack-patch-reconcile", "alice stream after lost-ack patch reconcile")
		clientApplyRejectNewMuxCredential(t, port, uuidAlice, echoPort, "disabled credential after lost-ack patch reconcile")
		if n := clientApplyAuditCount(t, db, "patch", "apply-uncertain-alice"); n != auditPatchBefore+1 {
			t.Fatalf("lost-ack patch reconcile duplicated audit: %d", n)
		}
		if got := atomic.LoadInt64(&LastUpdate); got != 100 {
			t.Fatalf("lost-ack patch reconcile forged LastUpdate = %d", got)
		}
		bobLong.exchange(t, "bob-after-lost-ack-patch")

		// Lost ack on DELETE: committed deletion + pending task, old auth remains
		// until StartCore reconciliation; no duplicate delete/audit.
		carol := clientApplyCreateVLESS(t, svc, "apply-uncertain-carol", uuidCarol, []uint{inbound.Id}, nil)
		carolVer := clientApplyVersionString(t, carol.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, carolVer)
		carolLong, _ := clientApplyOpenSmuxStream(t, port, uuidCarol, echoPort, "carol-init")
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeDelete, _ := clientApplyStateParts(t, db)
		auditDeleteBefore := clientApplyAuditCount(t, db, "delete", "apply-uncertain-carol")
		clientResourceCommit = lostAck
		delRes, ce := svc.DeleteClient(carol.ID, "admin")
		clientResourceCommit = previousCommit
		if delRes != nil || ce == nil || ce.Code != "COMMIT_UNCERTAIN" {
			t.Fatalf("lost-ack delete = res:%+v ce:%+v, want COMMIT_UNCERTAIN", delRes, ce)
		}
		if got := atomic.LoadInt64(&LastUpdate); got != 100 {
			t.Fatalf("lost-ack delete forged LastUpdate = %d", got)
		}
		if err := db.First(&model.Client{}, carol.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("lost-ack delete did not commit deletion: %v", err)
		}
		if n := clientApplyAuditCount(t, db, "delete", "apply-uncertain-carol"); n != auditDeleteBefore+1 {
			t.Fatalf("lost-ack delete audit = %d, want %d", n, auditDeleteBefore+1)
		}
		stateDelete, _ := clientApplyStateParts(t, db)
		if stateDelete.Version != stateBeforeDelete.Version+1 || len(stateDelete.Pending) != 1 {
			t.Fatalf("lost-ack delete state = version:%d pending:%d", stateDelete.Version, len(stateDelete.Pending))
		}
		deleteVersion := stateDelete.Pending[0].Version
		if corePtr.ClientIdentities()["apply-uncertain-carol"] != uint64(carol.ID) {
			t.Fatal("lost-ack delete directly published removed identity")
		}
		carolLong.exchange(t, "carol-live-before-lost-ack-delete-reconcile")
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore reconcile lost-ack delete: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, deleteVersion)
		clientApplyExpectResultState(t, deleteVersion, "applied")
		clientApplyAssertEstablishedStreamClosed(t, carolLong, "carol-after-lost-ack-delete-reconcile", "carol stream after lost-ack delete reconcile")
		clientApplyRejectNewMuxCredential(t, port, uuidCarol, echoPort, "deleted credential after lost-ack delete reconcile")
		if n := clientApplyAuditCount(t, db, "delete", "apply-uncertain-carol"); n != auditDeleteBefore+1 {
			t.Fatalf("lost-ack delete reconcile duplicated audit: %d", n)
		}
		if got := atomic.LoadInt64(&LastUpdate); got != 100 {
			t.Fatalf("lost-ack delete reconcile forged LastUpdate = %d", got)
		}
		bobLong.exchange(t, "bob-after-lost-ack-delete")

		// Lost ack on a stopped route-changing create: pending ReloadConfig and
		// the lifecycle guard must still be released so startup can reconcile.
		outA := clientApplyCreateOutbound(t, "uncertain-route-out", 1, "u", "p")
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("stop before lost-ack route create: %v", err)
		}
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeRoute, _ := clientApplyStateParts(t, db)
		clientResourceCommit = lostAck
		routeRes, ce := svc.CreateClient(clientApplyVLESSBody(t, "apply-uncertain-bound", uuidBound, []uint{inbound.Id}, map[string]any{"outboundId": outA}), "admin")
		clientResourceCommit = previousCommit
		if routeRes != nil || ce == nil || ce.Code != "COMMIT_UNCERTAIN" {
			t.Fatalf("lost-ack route create = res:%+v ce:%+v, want COMMIT_UNCERTAIN", routeRes, ce)
		}
		if got := atomic.LoadInt64(&LastUpdate); got != 100 {
			t.Fatalf("lost-ack route create forged LastUpdate = %d", got)
		}
		if corePtr.IsRunning() {
			t.Fatal("lost-ack route create started core directly")
		}
		stateRoute, _ := clientApplyStateParts(t, db)
		if stateRoute.Version != stateBeforeRoute.Version+1 || len(stateRoute.Pending) != 1 || !stateRoute.Pending[0].Req.ReloadConfig {
			t.Fatalf("lost-ack route state = version:%d pending:%+v", stateRoute.Version, stateRoute.Pending)
		}
		routeVersion := stateRoute.Pending[0].Version
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore after lost-ack route = %v (lifecycle guard leaked?)", err)
		}
		if !corePtr.IsRunning() {
			t.Fatal("core did not start after lost-ack route reconciliation")
		}
		clientApplyExpectIdleApplied(t, db, routeVersion)
		clientApplyExpectResultState(t, routeVersion, "applied")
		if rule, ok := clientApplyEffectiveRuleOutbound(t, "apply-uncertain-bound"); !ok || rule != "uncertain-route-out" {
			t.Fatalf("lost-ack route effective rule = %q ok=%v", rule, ok)
		}
		if corePtr.ClientIdentities()["apply-uncertain-bound"] == 0 {
			t.Fatalf("lost-ack route identity missing: %+v", corePtr.ClientIdentities())
		}
		if got := atomic.LoadInt64(&LastUpdate); got != 100 {
			t.Fatalf("lost-ack route reconcile forged LastUpdate = %d", got)
		}
	})
}
