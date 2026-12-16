package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
)

func hotRouteOpenStream(t *testing.T, env *routeOutboundEnv, uuid string) *iv306aEchoConn {
	t.Helper()
	socksPort := startApplySmuxClient(t, env.inboundPort, uuid)
	conn := iv306aOpenSocks(t, socksPort, env.echoPort)
	t.Cleanup(func() { _ = conn.conn.Close() })
	return conn
}

func hotRouteExchangeBytes(t *testing.T, conn *iv306aEchoConn, msg string) (int, int, string) {
	t.Helper()
	request := msg + "\n"
	if _, err := conn.conn.Write([]byte(request)); err != nil {
		t.Fatalf("hot exchange write %q: %v", msg, err)
	}
	line, err := conn.r.ReadString('\n')
	if err != nil {
		t.Fatalf("hot exchange read %q: %v", msg, err)
	}
	return len(request), len(line), strings.TrimSpace(line)
}

type hotRouteTraffic struct {
	users map[uint64][2]int64
	tags  map[string][2]int64
}

func newHotRouteTraffic() *hotRouteTraffic {
	return &hotRouteTraffic{users: map[uint64][2]int64{}, tags: map[string][2]int64{}}
}

func (h *hotRouteTraffic) add(t *testing.T, conn *iv306aEchoConn, clientID uint64, outboundTag, msg string) string {
	t.Helper()
	up, down, line := hotRouteExchangeBytes(t, conn, msg)
	u := h.users[clientID]
	u[0] += int64(up)
	u[1] += int64(down)
	h.users[clientID] = u
	o := h.tags[outboundTag]
	o[0] += int64(up)
	o[1] += int64(down)
	h.tags[outboundTag] = o
	return line
}

func hotRouteBatchUserSum(batch core.TrafficBatch, id uint64) (int64, int64) {
	var up, down int64
	for _, entry := range batch.Users {
		if entry.ClientID == id {
			up += entry.Up
			down += entry.Down
		}
	}
	return up, down
}

func hotRouteBatchOutboundSum(batch core.TrafficBatch, tag string) (int64, int64) {
	var up, down int64
	for _, entry := range batch.Outbound {
		if entry.Tag == tag {
			up += entry.Up
			down += entry.Down
		}
	}
	return up, down
}

const managedRouteOutboundTagForTest = "__sui_managed_route__"

