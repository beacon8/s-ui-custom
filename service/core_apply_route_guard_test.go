package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

type routeGuardEnv struct {
	db          *gorm.DB
	inbound     *model.Inbound
	inboundPort int
	echoPort    int
	exitAPort   int
	exitBPort   int
	hitsA       *atomic.Int32
	hitsB       *atomic.Int32
	clientA     model.Client
	clientB     model.Client
	bob         model.Client
	cfg         *ConfigService
}

func routeGuardHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func routeGuardSetup(t *testing.T) *routeGuardEnv {
	t.Helper()
	db, inbound, inboundPort := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
	prevApply := applyImportCore
	applyImportCore = nil
	t.Cleanup(func() { applyImportCore = prevApply })

	base := iv2BaseStoredConfig(t)
	base["route"] = map[string]any{"final": "direct"}
	data, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&ConfigService{}).Save("config", "edit", data, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save base route config: %v", err)
	}

	exitAPort, hitsA := iv2StartMockSocks(t, "RG-A", "rg-user-a", "rg-pass-a")
	exitBPort, hitsB := iv2StartMockSocks(t, "RG-B", "rg-user-b", "rg-pass-b")
	echoPort := iv2StartEcho(t)
	req := iv2ImportRequest(inbound.Id, "RG",
		fmt.Sprintf("127.0.0.1:%d:rg-user-a:rg-pass-a", exitAPort),
		fmt.Sprintf("127.0.0.1:%d:rg-user-b:rg-pass-b", exitBPort),
	)
	res, ierr := (&ImportService{}).Import(req, "admin", "route-guard-import", "panel.example")
	if ierr != nil {
		t.Fatalf("import managed clients: %+v", ierr)
	}
	if res == nil || !res.Valid || res.Count != 2 || res.Core.Status != "applied" {
		t.Fatalf("unexpected import result: %+v", res)
	}
	var clientA, clientB model.Client
	if err := db.Where("name = ?", "RG-001").First(&clientA).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("name = ?", "RG-002").First(&clientB).Error; err != nil {
		t.Fatal(err)
	}
	bob := saveVLESSClientMany(t, "rg-bob", "b1b1b1b1-b1b1-41b1-81b1-b1b1b1b1b111", []uint{inbound.Id})
	return &routeGuardEnv{
		db: db, inbound: inbound, inboundPort: inboundPort, echoPort: echoPort,
		exitAPort: exitAPort, exitBPort: exitBPort, hitsA: hitsA, hitsB: hitsB,
		clientA: clientA, clientB: clientB, bob: bob, cfg: &ConfigService{},
	}
}

func routeGuardProbe(t *testing.T, inboundPort int, uuid string, targetPort int, msg string) string {
	t.Helper()
	socksPort := startApplySmuxClient(t, inboundPort, uuid)
	c := iv306aOpenSocks(t, socksPort, targetPort)
	t.Cleanup(func() { _ = c.conn.Close() })
	_ = c.conn.SetDeadline(time.Now().Add(4 * time.Second))
	if _, err := c.conn.Write([]byte(msg + "\n")); err != nil {
		t.Fatalf("probe write: %v", err)
	}
	line, err := c.r.ReadString('\n')
	if err != nil {
		t.Fatalf("probe read: %v", err)
	}
	return strings.TrimRight(line, "\r\n")
}

func routeGuardRejected(t *testing.T, inboundPort int, uuid string, targetPort int) bool {
	t.Helper()
	socksPort := startApplySmuxClient(t, inboundPort, uuid)
	ok, _ := tryOpenSocks(t, socksPort, targetPort)
	return !ok
}

func routeGuardRenameConfig(t *testing.T, raw json.RawMessage, newName string) map[string]any {
	t.Helper()
	var cfg map[string]map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse synthetic client config: %v", err)
	}
	for _, fields := range cfg {
		if _, ok := fields["name"]; ok {
			fields["name"] = newName
		} else if _, ok := fields["username"]; ok {
			fields["username"] = newName
		}
	}
	return map[string]any{"config": cfg}
}

func routeGuardRenamePayload(t *testing.T, row model.Client, newName string) []byte {
	t.Helper()
	cfg := routeGuardRenameConfig(t, row.Config, newName)
	return clientEditPayload(t, row, func(p map[string]any) {
		p["name"] = newName
		p["config"] = cfg["config"]
	})
}

