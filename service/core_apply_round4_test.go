package service

import (
	"encoding/json"
	"fmt"
	"net"
	"strings"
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

func addProductionInboundWithOptions(t *testing.T, tag string, extra map[string]any) (*model.Inbound, int) {
	t.Helper()
	port := iv306aFreePort(t)
	payload := map[string]any{
		"type": "vless", "tag": tag, "enable": true,
		"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
		"listen": "127.0.0.1", "listen_port": port,
	}
	for k, v := range extra {
		payload[k] = v
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&ConfigService{}).Save("inbounds", "new", data, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save inbound %s: %v", tag, err)
	}
	var inbound model.Inbound
	if err := database.GetDB().Where("tag = ?", tag).First(&inbound).Error; err != nil {
		t.Fatalf("load inbound %s: %v", tag, err)
	}
	return &inbound, port
}

func setupProductionApplyCorePayload(t *testing.T, inboundPayload map[string]any) (*gorm.DB, *model.Inbound, int) {
	t.Helper()
	t.Setenv("SUI_DB_ENV_FILE", fmt.Sprintf("%s/database.env", t.TempDir()))
	if inboundPayload == nil {
		inboundPayload = map[string]any{"type": "vless"}
	}
	if inboundPayload["type"] == "vless" {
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
	for k, v := range inboundPayload {
		payload[k] = v
	}
	if payload["type"] != "vless" {
		delete(payload, "multiplex")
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

func exchangeAndAccumulate(t *testing.T, conn *iv306aEchoConn, msg string, up, down *int64) {
	t.Helper()
	u, d := conn.exchange(t, msg)
	*up += int64(u)
	*down += int64(d)
}

func TestCoreApplyAuthGenerationControlledInterleaveSameID(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidOld = "19191919-1919-4191-8191-191919191911"
			uuidNew = "19191919-1919-4191-8191-191919191912"
			uuidBob = "19191919-1919-4191-8191-191919191913"
		)
		alice := saveVLESSClientMany(t, "alice-gen", uuidOld, []uint{inbound.Id})
		saveVLESSClientMany(t, "bob-gen", uuidBob, []uint{inbound.Id})
		oldPort := startApplySmuxClient(t, port, uuidOld)
		bobPort := startApplySmuxClient(t, port, uuidBob)
		oldConn := iv306aOpenSocks(t, oldPort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		oldInitUp, oldInitDown := oldConn.exchange(t, "old-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice-gen", uint64(alice.Id))
		iv306aWaitSession(t, corePtr, "bob-gen", uint64(bobPortOwnerID(t, "bob-gen")))
		waitClientRuntimeTotals(t, []uint64{uint64(alice.Id)}, map[uint64][2]int64{
			uint64(alice.Id): {int64(oldInitUp), int64(oldInitDown)},
		})
		base := clientRuntimeTotals(t, []uint64{uint64(alice.Id)})[uint64(alice.Id)]

		hookReached := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseApply := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseApply)
		var authRevokeCalls, clientRevokeCalls int32
		var hookOnce sync.Once
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			switch kind {
			case "revoke_invalid_auth":
				if target == inbound.Tag {
					atomic.AddInt32(&authRevokeCalls, 1)
					hookOnce.Do(func() {
						close(hookReached)
						<-release
					})
				}
			case "revoke_client_sessions":
				atomic.AddInt32(&clientRevokeCalls, 1)
			}
			return nil
		}
		payload := clientEditPayload(t, alice, func(p map[string]any) {
			p["uuid"] = uuidNew
			p["config"] = map[string]any{"vless": map[string]any{"name": "alice-gen", "uuid": uuidNew, "flow": ""}}
		})
		saveErr := make(chan error, 1)
		go func() {
			_, err := (&ConfigService{}).Save("clients", "edit", payload, "", "admin", "panel.example")
			saveErr <- err
		}()
		select {
		case <-hookReached:
		case <-time.After(10 * time.Second):
			releaseApply()
			t.Fatal("apply did not pause at revoke_invalid_auth")
		}
		var deltaUp, deltaDown int64
		// During the pause the table is switched to the new credential, while
		// the old generation is not retired yet: both old and new paths live.
		exchangeAndAccumulate(t, oldConn, "old-before-revoke", &deltaUp, &deltaDown)
		oldExtra := iv306aOpenSocks(t, oldPort, echoPort)
		exchangeAndAccumulate(t, oldExtra, "old-extra-before", &deltaUp, &deltaDown)
		newPort := startApplySmuxClient(t, port, uuidNew)
		newConn1 := iv306aOpenSocks(t, newPort, echoPort)
		exchangeAndAccumulate(t, newConn1, "new-before-1", &deltaUp, &deltaDown)
		newConn2 := iv306aOpenSocks(t, newPort, echoPort)
		exchangeAndAccumulate(t, newConn2, "new-before-2", &deltaUp, &deltaDown)
		// Old credentials do not authenticate new carriers after the switch.
		freshOld := startApplySmuxClient(t, port, uuidOld)
		if ok, _ := tryOpenSocks(t, freshOld, echoPort); ok {
			t.Fatal("old credential established a new carrier after auth-table switch")
		}
		releaseApply()
		select {
		case err := <-saveErr:
			if err != nil {
				t.Fatalf("rotation Save: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("rotation Save did not finish after release")
		}
		state, result := latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("state after generation revoke = %+v pending=%d", result, len(state.Pending))
		}
		if atomic.LoadInt32(&authRevokeCalls) != 1 || atomic.LoadInt32(&clientRevokeCalls) != 0 {
			t.Fatalf("revocation calls auth=%d client=%d, want 1/0", authRevokeCalls, clientRevokeCalls)
		}
		// Old streams and carrier are cut; old mux cannot open new streams.
		exchangeOrClosed(t, oldConn, true, "old-after-revoke")
		exchangeOrClosed(t, oldExtra, true, "old-extra-after-revoke")
		if ok, _ := tryOpenSocks(t, oldPort, echoPort); ok {
			t.Fatal("old same-id mux opened a new stream after generation revoke")
		}
		// New credential's existing carriers keep working and open new streams.
		exchangeAndAccumulate(t, newConn1, "new-after-1", &deltaUp, &deltaDown)
		exchangeAndAccumulate(t, newConn2, "new-after-2", &deltaUp, &deltaDown)
		newConn3 := iv306aOpenSocks(t, newPort, echoPort)
		exchangeAndAccumulate(t, newConn3, "new-after-3", &deltaUp, &deltaDown)
		bobConn.exchange(t, "bob-after-revoke")
		bobNew := iv306aOpenSocks(t, bobPort, echoPort)
		bobNew.exchange(t, "bob-new-after-revoke")

		// Retry/duplicate publish do not mis-kill or re-run revocation.
		coreApplyApplyHook = nil
		if retried, err := RetryCoreApply(); err != nil || retried.State != "applied" {
			t.Fatalf("retry applied state = %+v err=%v", retried, err)
		}
		_ = PublishCoreApply(CoreApplyHandle{Version: state.Version})
		exchangeAndAccumulate(t, newConn1, "new-retry-1", &deltaUp, &deltaDown)
		exchangeAndAccumulate(t, newConn2, "new-retry-2", &deltaUp, &deltaDown)
		exchangeAndAccumulate(t, newConn3, "new-retry-3", &deltaUp, &deltaDown)
		bobConn.exchange(t, "bob-after-retry")
		if atomic.LoadInt32(&authRevokeCalls) != 1 {
			t.Fatalf("retry repeated auth revoke: %d", authRevokeCalls)
		}
		want := [2]int64{base[0] + deltaUp, base[1] + deltaDown}
		waitClientRuntimeTotals(t, []uint64{uint64(alice.Id)}, map[uint64][2]int64{uint64(alice.Id): want})
	})
}

// bobPortOwnerID resolves the stable DB id for a client name used in waits.
func bobPortOwnerID(t *testing.T, name string) uint64 {
	t.Helper()
	var row model.Client
	if err := database.GetDB().Where("name = ?", name).First(&row).Error; err != nil {
		t.Fatalf("load client %s: %v", name, err)
	}
	return uint64(row.Id)
}

func TestCoreApplyAuthGenerationScopedUnchangedOtherInbound(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inboundA, portA := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		inboundB, portB := addProductionInboundWithOptions(t, "apply-in-b", map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuid1 = "1a1a1a1a-1a1a-41a1-81a1-1a1a1a1a1a11"
			uuid2 = "1a1a1a1a-1a1a-41a1-81a1-1a1a1a1a1a12"
			uuidB = "1a1a1a1a-1a1a-41a1-81a1-1a1a1a1a1a13"
		)
		alice := saveVLESSClientMany(t, "alice-scope", uuid1, []uint{inboundA.Id, inboundB.Id})
		saveVLESSClientMany(t, "bob-scope", uuidB, []uint{inboundA.Id})
		oldPortA := startApplySmuxClient(t, portA, uuid1)
		oldPortB := startApplySmuxClient(t, portB, uuid1)
		bobPort := startApplySmuxClient(t, portA, uuidB)
		connA := iv306aOpenSocks(t, oldPortA, echoPort)
		connB := iv306aOpenSocks(t, oldPortB, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		au, ad := connA.exchange(t, "a-init")
		bu, bd := connB.exchange(t, "b-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice-scope", uint64(alice.Id))
		waitClientRuntimeTotals(t, []uint64{uint64(alice.Id)}, map[uint64][2]int64{uint64(alice.Id): {int64(au + bu), int64(ad + bd)}})
		base := clientRuntimeTotals(t, []uint64{uint64(alice.Id)})[uint64(alice.Id)]
		deltaUp, deltaDown := int64(0), int64(0)

		var mu sync.Mutex
		var revokedTags []string
		var supported struct {
			ok    bool
			count int
		}
		var clientRevokeCalls int32
		coreApplyRevokeResultHook = func(tag string, res core.InboundAuthRevokeResult) {
			mu.Lock()
			revokedTags = append(revokedTags, tag)
			supported.ok = res.Supported
			supported.count++
			mu.Unlock()
		}
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "revoke_client_sessions" {
				atomic.AddInt32(&clientRevokeCalls, 1)
			}
			return nil
		}
		// Switch only inbound A's auth table; inbound B keeps its old credential
		// table for the same stable ID.
		handle, err := RunCoreApplyTx(CoreApplyRequest{InboundIDs: []uint{inboundA.Id}, IdentityChanged: true}, func(tx *gorm.DB) error {
			data := clientEditPayload(t, alice, func(p map[string]any) {
				p["uuid"] = uuid2
				p["config"] = map[string]any{"vless": map[string]any{"name": "alice-scope", "uuid": uuid2, "flow": ""}}
			})
			_, saveErr := (&ClientService{}).Save(tx, "edit", data, "panel.example")
			return saveErr
		})
		if err != nil {
			t.Fatalf("scoped RunCoreApplyTx: %v", err)
		}
		res := PublishCoreApply(handle)
		if res.State != "applied" {
			t.Fatalf("scoped apply result = %+v", res)
		}
		mu.Lock()
		if len(revokedTags) != 1 || revokedTags[0] != inboundA.Tag || !supported.ok {
			mu.Unlock()
			t.Fatalf("revoke scope = %v supported=%+v", revokedTags, supported)
		}
		mu.Unlock()
		if atomic.LoadInt32(&clientRevokeCalls) != 0 {
			t.Fatalf("scoped in-place switch called whole-client revoke %d times", clientRevokeCalls)
		}
		// A old carrier/stream cut; old credential cannot re-auth on A; new works.
		exchangeOrClosed(t, connA, true, "a-old-after-switch")
		if ok, _ := tryOpenSocks(t, oldPortA, echoPort); ok {
			t.Fatal("old A carrier opened a new stream after generation revoke")
		}
		freshOldA := startApplySmuxClient(t, portA, uuid1)
		if ok, _ := tryOpenSocks(t, freshOldA, echoPort); ok {
			t.Fatal("old credential still authenticated on switched inbound A")
		}
		newPortA := startApplySmuxClient(t, portA, uuid2)
		newConnA := iv306aOpenSocks(t, newPortA, echoPort)
		exchangeAndAccumulate(t, newConnA, "a-new", &deltaUp, &deltaDown)
		// Inbound B with the SAME stable ID and unchanged credential must stay.
		exchangeAndAccumulate(t, connB, "b-stays", &deltaUp, &deltaDown)
		bExtra := iv306aOpenSocks(t, oldPortB, echoPort)
		exchangeAndAccumulate(t, bExtra, "b-extra", &deltaUp, &deltaDown)
		freshB := startApplySmuxClient(t, portB, uuid1)
		bFreshConn := iv306aOpenSocks(t, freshB, echoPort)
		exchangeAndAccumulate(t, bFreshConn, "b-fresh", &deltaUp, &deltaDown)
		bobConn.exchange(t, "bob-stays")
		bobNew := iv306aOpenSocks(t, bobPort, echoPort)
		bobNew.exchange(t, "bob-new")
		// Retry does not touch A-new or unchanged B.
		if retried, err := RetryCoreApply(); err != nil || retried.State != "applied" {
			t.Fatalf("retry scoped = %+v err=%v", retried, err)
		}
		exchangeAndAccumulate(t, newConnA, "a-new-retry", &deltaUp, &deltaDown)
		exchangeAndAccumulate(t, connB, "b-stays-retry", &deltaUp, &deltaDown)
		bobConn.exchange(t, "bob-stays-retry")
		want := [2]int64{base[0] + deltaUp, base[1] + deltaDown}
		waitClientRuntimeTotals(t, []uint64{uint64(alice.Id)}, map[uint64][2]int64{uint64(alice.Id): want})
	})
}

