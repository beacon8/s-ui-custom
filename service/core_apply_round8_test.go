package service

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func round8PartCount(tasks []coreApplyTask) int {
	total := 0
	for _, task := range tasks {
		total += len(taskApplyParts(task))
	}
	return total
}

func round8RequestIntents(tasks []coreApplyTask) int {
	total := 0
	for _, task := range tasks {
		for _, part := range taskApplyParts(task) {
			if normalizePendingTaskRequest(coreApplyTask{Version: part.Version, Req: part.Req}).needsApply() {
				total++
			}
		}
	}
	return total
}

func round8PendingBytes(t *testing.T, state coreApplyState) int {
	t.Helper()
	data, err := json.Marshal(state.Pending)
	if err != nil {
		t.Fatal(err)
	}
	return len(data)
}

func round8StateBytes(t *testing.T, state coreApplyState) int {
	t.Helper()
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return len(data)
}

func round8AppendCompact(state *coreApplyState, version uint64, req CoreApplyRequest) {
	state.Version = version
	state.Pending = append(state.Pending, coreApplyTask{Version: version, Req: req})
	if len(state.Pending) > maxCoreApplyPending {
		compactPendingLocked(state, version)
	}
}

func TestCoreApplyRound8CompactionRepeatedIntentBounded(t *testing.T) {
	state := coreApplyState{}
	for v := uint64(1); v <= 513; v++ {
		round8AppendCompact(&state, v, CoreApplyRequest{IdentityChanged: true})
		switch v {
		case 33, 65, 97, 129, 161, 257, 513:
			parts := round8PartCount(state.Pending)
			intents := round8RequestIntents(state.Pending)
			pendingBytes := round8PendingBytes(t, state)
			stateBytes := round8StateBytes(t, state)
			t.Logf("identity-only commits=%d pending=%d parts=%d intents=%d pendingBytes=%d stateBytes=%d", v, len(state.Pending), parts, intents, pendingBytes, stateBytes)
			if len(state.Pending) != 1 {
				t.Errorf("commits=%d outer pending=%d, want 1", v, len(state.Pending))
			}
			if parts != 1 {
				t.Errorf("commits=%d internal parts=%d, want coalesced 1", v, parts)
			}
			if pendingBytes > 512 {
				t.Errorf("commits=%d pending bytes=%d, want bounded <=512", v, pendingBytes)
			}
			if stateBytes > 16384 {
				t.Errorf("commits=%d state bytes=%d, want bounded <=16384", v, stateBytes)
			}
			if len(state.Pending) == 1 {
				partsNow := taskApplyParts(state.Pending[0])
				if len(partsNow) == 0 || partsNow[len(partsNow)-1].Version != v {
					t.Errorf("commits=%d latest retained part version=%+v, want %d", v, partsNow, v)
				}
			}
		}
	}

	// Same inbound id repeated for many commits must remain one coalesced intent
	// with the latest version rather than accumulating one version segment per commit.
	stateSame := coreApplyState{}
	for v := uint64(1); v <= 321; v++ {
		round8AppendCompact(&stateSame, v, CoreApplyRequest{InboundIDs: []uint{7}, IdentityChanged: true})
	}
	partsSame := round8PartCount(stateSame.Pending)
	reqSame := unionPendingRequest(expandPendingTasksForApply(stateSame.Pending))
	t.Logf("same-id commits=321 pending=%d parts=%d pendingBytes=%d stateBytes=%d", len(stateSame.Pending), partsSame, round8PendingBytes(t, stateSame), round8StateBytes(t, stateSame))
	if len(stateSame.Pending) != 1 || partsSame != 1 {
		t.Errorf("same-id repeated history: pending=%d parts=%d, want 1/1", len(stateSame.Pending), partsSame)
	}
	if len(reqSame.InboundIDs) != 1 || reqSame.InboundIDs[0] != 7 || !reqSame.IdentityChanged {
		t.Errorf("same-id union request = %+v", reqSame)
	}

	// Distinct ids/tags repeated in cycles are bounded by distinct intents, not commits.
	ids := []uint{11, 12, 13}
	tags := []string{"r8-tag-a", "r8-tag-b"}
	lastTagVersion := map[string]uint64{}
	stateMixed := coreApplyState{}
	for v := uint64(1); v <= 161; v++ {
		id := ids[int((v-1)%uint64(len(ids)))]
		tag := tags[int((v-1)%uint64(len(tags)))]
		lastTagVersion[tag] = v
		round8AppendCompact(&stateMixed, v, CoreApplyRequest{InboundIDs: []uint{id}, InboundDeleteTags: []string{tag}})
	}
	partsMixed := round8PartCount(stateMixed.Pending)
	reqMixed := unionPendingRequest(expandPendingTasksForApply(stateMixed.Pending))
	t.Logf("distinct-intents commits=161 pending=%d parts=%d intents=%d pendingBytes=%d stateBytes=%d", len(stateMixed.Pending), partsMixed, round8RequestIntents(stateMixed.Pending), round8PendingBytes(t, stateMixed), round8StateBytes(t, stateMixed))
	if partsMixed > len(ids)+len(tags) {
		t.Errorf("distinct intents parts=%d exceeds distinct ids+tags=%d", partsMixed, len(ids)+len(tags))
	}
	for _, id := range ids {
		if !containsUint(reqMixed.InboundIDs, id) {
			t.Errorf("distinct id %d lost from coalesced request %+v", id, reqMixed)
		}
	}
	for _, tag := range tags {
		if !containsString(reqMixed.InboundDeleteTags, tag) {
			t.Errorf("distinct tag %s lost from coalesced request %+v", tag, reqMixed)
		}
		if token := reqMixed.InboundDeleteIntentTokens[tag]; token != lastTagVersion[tag] {
			t.Errorf("delete token for %s = %d, want latest %d", tag, token, lastTagVersion[tag])
		}
	}
}

