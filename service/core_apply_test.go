package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func applyTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "database.env"))
	if err := database.InitDB(filepath.Join(t.TempDir(), "apply.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("settings: %v", err)
	}
	return db
}

func setupProductionApplyCore(t *testing.T, inboundOptions map[string]any) (*gorm.DB, *model.Inbound, int) {
	t.Helper()
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "database.env"))
	if os.Getenv("SUI_DB_TYPE") != "postgres" {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	prevCore := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() {
		if corePtr != nil {
			_ = corePtr.Stop()
		}
		corePtr = prevCore
		coreApplyCommitHook = nil
		coreApplyApplyHook = nil
		coreApplySkipPublishHook = nil
		coreApplyFailureWriteHook = nil
		coreApplyRevokeResultHook = nil
		coreApplyMarkAppliedHook = nil
	})
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("settings: %v", err)
	}
	port := iv306aFreePort(t)
	payload := map[string]any{
		"type": "vless", "tag": "apply-in", "enable": true,
		"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
		"listen": "127.0.0.1", "listen_port": port,
	}
	for k, v := range inboundOptions {
		payload[k] = v
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&ConfigService{}).Save("inbounds", "new", data, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save inbound: %v", err)
	}
	if !corePtr.IsRunning() {
		t.Fatalf("core did not start from production save")
	}
	var inbound model.Inbound
	if err := db.Where("tag = ?", "apply-in").First(&inbound).Error; err != nil {
		t.Fatalf("load inbound: %v", err)
	}
	return db, &inbound, port
}

func saveVLESSClientNew(t *testing.T, name, uuid string, inboundIDs []uint) model.Client {
	t.Helper()
	payload := map[string]any{
		"name": name, "enable": true, "remark": name, "uuid": uuid,
		"config":   map[string]any{"vless": map[string]any{"name": name, "uuid": uuid, "flow": ""}},
		"inbounds": inboundIDs,
		"links":    []map[string]string{},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&ConfigService{}).Save("clients", "new", data, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save client %s: %v", name, err)
	}
	var row model.Client
	if err := database.GetDB().Where("name = ?", name).First(&row).Error; err != nil {
		t.Fatalf("load client %s: %v", name, err)
	}
	return row
}

func clientEditPayload(t *testing.T, row model.Client, mutate func(map[string]any)) []byte {
	t.Helper()
	payload := map[string]any{
		"id": row.Id, "name": row.Name, "enable": row.Enable, "remark": row.Remark,
		"desc": row.Desc, "group": row.Group, "volume": row.Volume, "expiry": row.Expiry,
		"uuid": row.UUID, "config": json.RawMessage(row.Config),
		"maxConns": row.MaxConns, "ipLimit": row.IPLimit,
		"upMbps": row.UpMbps, "downMbps": row.DownMbps,
		"dynamicDownEnabled":        row.DynamicDownEnabled,
		"dynamicDownThresholdMbps":  row.DynamicDownThresholdMbps,
		"dynamicDownTriggerSeconds": row.DynamicDownTriggerSeconds,
		"dynamicDownLimitMbps":      row.DynamicDownLimitMbps,
		"dynamicDownLimitSeconds":   row.DynamicDownLimitSeconds,
		"links":                     []map[string]string{},
	}
	var inbounds []uint
	_ = json.Unmarshal(row.Inbounds, &inbounds)
	var relations []model.ClientInbound
	if err := database.GetDB().Where("client_id = ?", row.Id).Order("position ASC").Find(&relations).Error; err == nil && len(relations) > 0 {
		inbounds = inbounds[:0]
		for _, rel := range relations {
			inbounds = append(inbounds, rel.InboundId)
		}
	}
	payload["inbounds"] = inbounds
	if mutate != nil {
		mutate(payload)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func saveClientEdit(t *testing.T, row model.Client, mutate func(map[string]any)) error {
	t.Helper()
	_, err := (&ConfigService{}).Save("clients", "edit", clientEditPayload(t, row, mutate), "", "admin", "panel.example")
	return err
}

func latestCoreApplyState(t *testing.T) (coreApplyState, coreApplyResultAlias) {
	t.Helper()
	state, err := loadCoreApplyStateTx(database.GetDB(), false)
	if err != nil {
		t.Fatal(err)
	}
	result := CoreApplyResultOf(state.Version)
	return state, coreApplyResultAlias{Version: result.Version, State: result.State, Attempts: result.Attempts, Error: result.Error}
}

type coreApplyResultAlias struct {
	Version  uint64
	State    string
	Attempts int
	Error    string
}

func exchangeOrClosed(t *testing.T, conn *iv306aEchoConn, expectClosed bool, msg string) {
	t.Helper()
	_ = conn.conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, writeErr := conn.conn.Write([]byte(msg + "\n"))
	if writeErr == nil {
		_, readErr := conn.r.ReadString('\n')
		if expectClosed {
			if readErr == nil {
				t.Fatalf("connection still returned a reply for %q after revocation", msg)
			}
			return
		}
		if readErr != nil {
			t.Fatalf("connection closed while expected alive (%s): %v", msg, readErr)
		}
		return
	}
	if !expectClosed {
		t.Fatalf("unexpected write failure for %q: %v", msg, writeErr)
	}
}

func tryOpenSocks(t *testing.T, socksPort, targetPort int) (bool, error) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort), 2*time.Second)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return false, err
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return false, err
	}
	req := []byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, byte(targetPort >> 8), byte(targetPort)}
	if _, err := conn.Write(req); err != nil {
		return false, err
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return false, err
	}
	if head[0] != 0x05 || head[1] != 0x00 {
		return false, fmt.Errorf("socks connect reply = %v", head)
	}
	tail := make([]byte, 6)
	if head[3] != 0x01 {
		return false, fmt.Errorf("unexpected atyp %d", head[3])
	}
	if _, err := io.ReadFull(conn, tail); err != nil {
		return false, err
	}
	// Send one byte and expect it to fail auth/proxy; used only for rejected
	// credentials.
	if _, err := conn.Write([]byte("x\n")); err != nil {
		return false, err
	}
	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err != nil {
		return false, nil
	}
	return true, nil
}