func TestCoreApplyAuthGenerationSequenceResendAndAReturn(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidA   = "1b1b1b1b-1b1b-41b1-81b1-1b1b1b1b1b11"
			uuidB   = "1b1b1b1b-1b1b-41b1-81b1-1b1b1b1b1b12"
			uuidBob = "1b1b1b1b-1b1b-41b1-81b1-1b1b1b1b1b13"
		)
		alice := saveVLESSClientMany(t, "alice-seq", uuidA, []uint{inbound.Id})
		saveVLESSClientMany(t, "bob-seq", uuidBob, []uint{inbound.Id})
		bobPort := startApplySmuxClient(t, port, uuidBob)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		bobConn.exchange(t, "bob-init")
		oldPortA := startApplySmuxClient(t, port, uuidA)
		oldConnA := iv306aOpenSocks(t, oldPortA, echoPort)
		oldConnA.exchange(t, "a-init")
		iv306aWaitSession(t, corePtr, "alice-seq", uint64(alice.Id))

		var mu sync.Mutex
		var results []core.InboundAuthRevokeResult
		coreApplyRevokeResultHook = func(tag string, res core.InboundAuthRevokeResult) {
			if tag != inbound.Tag {
				return
			}
			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}
		lastResult := func() core.InboundAuthRevokeResult {
			mu.Lock()
			defer mu.Unlock()
			if len(results) == 0 {
				t.Fatal("no revoke result recorded")
			}
			return results[len(results)-1]
		}
		// A -> B rotation.
		var row model.Client
		if err := database.GetDB().First(&row, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, row, func(p map[string]any) {
			p["uuid"] = uuidB
			p["config"] = map[string]any{"vless": map[string]any{"name": "alice-seq", "uuid": uuidB, "flow": ""}}
		}); err != nil {
			t.Fatalf("rotate A->B: %v", err)
		}
		if res := lastResult(); !res.Supported || res.Carriers < 1 {
			t.Fatalf("A->B revoke result = %+v", res)
		}
		exchangeOrClosed(t, oldConnA, true, "a-old-after-b")
		if ok, _ := tryOpenSocks(t, oldPortA, echoPort); ok {
			t.Fatal("old A mux opened new stream after A->B")
		}
		bPort := startApplySmuxClient(t, port, uuidB)
		bConn := iv306aOpenSocks(t, bPort, echoPort)
		bConn.exchange(t, "b-new-conn")
		iv306aWaitSession(t, corePtr, "alice-seq", uint64(alice.Id))
		bobConn.exchange(t, "bob-after-b")

		// No-change resend must reuse generations and not roll/kill current carrier.
		resend, err := RunCoreApplyTx(CoreApplyRequest{InboundIDs: []uint{inbound.Id}, IdentityChanged: true}, nil)
		if err != nil {
			t.Fatalf("resend register: %v", err)
		}
		if res := PublishCoreApply(resend); res.State != "applied" {
			t.Fatalf("resend apply = %+v", res)
		}
		if res := lastResult(); !res.Supported || res.Carriers != 0 || res.Sessions != 0 {
			t.Fatalf("no-change resend revoke result = %+v, want 0/0", res)
		}
		bConn.exchange(t, "b-after-resend")
		bExtra := iv306aOpenSocks(t, bPort, echoPort)
		bExtra.exchange(t, "b-extra-after-resend")
		bobConn.exchange(t, "bob-after-resend")

		// B -> A return: revoked A generation must not revive; a fresh A
		// credential creates a new generation/carrier with the same stable ID.
		if err := database.GetDB().First(&row, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, row, func(p map[string]any) {
			p["uuid"] = uuidA
			p["config"] = map[string]any{"vless": map[string]any{"name": "alice-seq", "uuid": uuidA, "flow": ""}}
		}); err != nil {
			t.Fatalf("rotate B->A: %v", err)
		}
		if res := lastResult(); !res.Supported || res.Carriers < 1 {
			t.Fatalf("B->A revoke result = %+v", res)
		}
		exchangeOrClosed(t, bConn, true, "b-old-after-return")
		exchangeOrClosed(t, bExtra, true, "b-extra-after-return")
		if ok, _ := tryOpenSocks(t, bPort, echoPort); ok {
			t.Fatal("old B mux opened new stream after B->A")
		}
		// Old A connection from the first generation stays dead after A returns.
		exchangeOrClosed(t, oldConnA, true, "a-retired-generation-stays-dead")
		newPortA := startApplySmuxClient(t, port, uuidA)
		newConnA := iv306aOpenSocks(t, newPortA, echoPort)
		newConnA.exchange(t, "a-new-generation")
		iv306aWaitSession(t, corePtr, "alice-seq", uint64(alice.Id))
		bobConn.exchange(t, "bob-after-return")
	})
}