func routeGuardRotatePayload(t *testing.T, row model.Client, newUUID string) []byte {
	t.Helper()
	return clientEditPayload(t, row, func(p map[string]any) {
		p["uuid"] = newUUID
		p["remark"] = "route-guard-rotated"
		p["maxConns"] = 7
		var cfg map[string]map[string]any
		if err := json.Unmarshal(row.Config, &cfg); err != nil {
			t.Fatal(err)
		}
		if vless, ok := cfg["vless"]; ok {
			vless["uuid"] = newUUID
		}
		p["config"] = cfg
	})
}

func routeGuardEnablePayload(t *testing.T, row model.Client, enable bool) []byte {
	t.Helper()
	return clientEditPayload(t, row, func(p map[string]any) {
		p["enable"] = enable
	})
}

type routeGuardSnapshot struct {
	ClientCount        int64
	ClientDigests      map[uint]string
	ClientInbounds     map[uint][]uint
	Bindings           map[uint]uint
	BindingCount       int64
	OutboundTags       []string
	OutboundDigests    map[string]string
	SubscriptionGroups int64
	SubscriptionMember []string
	Usage              map[uint][4]int64
	AuditCount         int64
	LastUpdate         int64
	ApplyVersion       uint64
	ApplyPending       int
	ApplyApplied       uint64
	ApplyStateHash     string
}

func routeGuardSnapshotNow(t *testing.T) routeGuardSnapshot {
	t.Helper()
	db := database.GetDB()
	var snap routeGuardSnapshot
	snap.ClientDigests = map[uint]string{}
	snap.ClientInbounds = map[uint][]uint{}
	snap.Bindings = map[uint]uint{}
	snap.OutboundDigests = map[string]string{}
	snap.Usage = map[uint][4]int64{}

	var clients []model.Client
	if err := db.Order("id ASC").Find(&clients).Error; err != nil {
		t.Fatal(err)
	}
	snap.ClientCount = int64(len(clients))
	for _, row := range clients {
		snap.ClientDigests[row.Id] = fmt.Sprintf("%s|%t|%d|%d|%s|%s|%s", row.Name, row.Enable, row.MaxConns, row.IPLimit, row.Remark, routeGuardHash([]byte(row.UUID)), routeGuardHash(row.Config))
		var rels []model.ClientInbound
		if err := db.Where("client_id = ?", row.Id).Order("position ASC").Find(&rels).Error; err != nil {
			t.Fatal(err)
		}
		ids := make([]uint, 0, len(rels))
		for _, rel := range rels {
			ids = append(ids, rel.InboundId)
		}
		snap.ClientInbounds[row.Id] = ids
	}
	var bindings []model.ClientEgressBinding
	if err := db.Order("client_id ASC").Find(&bindings).Error; err != nil {
		t.Fatal(err)
	}
	snap.BindingCount = int64(len(bindings))
	for _, b := range bindings {
		snap.Bindings[b.ClientId] = b.OutboundId
	}
	var outs []model.Outbound
	if err := db.Order("id ASC").Find(&outs).Error; err != nil {
		t.Fatal(err)
	}
	snap.OutboundTags = make([]string, 0, len(outs))
	for _, o := range outs {
		snap.OutboundTags = append(snap.OutboundTags, o.Tag)
		snap.OutboundDigests[o.Tag] = fmt.Sprintf("%s|%s", o.Type, routeGuardHash(o.Options))
	}
	sort.Strings(snap.OutboundTags)
	if err := db.Model(&model.SubscriptionGroup{}).Count(&snap.SubscriptionGroups).Error; err != nil {
		t.Fatal(err)
	}
	var members []model.SubscriptionMember
	if err := db.Order("client_id ASC").Find(&members).Error; err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		snap.SubscriptionMember = append(snap.SubscriptionMember, fmt.Sprintf("%d:%d:%d:%t", m.Id, m.GroupId, m.ClientId, m.Revoked))
	}
	var usages []model.ClientUsage
	if err := db.Order("client_id ASC").Find(&usages).Error; err != nil {
		t.Fatal(err)
	}
	for _, u := range usages {
		snap.Usage[u.ClientId] = [4]int64{u.TotalUp, u.TotalDown, u.BaseUp, u.BaseDown}
	}
	if err := db.Model(&model.Changes{}).Count(&snap.AuditCount).Error; err != nil {
		t.Fatal(err)
	}
	snap.LastUpdate = atomic.LoadInt64(&LastUpdate)
	state, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatal(err)
	}
	snap.ApplyVersion = state.Version
	snap.ApplyPending = len(state.Pending)
	snap.ApplyApplied = state.Applied
	stateJSON, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	snap.ApplyStateHash = routeGuardHash(stateJSON)
	return snap
}