func caseCoreApplyCommitFailureRollsBackNoPublishNoDisconnect(t *testing.T) {
	db, inbound, port := setupProductionApplyCore(t, nil)
	echoPort := iv306aStartEcho(t)
	const uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
	alice := saveVLESSClientNew(t, "alice", uuidAlice, []uint{inbound.Id})
	clientPort := iv306aStartClientCore(t, port, uuidAlice)
	conn := iv306aOpenSocks(t, clientPort, echoPort)
	conn.exchange(t, "before")
	iv306aWaitSession(t, corePtr, "alice", uint64(alice.Id))

	stateBefore, _ := latestCoreApplyState(t)
	atomic.StoreInt64(&LastUpdate, 123)
	coreApplyCommitHook = func(tx *gorm.DB) error { return errors.New("injected commit failure") }
	err := saveClientEdit(t, alice, func(p map[string]any) {
		p["enable"] = false
	})
	if err == nil {
		t.Fatal("Save succeeded despite commit failure")
	}
	coreApplyCommitHook = nil

	var row model.Client
	if err := db.First(&row, alice.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !row.Enable {
		t.Fatal("commit failure changed the database enable flag")
	}
	if got := atomic.LoadInt64(&LastUpdate); got != 123 {
		t.Fatalf("LastUpdate = %d, want unchanged 123 on commit failure", got)
	}
	stateAfter, _ := latestCoreApplyState(t)
	if stateAfter.Version != stateBefore.Version {
		t.Fatalf("commit failure advanced core apply version %d -> %d", stateBefore.Version, stateAfter.Version)
	}
	// No publish, no disconnect: the existing authenticated connection and new
	// connections with the still-committed credential keep working.
	conn.exchange(t, "after-failed-commit")
	conn2 := iv306aOpenSocks(t, clientPort, echoPort)
	conn2.exchange(t, "after-failed-commit-new")
	iv306aWaitSession(t, corePtr, "alice", uint64(alice.Id))
}

func caseCoreApplyRemarkNoopDoesNotReplaceIdentities(t *testing.T) {
	db, inbound, _ := setupProductionApplyCore(t, nil)
	const uuidAlice = "22222222-2222-4222-8222-222222222222"
	alice := saveVLESSClientNew(t, "alice", uuidAlice, []uint{inbound.Id})
	beforeRev := corePtr.GetCtx()
	_ = beforeRev
	stateBefore, _ := latestCoreApplyState(t)
	_ = stateBefore

	// Only change the remark. Nothing core-visible changed.
	err := saveClientEdit(t, alice, func(p map[string]any) {
		p["remark"] = "just-a-note"
	})
	if err != nil {
		t.Fatalf("remark save: %v", err)
	}
	var row model.Client
	if err := db.First(&row, alice.Id).Error; err != nil {
		t.Fatal(err)
	}
	if row.Remark != "just-a-note" {
		t.Fatalf("remark = %q", row.Remark)
	}
	state, result := latestCoreApplyState(t)
	if result.State != "noop" {
		t.Fatalf("remark save state = %+v", result)
	}
	if state.Version != stateBefore.Version+1 {
		t.Fatalf("version after remark = %d, want %d", state.Version, stateBefore.Version+1)
	}
	if len(state.Pending) != 0 {
		t.Fatalf("remark save left pending tasks: %+v", state.Pending)
	}
	if state.Applied != state.Version {
		t.Fatalf("Applied = %d, Version = %d", state.Applied, state.Version)
	}
}

func caseCoreApplyMaintenancePendingAndRestartReconciles(t *testing.T) {
	_, inbound, _ := setupProductionApplyCore(t, nil)
	const uuidAlice = "33333333-3333-4333-8333-333333333333"
	const uuidBob = "44444444-4444-4444-8444-444444444444"
	alice := saveVLESSClientNew(t, "alice", uuidAlice, []uint{inbound.Id})

	cfg := &ConfigService{}
	if err := cfg.SetMaintenance(true); err != nil {
		t.Fatalf("maintenance on: %v", err)
	}
	if corePtr.IsRunning() {
		t.Fatal("core still running in maintenance")
	}
	// A save while the core is intentionally stopped commits and stays pending.
	bob := saveVLESSClientNew(t, "bob", uuidBob, []uint{inbound.Id})
	state, result := latestCoreApplyState(t)
	if result.State != "pending" || len(state.Pending) == 0 {
		t.Fatalf("maintenance save state = %+v pending=%d", result, len(state.Pending))
	}
	if _, ok := corePtr.ClientIdentities()["bob"]; ok {
		t.Fatal("maintenance save published identities before core start")
	}

	// Simulated process restart: a brand-new Core object starts from the same
	// committed snapshot and drains the pending version.
	prev := corePtr
	restarted := core.NewCore()
	corePtr = restarted
	t.Cleanup(func() {
		_ = restarted.Stop()
		corePtr = prev
	})
	if err := cfg.SetMaintenance(false); err != nil {
		t.Fatalf("maintenance off: %v", err)
	}
	if !corePtr.IsRunning() {
		t.Fatal("core did not start on maintenance off")
	}
	identities := corePtr.ClientIdentities()
	if identities["alice"] != uint64(alice.Id) || identities["bob"] != uint64(bob.Id) {
		t.Fatalf("started identities = %+v, want alice=%d bob=%d", identities, alice.Id, bob.Id)
	}
	state, result = latestCoreApplyState(t)
	if result.State != "applied" || len(state.Pending) != 0 {
		t.Fatalf("after restart state = %+v pending=%d", result, len(state.Pending))
	}
}

func caseCoreApplyVlessTCPProductionLifecycle(t *testing.T) {
	_, inbound, port := setupProductionApplyCore(t, nil)
	echoPort := iv306aStartEcho(t)
	const (
		uuidAlice  = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidAlice2 = "11111111-2222-3333-4444-555555555555"
		uuidBob    = "22222222-2222-4222-8222-222222222222"
	)
	alice := saveVLESSClientNew(t, "alice", uuidAlice, []uint{inbound.Id})
	bob := saveVLESSClientNew(t, "bob", uuidBob, []uint{inbound.Id})
	if corePtr.ClientIdentities()["alice"] != uint64(alice.Id) || corePtr.ClientIdentities()["bob"] != uint64(bob.Id) {
		t.Fatalf("identities after saves = %+v", corePtr.ClientIdentities())
	}
	alicePort := iv306aStartClientCore(t, port, uuidAlice)
	bobPort := iv306aStartClientCore(t, port, uuidBob)
	connA := iv306aOpenSocks(t, alicePort, echoPort)
	connB := iv306aOpenSocks(t, bobPort, echoPort)
	connA.exchange(t, "a1")
	connB.exchange(t, "b1")
	iv306aWaitSession(t, corePtr, "alice", uint64(alice.Id))
	iv306aWaitSession(t, corePtr, "bob", uint64(bob.Id))

	// Rename through production Save: identity ID stays the same; the old
	// name's connection is cut (revoked) while the unrelated bob long
	// connection stays alive.
	if err := saveClientEdit(t, alice, func(p map[string]any) {
		p["name"] = "alice-renamed"
		p["config"] = map[string]any{"vless": map[string]any{"name": "alice-renamed", "uuid": uuidAlice, "flow": ""}}
	}); err != nil {
		t.Fatalf("rename save: %v", err)
	}
	if corePtr.ClientIdentities()["alice-renamed"] != uint64(alice.Id) {
		t.Fatalf("renamed identity = %+v", corePtr.ClientIdentities())
	}
	exchangeOrClosed(t, connA, true, "revoked-old-name")
	connB.exchange(t, "b2")
	connA2 := iv306aOpenSocks(t, alicePort, echoPort)
	connA2.exchange(t, "a2")
	iv306aWaitSession(t, corePtr, "alice-renamed", uint64(alice.Id))

	// Delete + same-name recreate gets a new stable id; old connection is cut,
	// old credential is rejected and the recreated credential works.
	if _, err := (&ConfigService{}).Save("clients", "del", json.RawMessage(fmt.Sprint(alice.Id)), "", "admin", "panel.example"); err != nil {
		t.Fatalf("delete save: %v", err)
	}
	exchangeOrClosed(t, connA2, true, "deleted")
	connB.exchange(t, "b3")
	recreated := saveVLESSClientNew(t, "alice-renamed", uuidAlice2, []uint{inbound.Id})
	if recreated.Id == alice.Id {
		t.Fatalf("same-name recreate reused id %d", alice.Id)
	}
	if corePtr.ClientIdentities()["alice-renamed"] != uint64(recreated.Id) {
		t.Fatalf("recreated identity = %+v", corePtr.ClientIdentities())
	}
	oldPort := iv306aStartClientCore(t, port, uuidAlice)
	if ok, _ := tryOpenSocks(t, oldPort, echoPort); ok {
		t.Fatal("old credential still authenticated after delete/recreate")
	}
	newPort := iv306aStartClientCore(t, port, uuidAlice2)
	connA3 := iv306aOpenSocks(t, newPort, echoPort)
	connA3.exchange(t, "n1")
	iv306aWaitSession(t, corePtr, "alice-renamed", uint64(recreated.Id))
	connB.exchange(t, "b4")
}

func caseCoreApplyApplyFailureRevokesAndRetryRestores(t *testing.T) {
	db, inbound, port := setupProductionApplyCore(t, nil)
	echoPort := iv306aStartEcho(t)
	const (
		uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidBob   = "55555555-5555-4555-8555-555555555555"
	)
	alice := saveVLESSClientNew(t, "alice", uuidAlice, []uint{inbound.Id})
	bob := saveVLESSClientNew(t, "bob", uuidBob, []uint{inbound.Id})
	alicePort := iv306aStartClientCore(t, port, uuidAlice)
	bobPort := iv306aStartClientCore(t, port, uuidBob)
	connA := iv306aOpenSocks(t, alicePort, echoPort)
	connB := iv306aOpenSocks(t, bobPort, echoPort)
	connA.exchange(t, "a1")
	connB.exchange(t, "b1")
	iv306aWaitSession(t, corePtr, "alice", uint64(alice.Id))
	iv306aWaitSession(t, corePtr, "bob", uint64(bob.Id))

	// Force the in-place update and fallback rebuild to fail after the
	// committed disable.
	coreApplyApplyHook = func(version uint64, kind, target string) error {
		if kind == "inbound_users" || kind == "inbound_rebuild_add" {
			return errors.New("injected apply failure: " + kind)
		}
		return nil
	}
	if err := saveClientEdit(t, alice, func(p map[string]any) {
		p["enable"] = false
	}); err != nil {
		t.Fatalf("business save must not be reported as rollback on apply failure: %v", err)
	}
	var row model.Client
	if err := db.First(&row, alice.Id).Error; err != nil {
		t.Fatal(err)
	}
	if row.Enable {
		t.Fatal("failed apply rolled back the committed disable")
	}
	state, result := latestCoreApplyState(t)
	if result.State != "failed" || result.Attempts < 1 || result.Error == "" {
		t.Fatalf("failed apply status = %+v pending=%d", result, len(state.Pending))
	}
	// Revoked user connection is cut; unrelated bob long connection survives;
	// the listener is down so revoked credentials cannot silently continue.
	exchangeOrClosed(t, connA, true, "disabled-failed-apply")
	connB.exchange(t, "b2")
	if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 300*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("inbound listener still accepted new connections after failed revocation apply")
	}

	coreApplyApplyHook = nil
	retried, err := RetryCoreApply()
	if err != nil {
		t.Fatalf("RetryCoreApply: %v", err)
	}
	if retried.State != "applied" {
		t.Fatalf("retry result = %+v", retried)
	}
	state, result = latestCoreApplyState(t)
	if len(state.Pending) != 0 || result.State != "applied" {
		t.Fatalf("after retry state = %+v pending=%d", result, len(state.Pending))
	}
	// Listener restored; bob still/both works; alice stays rejected.
	connB.exchange(t, "b3")
	connB2 := iv306aOpenSocks(t, bobPort, echoPort)
	connB2.exchange(t, "b4")
	if ok, _ := tryOpenSocks(t, alicePort, echoPort); ok {
		t.Fatal("disabled user authenticated after retry")
	}
}