func TestCoreApplyAuthGenerationRevokeFailureRetryPreservesNewCarrier(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuid1 = "1c1c1c1c-1c1c-41c1-81c1-1c1c1c1c1c11"
			uuid2 = "1c1c1c1c-1c1c-41c1-81c1-1c1c1c1c1c12"
		)
		alice := saveVLESSClientMany(t, "alice-failrevoke", uuid1, []uint{inbound.Id})
		oldPort := startApplySmuxClient(t, port, uuid1)
		oldConn := iv306aOpenSocks(t, oldPort, echoPort)
		u0, d0 := oldConn.exchange(t, "old-init")
		iv306aWaitSession(t, corePtr, "alice-failrevoke", uint64(alice.Id))
		waitClientRuntimeTotals(t, []uint64{uint64(alice.Id)}, map[uint64][2]int64{uint64(alice.Id): {int64(u0), int64(d0)}})
		base := clientRuntimeTotals(t, []uint64{uint64(alice.Id)})[uint64(alice.Id)]
		var deltaUp, deltaDown int64

		var failRevoke int32 = 1
		var revokeResults, failedRevokeHooks int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "revoke_invalid_auth" && target == inbound.Tag && atomic.LoadInt32(&failRevoke) == 1 {
				atomic.AddInt32(&failedRevokeHooks, 1)
				return fmt.Errorf("injected revoke_invalid_auth failure")
			}
			return nil
		}
		coreApplyRevokeResultHook = func(tag string, res core.InboundAuthRevokeResult) {
			if tag == inbound.Tag {
				atomic.AddInt32(&revokeResults, 1)
			}
		}
		var row model.Client
		if err := database.GetDB().First(&row, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, row, func(p map[string]any) {
			p["uuid"] = uuid2
			p["config"] = map[string]any{"vless": map[string]any{"name": "alice-failrevoke", "uuid": uuid2, "flow": ""}}
		}); err != nil {
			t.Fatalf("rotation save: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || !strings.Contains(result.Error, "auth") || len(state.Pending) == 0 {
			t.Fatalf("revoke failure state = %+v pending=%d", result, len(state.Pending))
		}
		if atomic.LoadInt32(&revokeResults) != 0 {
			t.Fatalf("failed revoke unexpectedly reported result: %d", revokeResults)
		}
		// Table switched to the new credential while the old generation stayed
		// (revoke failed before retiring): both paths can still answer.
		exchangeAndAccumulate(t, oldConn, "old-during-failure", &deltaUp, &deltaDown)
		oldExtra := iv306aOpenSocks(t, oldPort, echoPort)
		exchangeAndAccumulate(t, oldExtra, "old-extra-during-failure", &deltaUp, &deltaDown)
		newPort := startApplySmuxClient(t, port, uuid2)
		newConn := iv306aOpenSocks(t, newPort, echoPort)
		exchangeAndAccumulate(t, newConn, "new-during-failure", &deltaUp, &deltaDown)
		freshOld := startApplySmuxClient(t, port, uuid1)
		if ok, _ := tryOpenSocks(t, freshOld, echoPort); ok {
			t.Fatal("old credential authenticated a new carrier after table switch")
		}
		// Automatic retries are bounded by maxCoreApplyTries and stop spinning.
		for i := 0; i < maxCoreApplyTries+2; i++ {
			err := applyPendingCore()
			if i < maxCoreApplyTries-1 && err == nil {
				t.Fatalf("attempt %d returned nil before cap", i+1)
			}
		}
		_, capped := latestCoreApplyState(t)
		if capped.State != "failed" || capped.Attempts != maxCoreApplyTries {
			t.Fatalf("bounded revoke failure state = %+v", capped)
		}
		if calls := atomic.LoadInt32(&failedRevokeHooks); calls != maxCoreApplyTries {
			t.Fatalf("failed revoke attempts = %d, want %d", calls, maxCoreApplyTries)
		}
		// New carrier established during the failure still works after the cap.
		exchangeAndAccumulate(t, newConn, "new-after-cap", &deltaUp, &deltaDown)

		// Manual bounded retry reuses the same table but must retire the stale
		// old generation retained across the failed attempts.
		atomic.StoreInt32(&failRevoke, 0)
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("manual retry after revoke failure = %+v err=%v", retried, err)
		}
		if atomic.LoadInt32(&revokeResults) != 1 {
			t.Fatalf("revoke result calls after retry = %d, want 1", revokeResults)
		}
		exchangeOrClosed(t, oldConn, true, "old-after-retry")
		exchangeOrClosed(t, oldExtra, true, "old-extra-after-retry")
		if ok, _ := tryOpenSocks(t, oldPort, echoPort); ok {
			t.Fatal("old mux opened new stream after retry")
		}
		exchangeAndAccumulate(t, newConn, "new-after-retry", &deltaUp, &deltaDown)
		newConn2 := iv306aOpenSocks(t, newPort, echoPort)
		exchangeAndAccumulate(t, newConn2, "new-after-retry-2", &deltaUp, &deltaDown)
		if _, err := RetryCoreApply(); err != nil {
			t.Fatalf("repeat retry: %v", err)
		}
		exchangeAndAccumulate(t, newConn, "new-after-repeat-retry", &deltaUp, &deltaDown)
		if atomic.LoadInt32(&revokeResults) != 1 {
			t.Fatalf("repeated retry re-ran revoke: %d", revokeResults)
		}
		want := [2]int64{base[0] + deltaUp, base[1] + deltaDown}
		waitClientRuntimeTotals(t, []uint64{uint64(alice.Id)}, map[uint64][2]int64{uint64(alice.Id): want})
	})
}