func routeGuardRequireUnchanged(t *testing.T, label string, before, after routeGuardSnapshot) {
	t.Helper()
	if reflect.DeepEqual(before, after) {
		return
	}
	t.Errorf("%s unexpectedly changed persisted state/version/audit", label)
}

func routeGuardHasItem(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func routeGuardAssertError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("managed route write succeeded; want rejection requiring core stop/maintenance")
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "maintenance") || !strings.Contains(msg, "core") {
		t.Fatalf("rejection error lacks core/maintenance guidance: %v", err)
	}
}

func routeGuardAssertExits(t *testing.T, env *routeGuardEnv, uuidA, uuidB, uuidBob string, wantA, wantB, wantBob string) {
	t.Helper()
	if got := routeGuardProbe(t, env.inboundPort, uuidA, env.echoPort, "probe-a"); got != wantA {
		t.Errorf("managed A exit = %q, want %q", got, wantA)
	}
	if got := routeGuardProbe(t, env.inboundPort, uuidB, env.echoPort, "probe-b"); got != wantB {
		t.Errorf("managed B exit = %q, want %q", got, wantB)
	}
	if got := routeGuardProbe(t, env.inboundPort, uuidBob, env.echoPort, "probe-bob"); got != wantBob {
		t.Errorf("unbound Bob exit = %q, want %q", got, wantBob)
	}
}