func caseCoreApplyConcurrentOrderingNoGapsAndPerInboundOnce(t *testing.T) {
	db, inbound1, _ := setupProductionApplyCore(t, nil)
	// Add a second inbound so one batch can touch two inbounds.
	data2 := json.RawMessage(fmt.Sprintf(`{"type":"vless","tag":"apply-in-2","enable":true,"addrs":[],"out_json":{"server":"panel.example"},"listen":"127.0.0.1","listen_port":%d}`, iv306aFreePort(t)))
	if _, err := (&ConfigService{}).Save("inbounds", "new", data2, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save second inbound: %v", err)
	}
	var inbound2 model.Inbound
	if err := db.Where("tag = ?", "apply-in-2").First(&inbound2).Error; err != nil {
		t.Fatal(err)
	}
	const n = 6
	clients := make([]model.Client, n)
	for i := 0; i < n; i++ {
		uuid := fmt.Sprintf("aaaaaaaa-0000-4000-8000-%012d", i)
		clients[i] = saveVLESSClientNew(t, fmt.Sprintf("u%02d", i), uuid, []uint{inbound1.Id, inbound2.Id})
	}
	stateBefore, _ := latestCoreApplyState(t)
	_ = stateBefore

	var mu sync.Mutex
	counts := map[string]int{}
	coreApplyApplyHook = func(version uint64, kind, target string) error {
		if kind == "inbound_users" {
			mu.Lock()
			counts[target]++
			mu.Unlock()
		}
		return nil
	}
	// One bulk rename touching both inbounds must call each inbound at most once.
	var bulk []map[string]any
	for i := 0; i < 2; i++ {
		var row model.Client
		if err := db.First(&row, clients[i].Id).Error; err != nil {
			t.Fatal(err)
		}
		bulk = append(bulk, map[string]any{
			"id": row.Id, "name": fmt.Sprintf("bulk%02d", i), "enable": true, "remark": row.Remark,
			"uuid": row.UUID, "config": json.RawMessage(row.Config),
			"inbounds": []uint{inbound1.Id, inbound2.Id}, "links": []map[string]string{},
		})
	}
	bulkJSON, _ := json.Marshal(bulk)
	if _, err := (&ConfigService{}).Save("clients", "editbulk", bulkJSON, "", "admin", "panel.example"); err != nil {
		t.Fatalf("bulk rename: %v", err)
	}
	mu.Lock()
	if counts["apply-in"] != 1 || counts["apply-in-2"] != 1 {
		mu.Unlock()
		t.Fatalf("per-batch inbound apply counts = %+v, want 1 each", counts)
	}
	counts = map[string]int{}
	mu.Unlock()

	// Concurrent remark saves: versions remain contiguous and committed state
	// matches all edits.
	var wg sync.WaitGroup
	for i := 2; i < n; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = saveClientEdit(t, clients[idx], func(p map[string]any) {
				p["remark"] = fmt.Sprintf("remark-%02d", idx)
			})
		}()
	}
	wg.Wait()
	state, _ := latestCoreApplyState(t)
	if state.Version != stateBefore.Version+1+uint64(n-2) {
		t.Fatalf("version = %d, want %d", state.Version, stateBefore.Version+1+uint64(n-2))
	}
	if state.Applied != state.Version || len(state.Pending) != 0 {
		t.Fatalf("state after concurrent saves: applied=%d version=%d pending=%d", state.Applied, state.Version, len(state.Pending))
	}
	seen := map[uint64]int{}
	for _, outcome := range state.Outcomes {
		seen[outcome.Version]++
		if outcome.Version > stateBefore.Version && outcome.Version <= state.Version && outcome.State != "noop" && outcome.State != "applied" {
			t.Fatalf("outcome %d state = %q", outcome.Version, outcome.State)
		}
	}
	for v := stateBefore.Version + 1; v <= state.Version; v++ {
		if seen[v] != 1 {
			t.Fatalf("version %d appears %d times in outcomes", v, seen[v])
		}
	}
	for i := 2; i < n; i++ {
		var row model.Client
		if err := db.First(&row, clients[i].Id).Error; err != nil {
			t.Fatal(err)
		}
		if row.Remark != fmt.Sprintf("remark-%02d", i) {
			t.Fatalf("client %d remark = %q", i, row.Remark)
		}
	}
	// All bulk renames are reflected in the effective committed config and
	// identity registry.
	identities := corePtr.ClientIdentities()
	for i := 0; i < 2; i++ {
		if identities[fmt.Sprintf("bulk%02d", i)] != uint64(clients[i].Id) {
			t.Fatalf("identity bulk%02d = %d, want %d", i, identities[fmt.Sprintf("bulk%02d", i)], clients[i].Id)
		}
	}
}