func TestCoreApplyAuthGenerationOverwriteKeepsPendingStale(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidA = "1d1d1d1d-1d1d-41d1-81d1-1d1d1d1d1d11"
			uuidB = "1d1d1d1d-1d1d-41d1-81d1-1d1d1d1d1d12"
			uuidC = "1d1d1d1d-1d1d-41d1-81d1-1d1d1d1d1d13"
		)
		alice := saveVLESSClientMany(t, "alice-overwrite", uuidA, []uint{inbound.Id})
		oldPortA := startApplySmuxClient(t, port, uuidA)
		connA := iv306aOpenSocks(t, oldPortA, echoPort)
		uA, dA := connA.exchange(t, "a-init")
		iv306aWaitSession(t, corePtr, "alice-overwrite", uint64(alice.Id))
		waitClientRuntimeTotals(t, []uint64{uint64(alice.Id)}, map[uint64][2]int64{uint64(alice.Id): {int64(uA), int64(dA)}})
		base := clientRuntimeTotals(t, []uint64{uint64(alice.Id)})[uint64(alice.Id)]
		var deltaUp, deltaDown int64

		var failRevoke int32 = 1
		var lastResult core.InboundAuthRevokeResult
		var resultsMu sync.Mutex
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "revoke_invalid_auth" && target == inbound.Tag && atomic.LoadInt32(&failRevoke) == 1 {
				return fmt.Errorf("injected revoke failure")
			}
			return nil
		}
		coreApplyRevokeResultHook = func(tag string, res core.InboundAuthRevokeResult) {
			if tag == inbound.Tag {
				resultsMu.Lock()
				lastResult = res
				resultsMu.Unlock()
			}
		}
		rotate := func(uuid string) {
			t.Helper()
			var row model.Client
			if err := database.GetDB().First(&row, alice.Id).Error; err != nil {
				t.Fatal(err)
			}
			if err := saveClientEdit(t, row, func(p map[string]any) {
				p["uuid"] = uuid
				p["config"] = map[string]any{"vless": map[string]any{"name": "alice-overwrite", "uuid": uuid, "flow": ""}}
			}); err != nil {
				t.Fatalf("rotate to %s: %v", uuid, err)
			}
		}
		// First failed rotation A->B leaves old A generation pending and alive.
		rotate(uuidB)
		portB := startApplySmuxClient(t, port, uuidB)
		connB := iv306aOpenSocks(t, portB, echoPort)
		exchangeAndAccumulate(t, connB, "b-before-overwrite", &deltaUp, &deltaDown)
		exchangeAndAccumulate(t, connA, "a-during-pending", &deltaUp, &deltaDown)
		// New version B->C overwrites pending tasks while old revoke still fails.
		rotate(uuidC)
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || len(state.Pending) != 2 {
			t.Fatalf("overwritten failure state = %+v pending=%d", result, len(state.Pending))
		}
		exchangeAndAccumulate(t, connB, "b-during-pending-c", &deltaUp, &deltaDown)
		exchangeAndAccumulate(t, connA, "a-still-alive-during-c", &deltaUp, &deltaDown)
		portC := startApplySmuxClient(t, port, uuidC)
		connC := iv306aOpenSocks(t, portC, echoPort)
		exchangeAndAccumulate(t, connC, "c-before-retry", &deltaUp, &deltaDown)
		// Clear failure and retry latest snapshot C: both stale A and B tokens
		// retained across overwrite must be retired/closed; C survives.
		atomic.StoreInt32(&failRevoke, 0)
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after overwrite = %+v err=%v", retried, err)
		}
		resultsMu.Lock()
		res := lastResult
		resultsMu.Unlock()
		if !res.Supported || res.Carriers < 2 {
			t.Fatalf("overwrite retry revoke result = %+v, want carriers>=2", res)
		}
		exchangeOrClosed(t, connA, true, "a-after-overwrite-retry")
		exchangeOrClosed(t, connB, true, "b-after-overwrite-retry")
		if ok, _ := tryOpenSocks(t, oldPortA, echoPort); ok {
			t.Fatal("old A mux opened new stream after overwrite retry")
		}
		if ok, _ := tryOpenSocks(t, portB, echoPort); ok {
			t.Fatal("old B mux opened new stream after overwrite retry")
		}
		exchangeAndAccumulate(t, connC, "c-after-retry", &deltaUp, &deltaDown)
		connC2 := iv306aOpenSocks(t, portC, echoPort)
		exchangeAndAccumulate(t, connC2, "c-after-retry-2", &deltaUp, &deltaDown)
		want := [2]int64{base[0] + deltaUp, base[1] + deltaDown}
		waitClientRuntimeTotals(t, []uint64{uint64(alice.Id)}, map[uint64][2]int64{uint64(alice.Id): want})
	})
}