func TestCoreApplyRouteGuardOnlineManagedChangesRejected(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		// Online managed rename through old Save must be rejected atomically.
		before := routeGuardSnapshotNow(t)
		payload := routeGuardRenamePayload(t, env.clientA, "RG-001-renamed")
		if _, err := env.cfg.Save("clients", "edit", payload, "", "admin", "panel.example"); err == nil {
			t.Fatal("online managed rename succeeded; want stop-core rejection")
		} else {
			routeGuardAssertError(t, err)
		}
		routeGuardRequireUnchanged(t, "online managed rename rejection", before, routeGuardSnapshotNow(t))
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		// Array editbulk mixing a bound rename with an unbound rename must roll back whole batch.
		before = routeGuardSnapshotNow(t)
		var batch []json.RawMessage
		batch = append(batch, json.RawMessage(routeGuardRenamePayload(t, env.clientA, "RG-001-bulk")))
		batch = append(batch, json.RawMessage(routeGuardRenamePayload(t, env.bob, "rg-bob-bulk")))
		batchJSON, err := json.Marshal(batch)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.cfg.Save("clients", "editbulk", batchJSON, "", "admin", "panel.example"); err == nil {
			t.Fatal("mixed array editbulk managed rename succeeded; want rejection")
		} else {
			routeGuardAssertError(t, err)
		}
		routeGuardRequireUnchanged(t, "mixed editbulk managed rename rejection", before, routeGuardSnapshotNow(t))
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		// Unbound online rename remains a narrow path (no route reload/guard).
		atomic.StoreInt64(&LastUpdate, 123)
		before = routeGuardSnapshotNow(t)
		var bobRow model.Client
		if err := env.db.First(&bobRow, env.bob.Id).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := env.cfg.Save("clients", "edit", routeGuardRenamePayload(t, bobRow, "rg-bob-renamed"), "", "admin", "panel.example"); err != nil {
			t.Fatalf("unbound rename should not require stop-core guard: %v", err)
		}
		after := routeGuardSnapshotNow(t)
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending != 0 || after.ApplyApplied != after.ApplyVersion {
			t.Fatalf("unbound rename apply/audit/version progression unexpected")
		}
		if !reflect.DeepEqual(before.Bindings, after.Bindings) || after.OutboundTags == nil {
			t.Fatal("unbound rename changed bindings")
		}
		if got := routeGuardProbe(t, env.inboundPort, env.bob.UUID, env.echoPort, "bob-renamed"); got != "DIRECT-ECHO" {
			t.Fatalf("unbound renamed Bob exit = %q, want DIRECT-ECHO", got)
		}

		// Bound credential/limit/remark/credential rotation stays online narrow (no reload).
		var reloads int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "reload_config" {
				atomic.AddInt32(&reloads, 1)
			}
			return nil
		}
		t.Cleanup(func() { coreApplyApplyHook = nil })
		atomic.StoreInt64(&LastUpdate, 123)
		before = routeGuardSnapshotNow(t)
		var boundRow model.Client
		if err := env.db.First(&boundRow, env.clientA.Id).Error; err != nil {
			t.Fatal(err)
		}
		newUUID := "d2d2d2d2-d2d2-42d2-82d2-d2d2d2d2d211"
		if _, err := env.cfg.Save("clients", "edit", routeGuardRotatePayload(t, boundRow, newUUID), "", "admin", "panel.example"); err != nil {
			t.Fatalf("bound credential rotation should stay narrow: %v", err)
		}
		after = routeGuardSnapshotNow(t)
		if reloads != 0 {
			t.Fatalf("bound credential rotation triggered reload_config count=%d", reloads)
		}
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending != 0 || after.ApplyApplied != after.ApplyVersion {
			t.Fatalf("bound credential rotation apply/audit/version progression unexpected")
		}
		if !reflect.DeepEqual(before.Bindings, after.Bindings) || !reflect.DeepEqual(before.SubscriptionMember, after.SubscriptionMember) || !reflect.DeepEqual(before.Usage, after.Usage) {
			t.Fatal("bound credential rotation changed binding/subscription/usage")
		}
		if !routeGuardRejected(t, env.inboundPort, boundRow.UUID, env.echoPort) {
			t.Fatal("old bound credential still accepted after rotation")
		}
		if got := routeGuardProbe(t, env.inboundPort, newUUID, env.echoPort, "rotated"); got != "EXIT-RG-A" {
			t.Fatalf("rotated bound exit = %q, want EXIT-RG-A", got)
		}
		// Enable toggle with same name/credential also stays narrow.
		if err := env.db.First(&boundRow, env.clientA.Id).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := env.cfg.Save("clients", "edit", routeGuardEnablePayload(t, boundRow, false), "", "admin", "panel.example"); err != nil {
			t.Fatalf("bound disable should stay narrow: %v", err)
		}
		if !routeGuardRejected(t, env.inboundPort, newUUID, env.echoPort) {
			t.Fatal("disabled bound client still accepted")
		}
		if err := env.db.First(&boundRow, env.clientA.Id).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := env.cfg.Save("clients", "edit", routeGuardEnablePayload(t, boundRow, true), "", "admin", "panel.example"); err != nil {
			t.Fatalf("bound re-enable should stay narrow: %v", err)
		}
		if got := routeGuardProbe(t, env.inboundPort, newUUID, env.echoPort, "reenabled"); got != "EXIT-RG-A" {
			t.Fatalf("re-enabled bound exit = %q, want EXIT-RG-A", got)
		}
		if reloads != 0 {
			t.Fatalf("bound enable toggles triggered reload_config count=%d", reloads)
		}
		routeGuardAssertExits(t, env, newUUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		// Unbound online delete remains narrow (no route reload).
		var bobNow model.Client
		if err := env.db.Where("name = ?", "rg-bob-renamed").First(&bobNow).Error; err != nil {
			t.Fatal(err)
		}
		atomic.StoreInt64(&LastUpdate, 123)
		before = routeGuardSnapshotNow(t)
		if _, err := env.cfg.Save("clients", "del", json.RawMessage(fmt.Sprint(bobNow.Id)), "", "admin", "panel.example"); err != nil {
			t.Fatalf("unbound delete should stay narrow: %v", err)
		}
		after = routeGuardSnapshotNow(t)
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ClientCount != before.ClientCount-1 || !reflect.DeepEqual(before.Bindings, after.Bindings) || after.ApplyPending != 0 || after.ApplyApplied != after.ApplyVersion {
			t.Fatal("unbound delete apply/audit/business progression unexpected")
		}
		if !routeGuardRejected(t, env.inboundPort, bobNow.UUID, env.echoPort) {
			t.Fatal("deleted unbound Bob still accepted")
		}
		if reloads != 0 {
			t.Fatalf("unbound delete triggered reload_config count=%d", reloads)
		}
		if got := routeGuardProbe(t, env.inboundPort, newUUID, env.echoPort, "still-a"); got != "EXIT-RG-A" {
			t.Fatalf("managed A after unbound delete = %q", got)
		}
		if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "still-b"); got != "EXIT-RG-B" {
			t.Fatalf("managed B after unbound delete = %q", got)
		}
	})
}