func TestCoreApplyRound8CompactionSnapshotBoundaries(t *testing.T) {
	build := func(extra map[uint64]CoreApplyRequest, last uint64) coreApplyState {
		state := coreApplyState{}
		for v := uint64(1); v <= last; v++ {
			req, ok := extra[v]
			if !ok {
				req = CoreApplyRequest{IdentityChanged: true}
			}
			round8AppendCompact(&state, v, req)
		}
		return state
	}
	// Old actions at/below the coverage point are filtered; repeated identity
	// remains because its latest version is above the boundary.
	old := build(map[uint64]CoreApplyRequest{
		1:  {ReloadConfig: true},
		2:  {InboundIDs: []uint{7}},
		3:  {InboundDeleteTags: []string{"r8-old-tag"}},
		20: {RestartInboundIDs: []uint{11}},
	}, 100)
	uncovered := filterUncoveredPendingTasks(expandPendingTasksForApply(old.Pending), 40)
	req := unionPendingRequest(uncovered)
	if req.ReloadConfig || containsUint(req.InboundIDs, 7) || containsString(req.InboundDeleteTags, "r8-old-tag") || containsUint(req.RestartInboundIDs, 11) {
		t.Fatalf("covered old actions replayed after coalescing: %+v", req)
	}
	if !req.IdentityChanged {
		t.Fatalf("newer repeated identity intent was dropped: %+v", req)
	}

	// Same action (reload) on both sides of the coverage point: the newer
	// occurrence must survive, while covering all versions removes it.
	beforeAfter := build(map[uint64]CoreApplyRequest{
		1:  {ReloadConfig: true},
		90: {ReloadConfig: true},
	}, 100)
	req = unionPendingRequest(filterUncoveredPendingTasks(expandPendingTasksForApply(beforeAfter.Pending), 40))
	if !req.ReloadConfig {
		t.Fatal("new reload after coverage boundary was lost")
	}
	allCovered := filterUncoveredPendingTasks(expandPendingTasksForApply(beforeAfter.Pending), 100)
	if len(allCovered) != 0 {
		t.Fatalf("fully covered pending still uncovered: %+v", allCovered)
	}

	// Old restart filtered, new restart kept; delete old/new tokens preserved.
	restartDelete := build(map[uint64]CoreApplyRequest{
		3:  {InboundDeleteTags: []string{"r8-old-tag"}},
		20: {RestartInboundIDs: []uint{11}},
		70: {RestartInboundIDs: []uint{12}},
		80: {InboundDeleteTags: []string{"r8-new-tag"}},
	}, 100)
	req = unionPendingRequest(filterUncoveredPendingTasks(expandPendingTasksForApply(restartDelete.Pending), 40))
	if containsUint(req.RestartInboundIDs, 11) || !containsUint(req.RestartInboundIDs, 12) {
		t.Fatalf("restart boundary filtering wrong: %+v", req)
	}
	if containsString(req.InboundDeleteTags, "r8-old-tag") || !containsString(req.InboundDeleteTags, "r8-new-tag") {
		t.Fatalf("delete tag boundary filtering wrong: %+v", req)
	}
	if token := req.InboundDeleteIntentTokens["r8-new-tag"]; token != 80 {
		t.Fatalf("new delete tag token = %d, want 80", token)
	}
}