func TestCoreApplyAuthGenerationOtherInboundFailureDoesNotBlockRevoke(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inboundA, portA := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		inboundB, portB := addProductionInboundWithOptions(t, "apply-in-b", map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuid1 = "1e1e1e1e-1e1e-41e1-81e1-1e1e1e1e1e11"
			uuid2 = "1e1e1e1e-1e1e-41e1-81e1-1e1e1e1e1e12"
			uuidB = "1e1e1e1e-1e1e-41e1-81e1-1e1e1e1e1e13"
		)
		alice := saveVLESSClientMany(t, "alice-multi", uuid1, []uint{inboundA.Id, inboundB.Id})
		saveVLESSClientMany(t, "bob-multi", uuidB, []uint{inboundA.Id})
		oldPortA := startApplySmuxClient(t, portA, uuid1)
		oldPortB := startApplySmuxClient(t, portB, uuid1)
		bobPort := startApplySmuxClient(t, portA, uuidB)
		connA := iv306aOpenSocks(t, oldPortA, echoPort)
		connB := iv306aOpenSocks(t, oldPortB, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		uA, dA := connA.exchange(t, "a-init")
		uB, dB := connB.exchange(t, "b-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice-multi", uint64(alice.Id))
		waitClientRuntimeTotals(t, []uint64{uint64(alice.Id)}, map[uint64][2]int64{uint64(alice.Id): {int64(uA + uB), int64(dA + dB)}})
		base := clientRuntimeTotals(t, []uint64{uint64(alice.Id)})[uint64(alice.Id)]
		var deltaUp, deltaDown int64

		var mu sync.Mutex
		revokedByTag := map[string]int{}
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "revoke_invalid_auth" && target == inboundA.Tag {
				return fmt.Errorf("injected inbound A revoke failure")
			}
			return nil
		}
		coreApplyRevokeResultHook = func(tag string, res core.InboundAuthRevokeResult) {
			mu.Lock()
			revokedByTag[tag]++
			mu.Unlock()
		}
		var row model.Client
		if err := database.GetDB().First(&row, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, row, func(p map[string]any) {
			p["uuid"] = uuid2
			p["config"] = map[string]any{"vless": map[string]any{"name": "alice-multi", "uuid": uuid2, "flow": ""}}
		}); err != nil {
			t.Fatalf("rotation save: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || len(state.Pending) == 0 {
			t.Fatalf("state after inbound A revoke failure = %+v pending=%d", result, len(state.Pending))
		}
		mu.Lock()
		if revokedByTag[inboundA.Tag] != 0 || revokedByTag[inboundB.Tag] != 1 {
			mu.Unlock()
			t.Fatalf("per-inbound revoke results = %v, want A=0 B=1", revokedByTag)
		}
		mu.Unlock()
		// Inbound B's old carrier was revoked despite A's failure.
		exchangeOrClosed(t, connB, true, "b-old-revoked")
		if ok, _ := tryOpenSocks(t, oldPortB, echoPort); ok {
			t.Fatal("old B mux opened new stream after B revoke")
		}
		// Inbound A's old carrier awaits retry; its new credential works.
		exchangeAndAccumulate(t, connA, "a-old-awaiting-retry", &deltaUp, &deltaDown)
		newPortA := startApplySmuxClient(t, portA, uuid2)
		newConnA := iv306aOpenSocks(t, newPortA, echoPort)
		exchangeAndAccumulate(t, newConnA, "a-new", &deltaUp, &deltaDown)
		newPortB := startApplySmuxClient(t, portB, uuid2)
		newConnB := iv306aOpenSocks(t, newPortB, echoPort)
		exchangeAndAccumulate(t, newConnB, "b-new", &deltaUp, &deltaDown)
		bobConn.exchange(t, "bob-alive")
		bobNew := iv306aOpenSocks(t, bobPort, echoPort)
		bobNew.exchange(t, "bob-new")

		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after per-inbound failure = %+v err=%v", retried, err)
		}
		mu.Lock()
		if revokedByTag[inboundA.Tag] != 1 || revokedByTag[inboundB.Tag] != 2 {
			mu.Unlock()
			t.Fatalf("retry revoke results = %v, want A=1 B=2 (B re-invoked idempotently)", revokedByTag)
		}
		mu.Unlock()
		exchangeOrClosed(t, connA, true, "a-old-after-retry")
		if ok, _ := tryOpenSocks(t, oldPortA, echoPort); ok {
			t.Fatal("old A mux opened new stream after retry")
		}
		exchangeAndAccumulate(t, newConnA, "a-new-after-retry", &deltaUp, &deltaDown)
		exchangeAndAccumulate(t, newConnB, "b-new-after-retry", &deltaUp, &deltaDown)
		bobConn.exchange(t, "bob-after-retry")
		bobNew.exchange(t, "bob-new-after-retry")
		want := [2]int64{base[0] + deltaUp, base[1] + deltaDown}
		waitClientRuntimeTotals(t, []uint64{uint64(alice.Id)}, map[uint64][2]int64{uint64(alice.Id): want})
	})
}