func TestCoreApplyRouteGuardOnlineManagedDeletesRejected(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		before := routeGuardSnapshotNow(t)
		if _, err := env.cfg.Save("clients", "del", json.RawMessage(fmt.Sprint(env.clientA.Id)), "", "admin", "panel.example"); err == nil {
			t.Fatal("online managed single delete succeeded; want stop-core rejection")
		} else {
			routeGuardAssertError(t, err)
		}
		routeGuardRequireUnchanged(t, "online managed single delete rejection", before, routeGuardSnapshotNow(t))
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		// Mixed delbulk (managed + unbound) must reject the whole transaction.
		before = routeGuardSnapshotNow(t)
		ids, _ := json.Marshal([]uint{env.clientA.Id, env.bob.Id})
		if _, err := env.cfg.Save("clients", "delbulk", ids, "", "admin", "panel.example"); err == nil {
			t.Fatal("online mixed delbulk with managed binding succeeded; want rejection")
		} else {
			routeGuardAssertError(t, err)
		}
		routeGuardRequireUnchanged(t, "online mixed delbulk rejection", before, routeGuardSnapshotNow(t))
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
	})
}

func TestCoreApplyRouteGuardLifecycleBusyAndRollbackRelease(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		before := routeGuardSnapshotNow(t)
		payload := routeGuardRenamePayload(t, env.clientA, "RG-001-during-lock")

		lifecycleMu.Lock()
		_, err := env.cfg.Save("clients", "edit", payload, "", "admin", "panel.example")
		lifecycleMu.Unlock()
		if err == nil {
			t.Fatal("rename while lifecycleMu occupied succeeded; want rejection")
		}
		routeGuardAssertError(t, err)
		routeGuardRequireUnchanged(t, "lifecycle-busy rename rejection", before, routeGuardSnapshotNow(t))

		lifecycleMu.Lock()
		_, err = env.cfg.Save("clients", "del", json.RawMessage(fmt.Sprint(env.clientA.Id)), "", "admin", "panel.example")
		lifecycleMu.Unlock()
		if err == nil {
			t.Fatal("delete while lifecycleMu occupied succeeded; want rejection")
		}
		routeGuardAssertError(t, err)
		routeGuardRequireUnchanged(t, "lifecycle-busy delete rejection", before, routeGuardSnapshotNow(t))
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		before = routeGuardSnapshotNow(t)
		coreApplyCommitHook = func(tx *gorm.DB) error { return fmt.Errorf("injected route-guard commit failure") }
		_, err = env.cfg.Save("clients", "edit", payload, "", "admin", "panel.example")
		coreApplyCommitHook = nil
		if err == nil {
			t.Fatal("stopped-core managed rename committed despite commit hook failure")
		}
		routeGuardRequireUnchanged(t, "commit failure rollback", before, routeGuardSnapshotNow(t))
		if !lifecycleMu.TryLock() {
			t.Fatal("route guard lifecycle lock not released after commit failure rollback")
		}
		lifecycleMu.Unlock()

		before = routeGuardSnapshotNow(t)
		coreApplyCommitHook = func(tx *gorm.DB) error { panic("route guard panic test") }
		func() {
			defer func() {
				if recovered := recover(); recovered == nil {
					t.Fatal("expected panic from commit hook")
				}
			}()
			_, _ = env.cfg.Save("clients", "edit", payload, "", "admin", "panel.example")
		}()
		coreApplyCommitHook = nil
		routeGuardRequireUnchanged(t, "panic rollback", before, routeGuardSnapshotNow(t))
		if !lifecycleMu.TryLock() {
			t.Fatal("route guard lifecycle lock not released after panic rollback")
		}
		lifecycleMu.Unlock()

		// Existing name conflict error remains and does not leave lock held.
		before = routeGuardSnapshotNow(t)
		conflict := routeGuardRenamePayload(t, env.clientA, "rg-bob")
		if _, err := env.cfg.Save("clients", "edit", conflict, "", "admin", "panel.example"); err == nil {
			t.Fatal("conflicting managed rename unexpectedly succeeded")
		}
		routeGuardRequireUnchanged(t, "name conflict rollback", before, routeGuardSnapshotNow(t))
		if !lifecycleMu.TryLock() {
			t.Fatal("lifecycle lock leaked after rejected/conflicting stopped-core saves")
		}
		lifecycleMu.Unlock()
	})
}