func TestCoreApplyRound8CompactionPreservesOldMultipartAndDeleteTokens(t *testing.T) {
	state := coreApplyState{
		Version: 60,
		Pending: []coreApplyTask{
			{
				Version: 60,
				Req:     CoreApplyRequest{IdentityChanged: true},
				Parts: []coreApplyTaskPart{
					{Version: 1, Req: CoreApplyRequest{InboundRemovals: []string{"r8-legacy-del"}}},
					{Version: 2, Req: CoreApplyRequest{ReloadConfig: true}},
					{Version: 30, Req: CoreApplyRequest{InboundIDs: []uint{7}, InboundUpsertIDs: []uint{5}, InboundRemovals: []string{"r8-old-tag"}}},
					{Version: 35, Req: CoreApplyRequest{InboundDeleteTags: []string{"r8-explicit-old"}, InboundDeleteIntentTokens: map[string]uint64{"r8-explicit-old": 35}}},
				},
			},
			{Version: 65, Req: CoreApplyRequest{InboundRemovals: []string{"r8-legacy-noparts"}}},
			{Version: 80, Req: CoreApplyRequest{InboundDeleteTags: []string{"r8-explicit-new"}}},
		},
	}
	for v := uint64(81); v <= 110; v++ {
		round8AppendCompact(&state, v, CoreApplyRequest{IdentityChanged: true})
	}
	if len(state.Pending) != 1 {
		t.Fatalf("old multipart compaction pending=%d", len(state.Pending))
	}
	t.Logf("old-multipart commits=110 pending=%d parts=%d intents=%d pendingBytes=%d stateBytes=%d", len(state.Pending), round8PartCount(state.Pending), round8RequestIntents(state.Pending), round8PendingBytes(t, state), round8StateBytes(t, state))
	req := unionPendingRequest(expandPendingTasksForApply(state.Pending))
	if token := req.InboundDeleteIntentTokens["r8-legacy-del"]; token != 1 {
		t.Fatalf("old multipart legacy delete token = %d, want 1", token)
	}
	if token := req.InboundDeleteIntentTokens["r8-legacy-noparts"]; token != 65 {
		t.Fatalf("no-parts legacy delete token = %d, want 65", token)
	}
	if token := req.InboundDeleteIntentTokens["r8-explicit-old"]; token != 35 {
		t.Fatalf("old explicit delete token = %d, want 35", token)
	}
	if token := req.InboundDeleteIntentTokens["r8-explicit-new"]; token != 80 {
		t.Fatalf("new explicit delete token = %d, want 80", token)
	}
	if req.InboundDeleteIntentTokens["r8-old-tag"] != 0 {
		t.Fatalf("plain oldTag removal was reclassified as delete: %+v", req.InboundDeleteIntentTokens)
	}
	if !containsString(req.InboundRemovals, "r8-old-tag") || !containsString(req.InboundRemovals, "r8-legacy-del") {
		t.Fatalf("old removals lost in compaction: %+v", req.InboundRemovals)
	}

	uncovered := unionPendingRequest(filterUncoveredPendingTasks(expandPendingTasksForApply(state.Pending), 40))
	if uncovered.ReloadConfig {
		t.Fatalf("covered old reload retained: %+v", uncovered)
	}
	if containsString(uncovered.InboundDeleteTags, "r8-legacy-del") || containsString(uncovered.InboundDeleteTags, "r8-explicit-old") {
		t.Fatalf("covered old deletes retained: %+v", uncovered)
	}
	if !containsString(uncovered.InboundDeleteTags, "r8-legacy-noparts") || !containsString(uncovered.InboundDeleteTags, "r8-explicit-new") {
		t.Fatalf("new deletes lost: %+v", uncovered)
	}
	if uncovered.InboundDeleteIntentTokens["r8-legacy-noparts"] != 65 || uncovered.InboundDeleteIntentTokens["r8-explicit-new"] != 80 {
		t.Fatalf("new delete tokens lost: %+v", uncovered.InboundDeleteIntentTokens)
	}
	uncoveredLater := unionPendingRequest(filterUncoveredPendingTasks(expandPendingTasksForApply(state.Pending), 70))
	if containsString(uncoveredLater.InboundDeleteTags, "r8-legacy-noparts") || !containsString(uncoveredLater.InboundDeleteTags, "r8-explicit-new") {
		t.Fatalf("later boundary filtering wrong: %+v", uncoveredLater)
	}
}