func probeConnExchange(conn *iv306aEchoConn, msg string) bool {
	_ = conn.conn.SetDeadline(time.Now().Add(2 * time.Second))
	defer conn.conn.SetDeadline(time.Time{})
	if _, err := conn.conn.Write([]byte(msg + "\n")); err != nil {
		return false
	}
	_, err := conn.r.ReadString('\n')
	return err == nil
}

func TestCoreApplyAuthGenerationUpdateFailureFallbackAndRetry(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuid1  = "1f1f1f1f-1f1f-41f1-81f1-1f1f1f1f1f11"
			uuid2  = "1f1f1f1f-1f1f-41f1-81f1-1f1f1f1f1f12"
			uuidB  = "1f1f1f1f-1f1f-41f1-81f1-1f1f1f1f1f13"
			uuidB2 = "1f1f1f1f-1f1f-41f1-81f1-1f1f1f1f1f14"
		)
		alice := saveVLESSClientMany(t, "alice-updfail", uuid1, []uint{inbound.Id})
		bob := saveVLESSClientMany(t, "bob-updfail", uuidB, []uint{inbound.Id})
		oldPort := startApplySmuxClient(t, port, uuid1)
		bobPort := startApplySmuxClient(t, port, uuidB)
		oldConn := iv306aOpenSocks(t, oldPort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		oldConn.exchange(t, "old-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice-updfail", uint64(alice.Id))
		var revokeResults int32
		coreApplyRevokeResultHook = func(tag string, res core.InboundAuthRevokeResult) {
			if tag == inbound.Tag {
				atomic.AddInt32(&revokeResults, 1)
			}
		}
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if target == inbound.Tag && (kind == "inbound_users" || kind == "inbound_rebuild_add") {
				return fmt.Errorf("injected %s failure", kind)
			}
			return nil
		}
		var row model.Client
		if err := database.GetDB().First(&row, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, row, func(p map[string]any) {
			p["uuid"] = uuid2
			p["config"] = map[string]any{"vless": map[string]any{"name": "alice-updfail", "uuid": uuid2, "flow": ""}}
		}); err != nil {
			t.Fatalf("rotation save: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || result.Error == "" || len(state.Pending) == 0 {
			t.Fatalf("update failure state = %+v pending=%d", result, len(state.Pending))
		}
		if atomic.LoadInt32(&revokeResults) != 0 {
			t.Fatalf("failed update called revoke result: %d", revokeResults)
		}
		if conn, err := netDialLoopback(port); err == nil {
			_ = conn.Close()
			t.Fatal("failed update/rebuild left inbound listener up")
		}
		// Hard assertions for structural fallback failure: old alice stream and
		// old mux carrier must be unusable, and a fresh old-credential client
		// must fail, while bob's existing carrier and long connection continue.
		if probeConnExchange(oldConn, "old-during-failure") {
			t.Fatal("old alice stream still answered during failed structural fallback")
		}
		if ok, _ := tryOpenSocks(t, oldPort, echoPort); ok {
			t.Fatal("old alice mux opened a new stream during failed structural fallback")
		}
		freshOldDuringFailure := startApplySmuxClient(t, port, uuid1)
		if ok, _ := tryOpenSocks(t, freshOldDuringFailure, echoPort); ok {
			t.Fatal("old alice credential authenticated during failed structural fallback")
		}
		if !probeConnExchange(bobConn, "bob-during-failure") {
			t.Fatal("unrelated bob long connection dropped during failed update fallback")
		}
		bobExtraDuringFailure := iv306aOpenSocks(t, bobPort, echoPort)
		bobExtraDuringFailure.exchange(t, "bob-extra-during-failure")

		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after update failure = %+v err=%v", retried, err)
		}
		if atomic.LoadInt32(&revokeResults) != 0 {
			t.Fatalf("structural fallback retry faked generation revoke: %d", revokeResults)
		}
		newPort := startApplySmuxClient(t, port, uuid2)
		newConn := iv306aOpenSocks(t, newPort, echoPort)
		newConn.exchange(t, "new-after-retry")
		newConn2 := iv306aOpenSocks(t, newPort, echoPort)
		newConn2.exchange(t, "new-after-retry-2")
		freshOld := startApplySmuxClient(t, port, uuid1)
		if ok, _ := tryOpenSocks(t, freshOld, echoPort); ok {
			t.Fatal("old credential authenticated after structural fallback retry")
		}
		// Hard assertions after retry: the old stream/carrier stays dead even
		// after the replacement inbound starts; bob's old carrier/connection
		// survives and can still open new streams.
		if probeConnExchange(oldConn, "old-after-retry") {
			t.Fatal("old alice stream still answered after structural fallback retry")
		}
		if ok, _ := tryOpenSocks(t, oldPort, echoPort); ok {
			t.Fatal("old alice mux opened a new stream after structural fallback retry")
		}
		if !probeConnExchange(bobConn, "bob-after-retry") {
			t.Fatal("unrelated bob long connection dropped after structural fallback retry")
		}
		if probeConnExchange(bobExtraDuringFailure, "bob-extra-after-retry") == false {
			// The extra stream was opened on bob's old carrier; it must remain.
			t.Fatal("bob old-carrier stream dropped after structural fallback retry")
		}
		bobNew := iv306aOpenSocks(t, bobPort, echoPort)
		bobNew.exchange(t, "bob-after-retry")

		// Next bob rotation on the rebuilt inbound must close bob's legacy old
		// carrier/session through the shared registry and in-place revoke.
		var bobRow model.Client
		if err := database.GetDB().First(&bobRow, bob.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, bobRow, func(p map[string]any) {
			p["uuid"] = uuidB2
			p["config"] = map[string]any{"vless": map[string]any{"name": "bob-updfail", "uuid": uuidB2, "flow": ""}}
		}); err != nil {
			t.Fatalf("bob rotation after rebuild: %v", err)
		}
		state, result = latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("bob rotation state = %+v pending=%d", result, len(state.Pending))
		}
		if atomic.LoadInt32(&revokeResults) != 1 {
			t.Fatalf("bob rotation in-place revoke results = %d, want 1", revokeResults)
		}
		exchangeOrClosed(t, bobConn, true, "bob-old-after-rotation")
		exchangeOrClosed(t, bobNew, true, "bob-new-old-carrier-after-rotation")
		exchangeOrClosed(t, bobExtraDuringFailure, true, "bob-extra-after-rotation")
		if ok, _ := tryOpenSocks(t, bobPort, echoPort); ok {
			t.Fatal("old bob mux opened a new stream after bob rotation")
		}
		bobNewPort := startApplySmuxClient(t, port, uuidB2)
		bobNewConn := iv306aOpenSocks(t, bobNewPort, echoPort)
		bobNewConn.exchange(t, "bob-new-cred")
		newConn.exchange(t, "alice-after-bob-rotation")
		newConn2.exchange(t, "alice-after-bob-rotation-2")
	})
}