func TestCoreApplyRouteGuardStoppedMaintenanceRenameDeleteRecreate(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("core still running after maintenance on")
		}
		before := routeGuardSnapshotNow(t)
		objs, err := env.cfg.Save("clients", "edit", routeGuardRenamePayload(t, env.clientA, "RG-001-maint"), "", "admin", "panel.example")
		if err != nil {
			t.Fatalf("stopped maintenance managed rename: %v", err)
		}
		if !routeGuardHasItem(objs, "outbounds") || !routeGuardHasItem(objs, "config") {
			t.Fatalf("stopped managed rename response missing outbounds/config refresh: %v", objs)
		}
		after := routeGuardSnapshotNow(t)
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending == 0 || after.ApplyApplied >= after.ApplyVersion {
			t.Fatalf("stopped managed rename audit/version/pending progression unexpected")
		}
		if !reflect.DeepEqual(before.Bindings, after.Bindings) || !reflect.DeepEqual(before.SubscriptionMember, after.SubscriptionMember) || !reflect.DeepEqual(before.Usage, after.Usage) {
			t.Fatal("stopped managed rename changed binding/subscription/usage")
		}
		if corePtr.IsRunning() {
			t.Fatal("maintenance save unexpectedly started core")
		}
		if stPending, lerr := loadCoreApplyStateTx(env.db, false); lerr != nil || len(stPending.Pending) == 0 || !stPending.Pending[len(stPending.Pending)-1].Req.ReloadConfig {
			t.Fatalf("stopped managed rename pending missing ReloadConfig (err=%v pending=%d)", lerr, len(stPending.Pending))
		}
		var renamed model.Client
		if err := env.db.First(&renamed, env.clientA.Id).Error; err != nil {
			t.Fatal(err)
		}
		if renamed.Name != "RG-001-maint" {
			t.Fatalf("renamed client name = %q", renamed.Name)
		}

		// Mixed array editbulk while stopped: bound rename + unbound rename in
		// one transaction must take the guard, set ReloadConfig and refresh hints.
		mixedBatch, merr := json.Marshal([]json.RawMessage{
			json.RawMessage(routeGuardRenamePayload(t, env.clientB, "RG-002-maint")),
			json.RawMessage(routeGuardRenamePayload(t, env.bob, "rg-bob-maint")),
		})
		if merr != nil {
			t.Fatal(merr)
		}
		beforeMixed := routeGuardSnapshotNow(t)
		objs, err = env.cfg.Save("clients", "editbulk", mixedBatch, "", "admin", "panel.example")
		if err != nil {
			t.Fatalf("stopped mixed editbulk managed rename: %v", err)
		}
		if !routeGuardHasItem(objs, "outbounds") || !routeGuardHasItem(objs, "config") {
			t.Fatalf("stopped mixed editbulk response missing refresh hints: %v", objs)
		}
		afterMixed := routeGuardSnapshotNow(t)
		if afterMixed.AuditCount != beforeMixed.AuditCount+1 || afterMixed.ApplyVersion != beforeMixed.ApplyVersion+1 || afterMixed.ApplyPending == 0 || !reflect.DeepEqual(beforeMixed.Bindings, afterMixed.Bindings) || !reflect.DeepEqual(beforeMixed.SubscriptionMember, afterMixed.SubscriptionMember) || !reflect.DeepEqual(beforeMixed.Usage, afterMixed.Usage) {
			t.Fatal("stopped mixed editbulk progression/binding/subscription/usage unexpected")
		}
		if stMixed, lerr := loadCoreApplyStateTx(env.db, false); lerr != nil || len(stMixed.Pending) == 0 || !stMixed.Pending[len(stMixed.Pending)-1].Req.ReloadConfig {
			t.Fatalf("stopped mixed editbulk pending missing ReloadConfig (err=%v pending=%d)", lerr, len(stMixed.Pending))
		}
		var renamedB model.Client
		if err := env.db.First(&renamedB, env.clientB.Id).Error; err != nil {
			t.Fatal(err)
		}
		if renamedB.Name != "RG-002-maint" {
			t.Fatalf("mixed editbulk renamed B name = %q", renamedB.Name)
		}
		var renamedBob model.Client
		if err := env.db.First(&renamedBob, env.bob.Id).Error; err != nil {
			t.Fatal(err)
		}
		if renamedBob.Name != "rg-bob-maint" {
			t.Fatalf("mixed editbulk renamed Bob name = %q", renamedBob.Name)
		}
		if err := env.cfg.SetMaintenance(false); err != nil {
			t.Fatalf("maintenance off after rename: %v", err)
		}
		if !corePtr.IsRunning() {
			t.Fatal("core not running after maintenance off")
		}
		state, err := loadCoreApplyStateTx(env.db, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Pending) != 0 || state.Applied != state.Version {
			t.Fatalf("pending not cleared after maintenance start: version=%d applied=%d pending=%d", state.Version, state.Applied, len(state.Pending))
		}
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		// Stopped maintenance delete must commit a correct ReloadConfig and cleanup.
		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on for delete: %v", err)
		}
		before = routeGuardSnapshotNow(t)
		objs, err = env.cfg.Save("clients", "del", json.RawMessage(fmt.Sprint(env.clientA.Id)), "", "admin", "panel.example")
		if err != nil {
			t.Fatalf("stopped maintenance managed delete: %v", err)
		}
		if !routeGuardHasItem(objs, "outbounds") || !routeGuardHasItem(objs, "config") {
			t.Fatalf("stopped managed delete response missing outbounds/config refresh: %v", objs)
		}
		after = routeGuardSnapshotNow(t)
		if after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending == 0 || after.ClientCount != before.ClientCount-1 || after.BindingCount != before.BindingCount-1 {
			t.Fatalf("stopped managed delete business/version progression unexpected")
		}
		if after.OutboundDigests["out-RG-001"] != "" || len(after.SubscriptionMember) != len(before.SubscriptionMember)-1 {
			t.Fatal("stopped managed delete did not cleanup outbound/subscription member")
		}
		for _, entry := range after.Usage {
			_ = entry
		}
		if _, ok := after.Usage[env.clientA.Id]; ok {
			t.Fatal("stopped managed delete did not cleanup client usage")
		}
		if _, ok := after.Bindings[env.clientA.Id]; ok {
			t.Fatal("stopped managed delete retained binding")
		}
		if stDel, lerr := loadCoreApplyStateTx(env.db, false); lerr != nil || len(stDel.Pending) == 0 || !stDel.Pending[len(stDel.Pending)-1].Req.ReloadConfig {
			t.Fatalf("stopped managed delete pending missing ReloadConfig (err=%v pending=%d)", lerr, len(stDel.Pending))
		}

		if err := env.cfg.SetMaintenance(false); err != nil {
			t.Fatalf("maintenance off after delete: %v", err)
		}
		if !routeGuardRejected(t, env.inboundPort, env.clientA.UUID, env.echoPort) {
			t.Fatal("deleted managed old credential still accepted after restart")
		}
		if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "b-after-del"); got != "EXIT-RG-B" {
			t.Fatalf("managed B after delete = %q", got)
		}
		if got := routeGuardProbe(t, env.inboundPort, env.bob.UUID, env.echoPort, "bob-after-del"); got != "DIRECT-ECHO" {
			t.Fatalf("Bob after delete = %q", got)
		}

		// Recreate same name online: new UUID is unbound, must not inherit old A exit.
		newUUID := "e3e3e3e3-e3e3-43e3-83e3-e3e3e3e3e311"
		recreate := map[string]any{
			"name": "RG-001-maint", "enable": true, "remark": "recreated", "uuid": newUUID,
			"config":   map[string]any{"vless": map[string]any{"name": "RG-001-maint", "uuid": newUUID, "flow": ""}},
			"inbounds": []uint{env.inbound.Id}, "links": []map[string]string{},
		}
		data, err := json.Marshal(recreate)
		if err != nil {
			t.Fatal(err)
		}
		atomic.StoreInt64(&LastUpdate, 123)
		before = routeGuardSnapshotNow(t)
		if _, err := env.cfg.Save("clients", "new", data, "", "admin", "panel.example"); err != nil {
			t.Fatalf("recreate same-name client online: %v", err)
		}
		after = routeGuardSnapshotNow(t)
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ClientCount != before.ClientCount+1 || !reflect.DeepEqual(before.Bindings, after.Bindings) || after.ApplyPending != 0 || after.ApplyApplied != after.ApplyVersion {
			t.Fatal("same-name recreate online progression unexpected")
		}
		if got := routeGuardProbe(t, env.inboundPort, newUUID, env.echoPort, "recreated"); got != "DIRECT-ECHO" {
			t.Fatalf("recreated same-name client exit = %q, want DIRECT-ECHO (no inherited binding)", got)
		}
		if !routeGuardRejected(t, env.inboundPort, env.clientA.UUID, env.echoPort) {
			t.Fatal("old deleted UUID accepted after same-name recreate")
		}
	})
}