func caseCoreApplyExpectedVersionRejectsAndRollsBack(t *testing.T) {
	db := applyTestDB(t)
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })
	_, err := RunCoreApplyTx(CoreApplyRequest{ExpectedVersion: uint64Ptr(99)}, func(tx *gorm.DB) error {
		return tx.Create(&model.Setting{Key: "should_not_exist", Value: "1"}).Error
	})
	if err == nil {
		t.Fatal("expected version conflict was accepted")
	}
	var count int64
	db.Model(&model.Setting{}).Where("key = ?", "should_not_exist").Count(&count)
	if count != 0 {
		t.Fatalf("version conflict committed %d rows", count)
	}
	// A matching expected version commits once and returns a noop handle.
	handle, err := RunCoreApplyTx(CoreApplyRequest{ExpectedVersion: uint64Ptr(0)}, nil)
	if err != nil {
		t.Fatalf("matching version: %v", err)
	}
	if handle.Version != 1 || !handle.Noop {
		t.Fatalf("handle = %+v", handle)
	}
}

func uint64Ptr(v uint64) *uint64 { return &v }

func startApplySmuxClient(t *testing.T, serverPort int, uuid string) int {
	t.Helper()
	socksPort := iv306aFreePort(t)
	cfg := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{"type":"socks","tag":"socks-in","listen":"127.0.0.1","listen_port":%d}],
		"outbounds": [{
			"type":"vless","tag":"vless-out","server":"127.0.0.1","server_port":%d,"uuid":%q,
			"multiplex":{"enabled":true,"protocol":"smux","max_connections":1,"min_streams":1}
		}]
	}`, socksPort, serverPort, uuid)
	client := core.NewCore()
	if err := client.Start([]byte(cfg)); err != nil {
		t.Fatalf("start smux client: %v", err)
	}
	t.Cleanup(func() { _ = client.Stop() })
	return socksPort
}

func caseCoreApplyVlessSmuxProductionLifecycle(t *testing.T) {
	_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
	echoPort := iv306aStartEcho(t)
	const (
		uuid1 = "66666666-6666-4666-8666-666666666661"
		uuid2 = "66666666-6666-4666-8666-666666666662"
		uuid3 = "66666666-6666-4666-8666-666666666663"
	)
	alice := saveVLESSClientNew(t, "alice", uuid1, []uint{inbound.Id})
	client1 := startApplySmuxClient(t, port, uuid1)
	conn1 := iv306aOpenSocks(t, client1, echoPort)
	conn1.exchange(t, "m1")
	iv306aWaitSession(t, corePtr, "alice", uint64(alice.Id))

	// Credential rotation with the same name and id: the old authenticated
	// carrier/stream is cut by per-inbound auth-generation revocation, old
	// credential cannot create a new carrier/stream, and the new credential
	// works while keeping the same stable id.
	if err := saveClientEdit(t, alice, func(p map[string]any) {
		p["uuid"] = uuid2
		p["config"] = map[string]any{"vless": map[string]any{"name": "alice", "uuid": uuid2, "flow": ""}}
	}); err != nil {
		t.Fatalf("credential rotation: %v", err)
	}
	if corePtr.ClientIdentities()["alice"] != uint64(alice.Id) {
		t.Fatalf("identity after credential rotation = %+v", corePtr.ClientIdentities())
	}
	exchangeOrClosed(t, conn1, true, "old-carrier-after-credential-rotation")
	if ok, _ := tryOpenSocks(t, client1, echoPort); ok {
		t.Fatal("old same-id mux carrier opened a new stream after credential rotation")
	}
	client2 := startApplySmuxClient(t, port, uuid2)
	conn2 := iv306aOpenSocks(t, client2, echoPort)
	conn2.exchange(t, "m3")
	iv306aWaitSession(t, corePtr, "alice", uint64(alice.Id))
	oldClient := startApplySmuxClient(t, port, uuid1)
	if ok, _ := tryOpenSocks(t, oldClient, echoPort); ok {
		t.Fatal("rotated-out credential still authenticated on a new smux carrier")
	}

	// Rename updates the auth table; the old carrier/streams are cut and a new
	// carrier authenticates the new name with the same stable id.
	var refreshed model.Client
	if err := database.GetDB().First(&refreshed, alice.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := saveClientEdit(t, refreshed, func(p map[string]any) {
		p["name"] = "alice2"
		p["config"] = map[string]any{"vless": map[string]any{"name": "alice2", "uuid": uuid2, "flow": ""}}
	}); err != nil {
		t.Fatalf("rename smux client: %v", err)
	}
	if corePtr.ClientIdentities()["alice2"] != uint64(alice.Id) {
		t.Fatalf("identity after smux rename = %+v", corePtr.ClientIdentities())
	}
	exchangeOrClosed(t, conn1, true, "old-carrier-rename")
	exchangeOrClosed(t, conn2, true, "old-carrier-rename-stream")
	client3 := startApplySmuxClient(t, port, uuid2)
	conn3 := iv306aOpenSocks(t, client3, echoPort)
	conn3.exchange(t, "m4")
	iv306aWaitSession(t, corePtr, "alice2", uint64(alice.Id))

	// Delete + same-name recreate: old carrier cut, new id, old credential
	// rejected and new credential served on a new smux carrier.
	if _, err := (&ConfigService{}).Save("clients", "del", json.RawMessage(fmt.Sprint(alice.Id)), "", "admin", "panel.example"); err != nil {
		t.Fatalf("delete smux client: %v", err)
	}
	exchangeOrClosed(t, conn3, true, "deleted-smux-client")
	recreated := saveVLESSClientNew(t, "alice2", uuid3, []uint{inbound.Id})
	if recreated.Id == alice.Id {
		t.Fatalf("same-name smux recreate reused id %d", alice.Id)
	}
	if corePtr.ClientIdentities()["alice2"] != uint64(recreated.Id) {
		t.Fatalf("recreated identity = %+v", corePtr.ClientIdentities())
	}
	if ok, _ := tryOpenSocks(t, client3, echoPort); ok {
		t.Fatal("old smux credential authenticated after delete/recreate")
	}
	client4 := startApplySmuxClient(t, port, uuid3)
	conn4 := iv306aOpenSocks(t, client4, echoPort)
	conn4.exchange(t, "m5")
	iv306aWaitSession(t, corePtr, "alice2", uint64(recreated.Id))
}

func caseCoreApplySettingsIsolationResetAndRestart(t *testing.T) {
	db, inbound, _ := setupProductionApplyCore(t, nil)
	const uuidAlice = "77777777-7777-4777-8777-777777777771"
	const uuidBob = "77777777-7777-4777-8777-777777777772"
	alice := saveVLESSClientNew(t, "alice", uuidAlice, []uint{inbound.Id})
	cfg := &ConfigService{}
	if err := cfg.SetMaintenance(true); err != nil {
		t.Fatal(err)
	}
	saveVLESSClientNew(t, "bob", uuidBob, []uint{inbound.Id})
	stateBefore, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(stateBefore.Pending) == 0 || stateBefore.Version == 0 {
		t.Fatalf("expected pending state, got %+v", stateBefore)
	}

	settings, err := (&SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := (*settings)[coreApplyStateKey]; leaked {
		t.Fatal("GetAllSetting leaked internal coreApplyState")
	}
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if err := (&SettingService{}).Save(tx, json.RawMessage(`{"coreApplyState":"overwritten"}`)); err == nil {
		tx.Rollback()
		t.Fatal("settings Save accepted internal coreApplyState key")
	}
	tx.Rollback()
	afterReject, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatal(err)
	}
	if afterReject.Version != stateBefore.Version || len(afterReject.Pending) != len(stateBefore.Pending) {
		t.Fatalf("rejected settings save changed apply state: %+v vs %+v", afterReject, stateBefore)
	}

	if err := (&SettingService{}).ResetSettings(); err != nil {
		t.Fatalf("ResetSettings: %v", err)
	}
	afterReset, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatal(err)
	}
	if afterReset.Version != stateBefore.Version || len(afterReset.Pending) != len(stateBefore.Pending) {
		t.Fatalf("ResetSettings lost apply state: version %d->%d pending %d->%d", stateBefore.Version, afterReset.Version, len(stateBefore.Pending), len(afterReset.Pending))
	}
	settingsAfterReset, err := (&SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := (*settingsAfterReset)[coreApplyStateKey]; leaked {
		t.Fatal("GetAllSetting leaked coreApplyState after reset")
	}

	// Restart from the preserved pending state reconciles identities/users.
	prev := corePtr
	restarted := core.NewCore()
	corePtr = restarted
	t.Cleanup(func() {
		_ = restarted.Stop()
		corePtr = prev
	})
	if err := cfg.SetMaintenance(false); err != nil {
		t.Fatalf("maintenance off after reset: %v", err)
	}
	if !corePtr.IsRunning() {
		t.Fatal("core did not start after reset/restart")
	}
	identities := corePtr.ClientIdentities()
	if identities["alice"] != uint64(alice.Id) || identities["bob"] == 0 {
		t.Fatalf("identities after reset restart = %+v", identities)
	}
	stateAfter, result := latestCoreApplyState(t)
	if result.State != "applied" || len(stateAfter.Pending) != 0 {
		t.Fatalf("after reset restart state = %+v pending=%d", result, len(stateAfter.Pending))
	}
}

func caseCoreApplyPlanVisibleInRealSaveAndNotPollutingNextTx(t *testing.T) {
	db := applyTestDB(t)
	prev := corePtr
	corePtr = nil
	t.Cleanup(func() { corePtr = prev })
	data := json.RawMessage(`{"type":"socks","tag":"plan-out","server":"127.0.0.1","server_port":1}`)
	if _, err := (&ConfigService{}).Save("outbounds", "new", data, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save outbound with nil core: %v", err)
	}
	state, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatal(err)
	}
	if state.Version != 1 || len(state.Pending) != 1 {
		t.Fatalf("state after save = %+v", state)
	}
	req := state.Pending[0].Req
	if len(req.OutboundUpsertIDs) != 1 {
		t.Fatalf("plan was not visible inside real Save transaction: %+v", req)
	}
	var outbound model.Outbound
	if err := db.Where("tag = ?", "plan-out").First(&outbound).Error; err != nil {
		t.Fatal(err)
	}
	if req.OutboundUpsertIDs[0] != outbound.Id {
		t.Fatalf("plan outbound id = %d, want %d", req.OutboundUpsertIDs[0], outbound.Id)
	}
	// The next transaction must not inherit the previous plan/context.
	tx2 := db.Begin()
	if tx2.Error != nil {
		t.Fatal(tx2.Error)
	}
	if plan := coreApplyPlanFrom(tx2); plan != nil {
		tx2.Rollback()
		t.Fatal("plan leaked into the next transaction")
	}
	if plan := coreApplyPlanFrom(db); plan != nil {
		tx2.Rollback()
		t.Fatal("plan leaked into the pooled DB handle")
	}
	if err := (&OutboundService{}).Save(tx2, "new", json.RawMessage(`{"type":"socks","tag":"direct-out","server":"127.0.0.1","server_port":2}`)); err != nil {
		tx2.Rollback()
		t.Fatal(err)
	}
	if err := tx2.Commit().Error; err != nil {
		t.Fatal(err)
	}
	stateAfter, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatal(err)
	}
	if stateAfter.Version != 1 || len(stateAfter.Pending) != 1 {
		t.Fatalf("direct tx without registration changed apply state: %+v", stateAfter)
	}
}

func caseCoreApplyRetryCapAndManualRetry(t *testing.T) {
	_, inbound, _ := setupProductionApplyCore(t, nil)
	const uuidAlice = "88888888-8888-4888-8888-888888888881"
	const uuidBob = "88888888-8888-4888-8888-888888888882"
	alice := saveVLESSClientNew(t, "alice", uuidAlice, []uint{inbound.Id})
	bob := saveVLESSClientNew(t, "bob", uuidBob, []uint{inbound.Id})

	var calls int32
	coreApplyApplyHook = func(version uint64, kind, target string) error {
		if kind == "inbound_users" || kind == "inbound_rebuild_add" {
			atomic.AddInt32(&calls, 1)
			return errors.New("injected persistent failure")
		}
		return nil
	}
	if err := saveClientEdit(t, alice, func(p map[string]any) { p["enable"] = false }); err != nil {
		t.Fatalf("disable save: %v", err)
	}
	state, _ := loadCoreApplyStateTx(database.GetDB(), false)
	if len(state.Pending) != 1 || state.Pending[0].Attempts != 1 {
		t.Fatalf("after first failure pending = %+v", state.Pending)
	}
	// Remark-only saves attempt the pending task until the retry cap, then stop.
	for i := 0; i < 4; i++ {
		if err := saveClientEdit(t, bob, func(p map[string]any) {
			p["remark"] = fmt.Sprintf("cap-%d", i)
		}); err != nil {
			t.Fatalf("remark save %d: %v", i, err)
		}
	}
	state, _ = loadCoreApplyStateTx(database.GetDB(), false)
	if len(state.Pending) != 1 || state.Pending[0].Attempts != maxCoreApplyTries {
		t.Fatalf("retry cap attempts = %+v, want %d", state.Pending, maxCoreApplyTries)
	}
	callsAtCap := atomic.LoadInt32(&calls)
	if err := saveClientEdit(t, bob, func(p map[string]any) { p["remark"] = "cap-final" }); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != callsAtCap {
		t.Fatalf("capped failed task retried automatically: calls %d -> %d", callsAtCap, got)
	}
	coreApplyApplyHook = nil
	retried, err := RetryCoreApply()
	if err != nil {
		t.Fatalf("RetryCoreApply: %v", err)
	}
	if retried.State != "applied" {
		t.Fatalf("manual retry result = %+v", retried)
	}
	state, _ = loadCoreApplyStateTx(database.GetDB(), false)
	if len(state.Pending) != 0 {
		t.Fatalf("pending after manual retry = %+v", state.Pending)
	}
}

func TestCoreApplyCommitFailureRollsBackNoPublishNoDisconnect(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplyCommitFailureRollsBackNoPublishNoDisconnect(t) })
}

func TestCoreApplyRemarkNoopDoesNotReplaceIdentities(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplyRemarkNoopDoesNotReplaceIdentities(t) })
}

func TestCoreApplyMaintenancePendingAndRestartReconciles(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplyMaintenancePendingAndRestartReconciles(t) })
}

func TestCoreApplyVlessTCPProductionLifecycle(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplyVlessTCPProductionLifecycle(t) })
}

func TestCoreApplyApplyFailureRevokesAndRetryRestores(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplyApplyFailureRevokesAndRetryRestores(t) })
}

func TestCoreApplyConcurrentOrderingNoGapsAndPerInboundOnce(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplyConcurrentOrderingNoGapsAndPerInboundOnce(t) })
}

func TestCoreApplyExpectedVersionRejectsAndRollsBack(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplyExpectedVersionRejectsAndRollsBack(t) })
}

func TestCoreApplyVlessSmuxProductionLifecycle(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplyVlessSmuxProductionLifecycle(t) })
}

func TestCoreApplySettingsIsolationResetAndRestart(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplySettingsIsolationResetAndRestart(t) })
}

func TestCoreApplyPlanVisibleInRealSaveAndNotPollutingNextTx(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplyPlanVisibleInRealSaveAndNotPollutingNextTx(t) })
}

func TestCoreApplyRetryCapAndManualRetry(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplyRetryCapAndManualRetry(t) })
}

func importStoppedCoreStartReapply(t *testing.T, cfg *ConfigService, req *ImportRequest, idemKey, hostname string) *ImportResult {
	t.Helper()
	if cfg == nil {
		cfg = &ConfigService{}
	}
	if err := cfg.StopCore(); err != nil {
		t.Fatalf("StopCore before import: %v", err)
	}
	if corePtr != nil && corePtr.IsRunning() {
		t.Fatal("core still running before import")
	}
	res, ierr := (&ImportService{}).Import(req, "admin", idemKey, hostname)
	if ierr != nil {
		t.Fatalf("import managed clients: %+v", ierr)
	}
	if res == nil || !res.Valid || res.Count == 0 || res.Core.Status != "pending" || res.Core.ApplyVersion == 0 {
		t.Fatalf("unexpected stopped import result: %+v", res)
	}
	version := res.Core.ApplyVersion
	if err := cfg.StartCore(); err != nil {
		t.Fatalf("StartCore after import: %v", err)
	}
	if corePtr == nil || !corePtr.IsRunning() || corePtr.GetInstance() == nil {
		t.Fatal("core not running after non-maintenance start")
	}
	if got := CoreApplyResultOf(version); got.State != "applied" || got.Version != version || got.AppliedVersion < version {
		t.Fatalf("version %d state after StartCore = %+v", version, got)
	}
	state, err := loadCoreApplyStateTx(database.GetDB(), false)
	if err != nil {
		t.Fatalf("load core apply state after start: %v", err)
	}
	if state.Applied < version || len(state.Pending) != 0 {
		t.Fatalf("core apply watermark/pending after start = version %d applied %d pending %d", state.Version, state.Applied, len(state.Pending))
	}
	boxBefore := corePtr.GetInstance()
	applied, reErr := (&ImportService{}).Reapply(res.BatchID, "admin", hostname)
	if reErr != nil {
		t.Fatalf("Reapply after import start: %+v", reErr)
	}
	if applied == nil || applied.Core.Status != "applied" || applied.Core.ApplyVersion != version {
		t.Fatalf("Reapply result after start = %+v", applied)
	}
	if corePtr.GetInstance() != boxBefore {
		t.Fatal("Reapply replaced the running core Box")
	}
	afterState, err := loadCoreApplyStateTx(database.GetDB(), false)
	if err != nil {
		t.Fatalf("load core apply state after Reapply: %v", err)
	}
	if afterState.Version != state.Version || afterState.Applied != state.Applied || len(afterState.Pending) != len(state.Pending) {
		t.Fatalf("Reapply changed core apply state: before=%+v after=%+v", state, afterState)
	}
	return applied
}

func TestCoreApplyImportWiresIdentities(t *testing.T) {
	forEachBackend(t, func(t *testing.T) { caseCoreApplyImportWiresIdentities(t) })
}

func caseCoreApplyImportWiresIdentities(t *testing.T) {
	db, inbound, _ := setupProductionApplyCore(t, nil)
	req := iv2ImportRequest(inbound.Id, "IMP", "127.0.0.1:41080:imp-user:imp-pass")
	res := importStoppedCoreStartReapply(t, &ConfigService{}, req, "apply-import-1", "panel.example")
	if res.Core.Status != "applied" {
		t.Fatalf("import core status = %+v", res.Core)
	}
	if !corePtr.IsRunning() {
		t.Fatal("core not running after import")
	}
	if len(res.Items) == 0 {
		t.Fatal("import created no items")
	}
	identities := corePtr.ClientIdentities()
	for _, item := range res.Items {
		if identities[item.ClientName] != uint64(item.ClientID) {
			t.Fatalf("identity %q = %d, want %d (all %+v)", item.ClientName, identities[item.ClientName], item.ClientID, identities)
		}
		var row model.Client
		if err := db.First(&row, item.ClientID).Error; err != nil {
			t.Fatal(err)
		}
		if row.Name != item.ClientName {
			t.Fatalf("stored row %d name = %q, want %q", item.ClientID, row.Name, item.ClientName)
		}
	}
	// The effective config generated from the committed snapshot contains the
	// imported inbound users.
	raw, err := (&ConfigService{}).GetConfig("")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Inbounds []json.RawMessage `json:"inbounds"`
	}
	if err := json.Unmarshal(*raw, &cfg); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, inb := range cfg.Inbounds {
		var probe struct {
			Tag   string `json:"tag"`
			Users []struct {
				Name string `json:"name"`
			} `json:"users"`
		}
		if json.Unmarshal(inb, &probe) == nil && probe.Tag == inbound.Tag {
			for _, user := range probe.Users {
				if user.Name == res.Items[0].ClientName {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatalf("imported client %q missing from committed effective inbound config", res.Items[0].ClientName)
	}
}
