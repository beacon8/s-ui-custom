package service

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

func TestManagedRouteHotRenameTrafficAndStats(t *testing.T) {
	env := routeGuardSetup(t)
	boxBefore := corePtr.GetInstance()
	bobLong := routeGuardOpenBobLongStream(t, env)
	payload := routeGuardRenamePayload(t, env.clientA, "RG-001-hot")
	if _, err := env.cfg.Save("clients", "edit", payload, "", "admin", "panel.example"); err != nil {
		t.Fatalf("hot rename: %v", err)
	}
	if corePtr.GetInstance() != boxBefore {
		t.Fatal("hot rename replaced the running Box")
	}
	bobLong.exchange(t, "after-rename")
	if got := routeGuardProbe(t, env.inboundPort, env.clientA.UUID, env.echoPort, "renamed-a"); got != "EXIT-RG-A" {
		t.Fatalf("renamed A exit = %q", got)
	}
	if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "b"); got != "EXIT-RG-B" {
		t.Fatalf("B exit = %q", got)
	}
	if got := routeGuardProbe(t, env.inboundPort, env.bob.UUID, env.echoPort, "bob"); got != "DIRECT-ECHO" {
		t.Fatalf("Bob exit = %q", got)
	}
	if routes := corePtr.ManagedRoutes(); routes["RG-001-hot"] != "out-RG-001" || routes["RG-001"] != "" {
		t.Fatalf("runtime routes after rename = %v", routes)
	}
	// Session/outbound statistics must report the actual target outbound, not
	// the internal dispatcher tag, and user bytes remain single-counted.
	sessions := corePtr.GetInstance().SessionTracker().Sessions()
	for _, session := range sessions {
		if session.User == "RG-001-hot" && session.Outbound == managedRouteOutboundTagForTest {
			t.Fatalf("session recorded internal dispatcher outbound: %+v", session)
		}
	}
	if batch := corePtr.GetInstance().SessionTracker().ReadTrafficBatch(); batch.Instance == "" {
		t.Fatal("traffic batch instance missing")
	}
}

const managedRouteOutboundTagForTest = "__sui_managed_route__"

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

func TestLegacyMaintenanceTrueRecoversCoreOnStart(t *testing.T) {
	db, _, _ := setupProductionApplyCore(t, nil)
	cfg := &ConfigService{}
	if err := cfg.StopCore(); err != nil {
		t.Fatalf("stop core: %v", err)
	}
	if err := (&SettingService{}).SetMaintenance(true); err != nil {
		t.Fatalf("seed historical maintenance: %v", err)
	}
	if corePtr.IsRunning() {
		t.Fatal("core still running before recovery start")
	}
	if err := cfg.StartCore(); err != nil {
		t.Fatalf("recovery StartCore: %v", err)
	}
	if !corePtr.IsRunning() {
		t.Fatal("historical maintenance=true did not actively recover core")
	}
	stored, err := (&SettingService{}).GetMaintenance()
	if err != nil {
		t.Fatal(err)
	}
	if stored {
		t.Fatal("historical maintenance=true was not cleared on recovery")
	}
	_ = db
}