func TestManagedRouteHotRenameTrafficAndStats(t *testing.T) {
	env := routeOutboundSetup(t)
	boxBefore := corePtr.GetInstance()
	tracker := boxBefore.SessionTracker()
	// Unrelated B and direct Bob streams stay open for the entire sequence.
	bLong := hotRouteOpenStream(t, env, env.clientB.UUID)
	bobLong := routeGuardOpenBobLongStream(t, env.routeGuardEnv)
	aLong := hotRouteOpenStream(t, env, env.clientA.UUID)

	base := tracker.ReadTrafficBatch()
	if base.ID == 0 || base.Instance == "" || !tracker.AckTrafficBatch(base.ID) {
		t.Fatalf("baseline traffic batch unavailable: %+v", base)
	}
	traffic := newHotRouteTraffic()

	// Phase 1: A before rename.
	if line := traffic.add(t, aLong, uint64(env.clientA.Id), "out-RG-001", "a-before"); !strings.HasPrefix(line, "EXIT-RG-A") {
		t.Fatalf("A before rename = %q", line)
	}
	if line := traffic.add(t, bLong, uint64(env.clientB.Id), "out-RG-002", "b-before"); !strings.HasPrefix(line, "EXIT-RG-B") {
		t.Fatalf("B before = %q", line)
	}
	if line := traffic.add(t, bobLong, uint64(env.bob.Id), "direct", "bob-before"); line != "bob-before!" {
		t.Fatalf("Bob before = %q", line)
	}

	// Phase 2: hot rename A (new name keeps out-RG-001).
	if _, err := env.cfg.Save("clients", "edit", routeGuardRenamePayload(t, env.clientA, "RG-001-hot"), "", "admin", "panel.example"); err != nil {
		t.Fatalf("hot rename: %v", err)
	}
	if corePtr.GetInstance() != boxBefore {
		t.Fatal("hot rename replaced the running Box")
	}
	if line := traffic.add(t, bLong, uint64(env.clientB.Id), "out-RG-002", "b-after-rename"); !strings.HasPrefix(line, "EXIT-RG-B") {
		t.Fatalf("B long after rename = %q", line)
	}
	if line := traffic.add(t, bobLong, uint64(env.bob.Id), "direct", "bob-after-rename"); line != "bob-after-rename!" {
		t.Fatalf("Bob long after rename = %q", line)
	}
	aNew := hotRouteOpenStream(t, env, env.clientA.UUID)
	if line := traffic.add(t, aNew, uint64(env.clientA.Id), "out-RG-001", "a-new-name"); !strings.HasPrefix(line, "EXIT-RG-A") {
		t.Fatalf("renamed A exit = %q", line)
	}

	// Phase 3: hot IP change on out-RG-001 -> exit C; existing A stream stays on
	// old target, new A stream uses C.
	if _, err := env.cfg.Save("outbounds", "edit", routeOutboundEditPayload(t, routeOutboundRow(t, env.db, "out-RG-001"), func(p map[string]any) {
		p["server"] = "127.0.0.1"
		p["server_port"] = env.exitCPort
		p["username"] = "rg-user-c"
		p["password"] = "rg-pass-c"
	}), "", "admin", "panel.example"); err != nil {
		t.Fatalf("hot IP switch: %v", err)
	}
	if corePtr.GetInstance() != boxBefore {
		t.Fatal("hot IP switch replaced the Box")
	}
	if line := traffic.add(t, aNew, uint64(env.clientA.Id), "out-RG-001", "a-old-ip-stream"); !strings.HasPrefix(line, "EXIT-RG-A") {
		t.Fatalf("existing A stream after IP switch = %q", line)
	}
	aNewIP := hotRouteOpenStream(t, env, env.clientA.UUID)
	if line := traffic.add(t, aNewIP, uint64(env.clientA.Id), "out-RG-001", "a-new-ip"); !strings.HasPrefix(line, "EXIT-RG-C") {
		t.Fatalf("A new stream after IP switch = %q", line)
	}
	if line := traffic.add(t, bLong, uint64(env.clientB.Id), "out-RG-002", "b-after-ip"); !strings.HasPrefix(line, "EXIT-RG-B") {
		t.Fatalf("B long after IP switch = %q", line)
	}
	if line := traffic.add(t, bobLong, uint64(env.bob.Id), "direct", "bob-after-ip"); line != "bob-after-ip!" {
		t.Fatalf("Bob long after IP switch = %q", line)
	}

	// Phase 4: hot rebind A to a fresh unbound outbound pointing at exit B.
	newOut := fmt.Sprintf(`{"type":"socks","tag":"hot-target","server":"127.0.0.1","server_port":%d,"username":"rg-user-b","password":"rg-pass-b"}`, env.exitBPort)
	if _, err := env.cfg.Save("outbounds", "new", json.RawMessage(newOut), "", "admin", "panel.example"); err != nil {
		t.Fatalf("add outbound: %v", err)
	}
	var outRow, oldOut model.Outbound
	if err := env.db.Where("tag = ?", "hot-target").First(&outRow).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.db.Where("tag = ?", "out-RG-001").First(&oldOut).Error; err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"action":"rebindOutbounds","target":{"ids":[%d]},"params":{"dryRun":false,"pairs":[{"clientId":%d,"expectedOutboundId":%d,"outboundId":%d}]}}`,
		env.clientA.Id, env.clientA.Id, oldOut.Id, outRow.Id)
	res, ce := (&ClientResourceService{}).ClientBatch(json.RawMessage(body), "admin", "hot-rebind")
	if ce != nil || res.Apply.State != "applied" {
		t.Fatalf("hot rebind res=%+v ce=%+v", res, ce)
	}
	if corePtr.GetInstance() != boxBefore {
		t.Fatal("hot rebind replaced the Box")
	}
	aRebound := hotRouteOpenStream(t, env, env.clientA.UUID)
	if line := traffic.add(t, aRebound, uint64(env.clientA.Id), "hot-target", "a-rebound"); !strings.HasPrefix(line, "EXIT-RG-B") {
		t.Fatalf("A after rebind = %q", line)
	}
	if line := traffic.add(t, bLong, uint64(env.clientB.Id), "out-RG-002", "b-after-rebind"); !strings.HasPrefix(line, "EXIT-RG-B") {
		t.Fatalf("B long after rebind = %q", line)
	}
	if line := traffic.add(t, bobLong, uint64(env.bob.Id), "direct", "bob-after-rebind"); line != "bob-after-rebind!" {
		t.Fatalf("Bob long after rebind = %q", line)
	}

	// Phase 5: hot delete A; only A is revoked, B/Bob streams continue.
	if _, err := env.cfg.Save("clients", "del", jsonRawUint(env.clientA.Id), "", "admin", "panel.example"); err != nil {
		t.Fatalf("hot delete: %v", err)
	}
	if corePtr.GetInstance() != boxBefore {
		t.Fatal("hot delete replaced the Box")
	}
	if line := traffic.add(t, bLong, uint64(env.clientB.Id), "out-RG-002", "b-after-delete"); !strings.HasPrefix(line, "EXIT-RG-B") {
		t.Fatalf("B long after delete = %q", line)
	}
	if line := traffic.add(t, bobLong, uint64(env.bob.Id), "direct", "bob-after-delete"); line != "bob-after-delete!" {
		t.Fatalf("Bob long after delete = %q", line)
	}
	if !routeGuardRejected(t, env.inboundPort, env.clientA.UUID, env.echoPort) {
		t.Fatal("deleted A still accepted")
	}

	// Usage and real outbound statistics must match the measured bytes exactly:
	// no loss, no double count, and no internal dispatcher tag.
	final := tracker.ReadTrafficBatch()
	if final.ID <= base.ID || final.Instance != base.Instance {
		t.Fatalf("final traffic batch id/instance = %d/%q base=%d/%q", final.ID, final.Instance, base.ID, base.Instance)
	}
	for _, tc := range []struct {
		name string
		id   uint64
	}{
		{"A", uint64(env.clientA.Id)},
		{"B", uint64(env.clientB.Id)},
		{"Bob", uint64(env.bob.Id)},
	} {
		wantUp, wantDown := traffic.users[tc.id][0], traffic.users[tc.id][1]
		gotUp, gotDown := hotRouteBatchUserSum(final, tc.id)
		if gotUp != wantUp || gotDown != wantDown {
			t.Fatalf("%s usage = %d/%d, want %d/%d (batch=%+v)", tc.name, gotUp, gotDown, wantUp, wantDown, final.Users)
		}
	}
	for _, tag := range []string{"out-RG-001", "hot-target", "out-RG-002", "direct"} {
		wantUp, wantDown := traffic.tags[tag][0], traffic.tags[tag][1]
		gotUp, gotDown := hotRouteBatchOutboundSum(final, tag)
		if gotUp != wantUp || gotDown != wantDown {
			t.Fatalf("outbound %s stats = %d/%d, want %d/%d (batch=%+v)", tag, gotUp, gotDown, wantUp, wantDown, final.Outbound)
		}
	}
	if up, down := hotRouteBatchOutboundSum(final, managedRouteOutboundTagForTest); up != 0 || down != 0 {
		t.Fatalf("internal dispatcher tag appeared in outbound stats: %d/%d", up, down)
	}
}

func TestManagedRouteHotReplaceDeleteAndRebind(t *testing.T) {
	env := routeOutboundSetup(t)
	boxBefore := corePtr.GetInstance()
	bobLong := routeGuardOpenBobLongStream(t, env.routeGuardEnv)
	// IP change of bound A via the panel outbound edit entry.
	if _, err := env.cfg.Save("outbounds", "edit", routeOutboundEditPayload(t, routeOutboundRow(t, env.db, "out-RG-001"), func(p map[string]any) {
		p["server"] = "127.0.0.1"
		p["server_port"] = env.exitCPort
		p["username"] = "rg-user-c"
		p["password"] = "rg-pass-c"
	}), "", "admin", "panel.example"); err != nil {
		t.Fatalf("hot IP switch: %v", err)
	}
	if corePtr.GetInstance() != boxBefore {
		t.Fatal("hot IP switch replaced the Box")
	}
	if got := routeGuardProbe(t, env.inboundPort, env.clientA.UUID, env.echoPort, "ip-a"); got != "EXIT-RG-C" {
		t.Fatalf("A after IP switch = %q", got)
	}
	if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "ip-b"); got != "EXIT-RG-B" {
		t.Fatalf("B after IP switch = %q", got)
	}
	bobLong.exchange(t, "after-ip")

	// Rebind A to a fresh unbound outbound and delete A; only A is revoked.
	newOut := fmt.Sprintf(`{"type":"socks","tag":"hot-target","server":"127.0.0.1","server_port":%d,"username":"rg-user-b","password":"rg-pass-b"}`, env.exitBPort)
	if _, err := env.cfg.Save("outbounds", "new", json.RawMessage(newOut), "", "admin", "panel.example"); err != nil {
		t.Fatalf("add outbound: %v", err)
	}
	var outRow model.Outbound
	if err := env.db.Where("tag = ?", "hot-target").First(&outRow).Error; err != nil {
		t.Fatal(err)
	}
	var oldOut model.Outbound
	if err := env.db.Where("tag = ?", "out-RG-001").First(&oldOut).Error; err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"action":"rebindOutbounds","target":{"ids":[%d]},"params":{"dryRun":false,"pairs":[{"clientId":%d,"expectedOutboundId":%d,"outboundId":%d}]}}`,
		env.clientA.Id, env.clientA.Id, oldOut.Id, outRow.Id)
	res, ce := (&ClientResourceService{}).ClientBatch(json.RawMessage(body), "admin", "hot-rebind")
	if ce != nil {
		t.Fatalf("hot rebind: %+v", ce)
	}
	if res.Apply.State != "applied" {
		t.Fatalf("hot rebind apply = %+v", res.Apply)
	}
	if corePtr.GetInstance() != boxBefore {
		t.Fatal("hot rebind replaced the Box")
	}
	bobLong.exchange(t, "after-rebind")
	if got := routeGuardProbe(t, env.inboundPort, env.clientA.UUID, env.echoPort, "rebind-a"); got != "EXIT-RG-B" {
		t.Fatalf("A after rebind = %q", got)
	}
	if _, err := env.cfg.Save("clients", "del", jsonRawUint(env.clientA.Id), "", "admin", "panel.example"); err != nil {
		t.Fatalf("hot delete: %v", err)
	}
	if corePtr.GetInstance() != boxBefore {
		t.Fatal("hot delete replaced the Box")
	}
	bobLong.exchange(t, "after-delete")
	if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "del-b"); got != "EXIT-RG-B" {
		t.Fatalf("B after delete = %q", got)
	}
	if got := routeGuardProbe(t, env.inboundPort, env.bob.UUID, env.echoPort, "del-bob"); got != "DIRECT-ECHO" {
		t.Fatalf("Bob after delete = %q", got)
	}
	if !routeGuardRejected(t, env.inboundPort, env.clientA.UUID, env.echoPort) {
		t.Fatal("deleted A still accepted")
	}
}