func TestCoreApplyRouteGuardStoppedNonMaintenanceAutoStarts(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")

		if err := env.cfg.StopCore(); err != nil {
			t.Fatalf("StopCore: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("core still running after StopCore")
		}
		before := routeGuardSnapshotNow(t)
		objs, err := env.cfg.Save("clients", "edit", routeGuardRenamePayload(t, env.clientA, "RG-001-autostart"), "", "admin", "panel.example")
		if err != nil {
			t.Fatalf("stopped non-maintenance managed rename: %v", err)
		}
		if !routeGuardHasItem(objs, "outbounds") || !routeGuardHasItem(objs, "config") {
			t.Fatalf("stopped rename response missing refresh hints: %v", objs)
		}
		if !corePtr.IsRunning() {
			t.Fatal("normal stopped-core save did not auto-start core from committed snapshot")
		}
		after := routeGuardSnapshotNow(t)
		if after.LastUpdate == 123 || after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending != 0 || after.ApplyApplied != after.ApplyVersion {
			t.Fatal("stopped non-maintenance rename apply/audit/version unexpected")
		}
		if !reflect.DeepEqual(before.Bindings, after.Bindings) || !reflect.DeepEqual(before.SubscriptionMember, after.SubscriptionMember) || !reflect.DeepEqual(before.Usage, after.Usage) {
			t.Fatal("stopped non-maintenance rename changed binding/subscription/usage")
		}
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
	})
}