func netDialLoopback(port int) (net.Conn, error) {
	return net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 300*time.Millisecond)
}

func TestCoreApplyAuthGenerationUnsupportedProtocolNotFaked(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, _ := setupProductionApplyCorePayload(t, map[string]any{"type": "vmess"})
		const uuid1 = "2a2a2a2a-2a2a-42a2-82a2-2a2a2a2a2a11"
		const uuid2 = "2a2a2a2a-2a2a-42a2-82a2-2a2a2a2a2a12"
		createVMess := func(uuid string) model.Client {
			payload := map[string]any{
				"name": "vmess-user", "enable": true, "remark": "vmess-user", "uuid": uuid,
				"config":   map[string]any{"vmess": map[string]any{"name": "vmess-user", "uuid": uuid, "alterId": 0}},
				"inbounds": []uint{inbound.Id},
				"links":    []map[string]string{},
			}
			data, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := (&ConfigService{}).Save("clients", "new", data, "", "admin", "panel.example"); err != nil {
				t.Fatalf("save vmess client: %v", err)
			}
			var row model.Client
			if err := db.Where("name = ?", "vmess-user").First(&row).Error; err != nil {
				t.Fatal(err)
			}
			return row
		}
		client := createVMess(uuid1)
		var mu sync.Mutex
		var results []core.InboundAuthRevokeResult
		var clientRevokeCalls int32
		coreApplyRevokeResultHook = func(tag string, res core.InboundAuthRevokeResult) {
			if tag == inbound.Tag {
				mu.Lock()
				results = append(results, res)
				mu.Unlock()
			}
		}
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "revoke_client_sessions" {
				atomic.AddInt32(&clientRevokeCalls, 1)
			}
			return nil
		}
		// Trigger another in-place VMess update (credential edit).
		if err := saveClientEdit(t, client, func(p map[string]any) {
			p["uuid"] = uuid2
			p["config"] = map[string]any{"vmess": map[string]any{"name": "vmess-user", "uuid": uuid2, "alterId": 0}}
		}); err != nil {
			t.Fatalf("vmess credential update: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("unsupported protocol task state = %+v pending=%d", result, len(state.Pending))
		}
		mu.Lock()
		if len(results) != 1 || results[0].Supported || results[0].Carriers != 0 || results[0].Sessions != 0 {
			mu.Unlock()
			t.Fatalf("unsupported protocol revoke result = %+v, want Supported=false zeros", results)
		}
		mu.Unlock()
		if atomic.LoadInt32(&clientRevokeCalls) != 0 {
			t.Fatalf("unsupported protocol fell back to whole-client revoke: %d", clientRevokeCalls)
		}
		direct, err := corePtr.RevokeInvalidInboundAuth(inbound.Tag)
		if err != nil || direct.Supported {
			t.Fatalf("direct unsupported RevokeInvalidInboundAuth = %+v err=%v", direct, err)
		}
		missing, err := corePtr.RevokeInvalidInboundAuth("missing-inbound-tag")
		if err != nil || missing.Supported || missing.Carriers != 0 || missing.Sessions != 0 {
			t.Fatalf("unhit inbound RevokeInvalidInboundAuth = %+v err=%v", missing, err)
		}
	})
}