func jsonRawUint(id uint) []byte {
	return []byte(fmt.Sprint(id))
}

func TestManagedRouteHotImportBatch(t *testing.T) {
	env := routeGuardSetup(t)
	boxBefore := corePtr.GetInstance()
	bobLong := routeGuardOpenBobLongStream(t, env)
	req := iv2ImportRequest(env.inbound.Id, "HOT",
		fmt.Sprintf("127.0.0.1:%d:rg-user-a:rg-pass-a", env.exitAPort),
		fmt.Sprintf("127.0.0.1:%d:rg-user-b:rg-pass-b", env.exitBPort),
	)
	res, ierr := (&ImportService{}).Import(req, "admin", "hot-import", "panel.example")
	if ierr != nil {
		t.Fatalf("hot import: %+v", ierr)
	}
	if res.Core.Status != "applied" {
		t.Fatalf("hot import core = %+v", res.Core)
	}
	if corePtr.GetInstance() != boxBefore {
		t.Fatal("hot import replaced the Box")
	}
	bobLong.exchange(t, "after-import")
	var newClient model.Client
	if err := env.db.Where("name = ?", "HOT-001").First(&newClient).Error; err != nil {
		t.Fatal(err)
	}
	if got := routeGuardProbe(t, env.inboundPort, newClient.UUID, env.echoPort, "hot-new"); got != "EXIT-RG-A" {
		t.Fatalf("new imported exit = %q", got)
	}
	if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "hot-b"); got != "EXIT-RG-B" {
		t.Fatalf("B exit = %q", got)
	}
	if got := routeGuardProbe(t, env.inboundPort, env.bob.UUID, env.echoPort, "hot-bob"); got != "DIRECT-ECHO" {
		t.Fatalf("Bob exit = %q", got)
	}
}