func TestCoreApplyRound8CompactionRealDBBounded(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, _, _ = setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		cfg := &ConfigService{}
		if err := cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		if _, ok := coreApplySnapshotReceiptFor(); ok {
			t.Fatal("stopped core unexpectedly has snapshot receipt")
		}
		for v := uint64(1); v <= 65; v++ {
			if _, err := RunCoreApplyTx(CoreApplyRequest{IdentityChanged: true}, nil); err != nil {
				t.Fatalf("register identity commit %d: %v", v, err)
			}
			if v != 33 && v != 65 {
				continue
			}
			state, err := loadCoreApplyStateTx(database.GetDB(), false)
			if err != nil {
				t.Fatal(err)
			}
			var row model.Setting
			if err := database.GetDB().Where("key = ?", coreApplyStateKey).First(&row).Error; err != nil {
				t.Fatal(err)
			}
			parts := round8PartCount(state.Pending)
			pendingBytes := round8PendingBytes(t, state)
			t.Logf("realdb commits=%d pending=%d parts=%d intents=%d pendingBytes=%d persistedBytes=%d", v, len(state.Pending), parts, round8RequestIntents(state.Pending), pendingBytes, len(row.Value))
			if len(state.Pending) != 1 {
				t.Errorf("realdb commits=%d outer pending=%d, want 1", v, len(state.Pending))
			}
			if parts != 1 {
				t.Errorf("realdb commits=%d parts=%d, want coalesced 1", v, parts)
			}
			if pendingBytes > 512 {
				t.Errorf("realdb commits=%d pendingBytes=%d, want <=512", v, pendingBytes)
			}
			if len(row.Value) > 16384 {
				t.Errorf("realdb commits=%d persistedBytes=%d, want <=16384", v, len(row.Value))
			}
		}
	})
}