func TestCoreRouteWriteGuardStableStoppedConditions(t *testing.T) {
	prevCore := corePtr
	t.Cleanup(func() { corePtr = prevCore })
	corePtr = nil
	guard, err := tryAcquireCoreRouteWriteGuard()
	if err != nil {
		t.Fatalf("uninitialized nil core should be guardable when lifecycle is stable: %v", err)
	}
	if lifecycleMu.TryLock() {
		lifecycleMu.Unlock()
		guard.release()
		t.Fatal("guard did not hold lifecycleMu")
	}
	guard.release()
	if !lifecycleMu.TryLock() {
		t.Fatal("guard release did not unlock lifecycleMu")
	}
	lifecycleMu.Unlock()

	corePtr = core.NewCore()
	guard, err = tryAcquireCoreRouteWriteGuard()
	if err != nil {
		t.Fatalf("initialized but stopped core should be guardable: %v", err)
	}
	guard.release()

	corePtr = nil
	lifecycleMu.Lock()
	if _, err := tryAcquireCoreRouteWriteGuard(); err == nil {
		lifecycleMu.Unlock()
		t.Fatal("busy lifecycle lock unexpectedly allowed route guard")
	} else {
		routeGuardAssertError(t, err)
	}
	lifecycleMu.Unlock()
}