func TestManagedRouteHotSwitchFailureKeepsOldState(t *testing.T) {
	env := routeOutboundSetup(t)
	boxBefore := corePtr.GetInstance()
	bobLong := routeGuardOpenBobLongStream(t, env.routeGuardEnv)
	coreApplyApplyHook = func(version uint64, kind, target string) error {
		if kind == "outbound_upsert" && target == "out-RG-001" {
			return fmt.Errorf("injected switch failure")
		}
		return nil
	}
	_, err := env.cfg.Save("outbounds", "edit", routeOutboundEditPayload(t, routeOutboundRow(t, env.db, "out-RG-001"), func(p map[string]any) {
		p["server"] = "127.0.0.1"
		p["server_port"] = env.exitCPort
		p["username"] = "rg-user-c"
		p["password"] = "rg-pass-c"
	}), "", "admin", "panel.example")
	coreApplyApplyHook = nil
	if err != nil {
		t.Fatalf("save with failed apply should still commit: %v", err)
	}
	if corePtr.GetInstance() != boxBefore {
		t.Fatal("failed switch replaced the Box")
	}
	bobLong.exchange(t, "after-fail")
	if got := routeGuardProbe(t, env.inboundPort, env.clientA.UUID, env.echoPort, "fail-a"); got != "EXIT-RG-A" {
		t.Fatalf("A after failed switch = %q, want old EXIT-RG-A", got)
	}
	if _, err := RetryCoreApply(); err != nil {
		t.Fatalf("retry failed switch: %v", err)
	}
	if got := routeGuardProbe(t, env.inboundPort, env.clientA.UUID, env.echoPort, "retry-a"); got != "EXIT-RG-C" {
		t.Fatalf("A after retry = %q, want EXIT-RG-C", got)
	}
}