func TestCoreApplyAuthGenerationStructuralRebuildDoesNotFakePerGeneration(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuid1 = "2b2b2b2b-2b2b-42b2-82b2-2b2b2b2b2b11"
			uuidB = "2b2b2b2b-2b2b-42b2-82b2-2b2b2b2b2b12"
		)
		alice := saveVLESSClientMany(t, "alice-struct", uuid1, []uint{inbound.Id})
		saveVLESSClientMany(t, "bob-struct", uuidB, []uint{inbound.Id})
		oldPort := startApplySmuxClient(t, port, uuid1)
		bobPort := startApplySmuxClient(t, port, uuidB)
		oldConn := iv306aOpenSocks(t, oldPort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		oldConn.exchange(t, "struct-init")
		bobConn.exchange(t, "bob-struct-init")
		iv306aWaitSession(t, corePtr, "alice-struct", uint64(alice.Id))
		var revokeResultCalls int32
		coreApplyRevokeResultHook = func(tag string, res core.InboundAuthRevokeResult) {
			if tag == inbound.Tag {
				atomic.AddInt32(&revokeResultCalls, 1)
			}
		}
		// Structural inbound edit uses the structural handover path, not the
		// in-place RevokeInvalidInboundAuth receipt. Unchanged alice/bob tokens,
		// existing carriers and new streams must survive the rebuild.
		if _, err := (&ConfigService{}).Save("inbounds", "edit", inboundEditPayloadFor(t, inbound.Id), "", "admin", "panel.example"); err != nil {
			t.Fatalf("structural inbound edit: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("structural edit state = %+v pending=%d", result, len(state.Pending))
		}
		if atomic.LoadInt32(&revokeResultCalls) != 0 {
			t.Fatalf("structural rebuild faked per-generation in-place revoke: %d", revokeResultCalls)
		}
		oldConn.exchange(t, "alice-after-structural-edit")
		bobConn.exchange(t, "bob-after-structural-edit")
		aliceExtra := iv306aOpenSocks(t, oldPort, echoPort)
		aliceExtra.exchange(t, "alice-new-stream-after-structural-edit")
		bobExtra := iv306aOpenSocks(t, bobPort, echoPort)
		bobExtra.exchange(t, "bob-new-stream-after-structural-edit")
		// Full config reload/restart also does not claim per-generation in-place
		// revoke; it stops the whole old box (all old connections end).
		baseCfg, err := (&SettingService{}).GetConfig()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := (&ConfigService{}).Save("config", "edit", json.RawMessage(baseCfg), "", "admin", "panel.example"); err != nil {
			t.Fatalf("config reload save: %v", err)
		}
		state, result = latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("config reload state = %+v pending=%d", result, len(state.Pending))
		}
		if atomic.LoadInt32(&revokeResultCalls) != 0 {
			t.Fatalf("full reload/restart faked per-generation revoke: %d", revokeResultCalls)
		}
		exchangeOrClosed(t, oldConn, true, "alice-after-full-reload")
		exchangeOrClosed(t, bobConn, true, "bob-after-full-reload")
		aliceNewPort := startApplySmuxClient(t, port, uuid1)
		aliceNewConn := iv306aOpenSocks(t, aliceNewPort, echoPort)
		aliceNewConn.exchange(t, "alice-after-full-reload-new")
		bobNewPort := startApplySmuxClient(t, port, uuidB)
		bobNewConn := iv306aOpenSocks(t, bobNewPort, echoPort)
		bobNewConn.exchange(t, "bob-after-full-reload-new")
	})
}