func TestCoreApplyRound8CompactionKeepsFreshReloadAndRestart(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const uuidA1 = "63636363-6363-4363-8363-636363636311"
		saveVLESSClientMany(t, "alice-r8reload", uuidA1, []uint{inbound.Id})
		baseCfg, err := (&SettingService{}).GetConfig()
		if err != nil {
			t.Fatal(err)
		}

		// Real new reload after two compaction rounds, with a failed attempt
		// before recovery: the reload intent must survive and run once.
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if _, err := (&ConfigService{}).Save("config", "edit", json.RawMessage(baseCfg), "", "admin", "panel.example"); err != nil {
			t.Fatalf("register reload: %v", err)
		}
		for i := 0; i < 2*maxCoreApplyPending; i++ {
			if _, err := RunCoreApplyTx(CoreApplyRequest{IdentityChanged: true}, nil); err != nil {
				t.Fatalf("register reload identity fill %d: %v", i, err)
			}
		}
		coreApplySkipPublishHook = nil
		state, _ := loadCoreApplyStateTx(database.GetDB(), false)
		if len(state.Pending) != 1 || round8PartCount(state.Pending) > 2 {
			t.Fatalf("reload compaction not bounded: pending=%d parts=%d", len(state.Pending), round8PartCount(state.Pending))
		}
		oldBox := corePtr.GetInstance()
		var reloadAttempts, reloadSuccesses int32
		var failReload int32 = 1
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "reload_config" {
				atomic.AddInt32(&reloadAttempts, 1)
				if atomic.LoadInt32(&failReload) == 1 {
					return fmt.Errorf("injected post-compaction reload failure")
				}
				atomic.AddInt32(&reloadSuccesses, 1)
			}
			return nil
		}
		failed := PublishCoreApply(CoreApplyHandle{Version: state.Version})
		if failed.State == "applied" {
			t.Fatalf("failed reload reported applied: %+v", failed)
		}
		stateFailed, _ := loadCoreApplyStateTx(database.GetDB(), false)
		if len(stateFailed.Pending) != 1 || round8PartCount(stateFailed.Pending) > 2 || round8PendingBytes(t, stateFailed) > 512 {
			t.Fatalf("failed reload pending growth: %+v", stateFailed.Pending)
		}
		atomic.StoreInt32(&failReload, 0)
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("reload after compaction retry = %+v err=%v", retried, err)
		}
		if reloadSuccesses != 1 || reloadAttempts < 2 {
			t.Fatalf("reload attempts=%d successes=%d, want failed then once", reloadAttempts, reloadSuccesses)
		}
		if corePtr.GetInstance() == oldBox {
			t.Fatal("fresh reload after compaction did not replace Box")
		}
		stateAfterReload, resultAfterReload := latestCoreApplyState(t)
		if resultAfterReload.State != "applied" || len(stateAfterReload.Pending) != 0 || stateAfterReload.Applied != stateAfterReload.Version {
			t.Fatalf("state after fresh reload = %+v state=%+v", resultAfterReload, stateAfterReload)
		}
		coreApplyApplyHook = nil

		// Real new explicit restart after two compaction rounds with mixed
		// failure, verifying old carrier cut and new credentials working.
		alicePort := startApplySmuxClient(t, port, uuidA1)
		oldConn := iv306aOpenSocks(t, alicePort, echoPort)
		oldConn.exchange(t, "alice-before-compacted-restart")
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if _, err := RunCoreApplyTx(CoreApplyRequest{RestartInboundIDs: []uint{inbound.Id}}, nil); err != nil {
			t.Fatalf("register restart: %v", err)
		}
		for i := 0; i < 2*maxCoreApplyPending; i++ {
			if _, err := RunCoreApplyTx(CoreApplyRequest{IdentityChanged: true}, nil); err != nil {
				t.Fatalf("register restart identity fill %d: %v", i, err)
			}
		}
		coreApplySkipPublishHook = nil
		stateRestart, _ := loadCoreApplyStateTx(database.GetDB(), false)
		if len(stateRestart.Pending) != 1 || round8PartCount(stateRestart.Pending) > 2 {
			t.Fatalf("restart compaction not bounded: pending=%d parts=%d", len(stateRestart.Pending), round8PartCount(stateRestart.Pending))
		}
		var restartAttempts, restartSuccesses int32
		var failRestart int32 = 1
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "inbound_restart" && target == inbound.Tag {
				atomic.AddInt32(&restartAttempts, 1)
				if atomic.LoadInt32(&failRestart) == 1 {
					return fmt.Errorf("injected post-compaction restart failure")
				}
				atomic.AddInt32(&restartSuccesses, 1)
			}
			return nil
		}
		boxBeforeRestart := corePtr.GetInstance()
		failedRestart := PublishCoreApply(CoreApplyHandle{Version: stateRestart.Version})
		if failedRestart.State == "applied" {
			t.Fatalf("failed restart reported applied: %+v", failedRestart)
		}
		oldConn.exchange(t, "alice-stream-survives-failed-restart-attempt")
		atomic.StoreInt32(&failRestart, 0)
		retried, err = RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("restart after compaction retry = %+v err=%v", retried, err)
		}
		if restartSuccesses != 1 || restartAttempts < 2 {
			t.Fatalf("restart attempts=%d successes=%d, want failed then once", restartAttempts, restartSuccesses)
		}
		if corePtr.GetInstance() != boxBeforeRestart {
			t.Fatal("explicit inbound restart unexpectedly replaced Box")
		}
		stateAfterRestart, resultAfterRestart := latestCoreApplyState(t)
		if resultAfterRestart.State != "applied" || len(stateAfterRestart.Pending) != 0 || stateAfterRestart.Applied != stateAfterRestart.Version {
			t.Fatalf("state after fresh restart = %+v state=%+v", resultAfterRestart, stateAfterRestart)
		}
		exchangeOrClosed(t, oldConn, true, "alice-old-conn-after-compacted-restart")
		newPort := startApplySmuxClient(t, port, uuidA1)
		newConn := iv306aOpenSocks(t, newPort, echoPort)
		newConn.exchange(t, "alice-new-conn-after-compacted-restart")
		coreApplyApplyHook = nil
	})
}

func containsUint(list []uint, want uint) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