func TestMaintenanceTrueBlocksStartUntilExplicitRecovery(t *testing.T) {
	db, _, _ := setupProductionApplyCore(t, nil)
	cfg := &ConfigService{}
	if err := cfg.StopCore(); err != nil {
		t.Fatalf("stop core: %v", err)
	}
	if err := (&SettingService{}).SetMaintenance(true); err != nil {
		t.Fatalf("seed maintenance=true: %v", err)
	}
	if corePtr.IsRunning() {
		t.Fatal("core still running before start attempt")
	}
	// Boot/watchdog StartCore must not clear legacy maintenance or start core.
	if err := cfg.StartCore(); err != nil {
		t.Fatalf("StartCore under maintenance: %v", err)
	}
	if corePtr.IsRunning() {
		t.Fatal("StartCore ignored maintenance=true and started the core")
	}
	stored, err := (&SettingService{}).GetMaintenance()
	if err != nil {
		t.Fatal(err)
	}
	if !stored {
		t.Fatal("StartCore cleared historical maintenance=true")
	}
	// Only an explicit recovery clears maintenance and starts.
	if err := cfg.SetMaintenance(false); err != nil {
		t.Fatalf("explicit recovery: %v", err)
	}
	if !corePtr.IsRunning() {
		t.Fatal("explicit recovery did not start core")
	}
	stored, err = (&SettingService{}).GetMaintenance()
	if err != nil {
		t.Fatal(err)
	}
	if stored {
		t.Fatal("explicit recovery did not clear maintenance")
	}
	_ = db
}
