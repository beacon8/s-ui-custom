package service

import (
	"fmt"
	"testing"

	"github.com/alireza0/s-ui/database"
)

func r9AppendCompact(state *coreApplyState, version uint64, req CoreApplyRequest) {
	state.Version = version
	state.Pending = append(state.Pending, coreApplyTask{Version: version, Req: req})
	if len(state.Pending) > maxCoreApplyPending {
		compactPendingLocked(state, version)
	}
}

func r9LegacyTask(tags, upserts, restarts int) coreApplyTask {
	removals := make([]string, tags)
	for i := range removals {
		removals[i] = fmt.Sprintf("r9-old-tag-%d", i)
	}
	upsertIDs := make([]uint, upserts)
	for i := range upsertIDs {
		upsertIDs[i] = uint(1001 + i)
	}
	restartIDs := make([]uint, restarts)
	for i := range restartIDs {
		restartIDs[i] = uint(2001 + i)
	}
	return coreApplyTask{
		Version: 1,
		Req: CoreApplyRequest{
			InboundRemovals:   removals,
			InboundUpsertIDs:  upsertIDs,
			RestartInboundIDs: restartIDs,
			SyncProxyPolicies: true,
			IdentityChanged:   true,
		},
	}
}

func TestCoreApplyRound9CompactionGuardSemantics(t *testing.T) {
	const (
		tagCount     = 8
		upsertCount  = 8
		restartCount = 4
	)
	oldTags := make([]string, tagCount)
	for i := range oldTags {
		oldTags[i] = fmt.Sprintf("r9-old-tag-%d", i)
	}
	upsertIDs := make([]uint, upsertCount)
	for i := range upsertIDs {
		upsertIDs[i] = uint(1001 + i)
	}
	restartIDs := make([]uint, restartCount)
	for i := range restartIDs {
		restartIDs[i] = uint(2001 + i)
	}

	// Legacy compacted task with many oldTag removals paired with many
	// upsert/restart IDs, followed by newer versions moving subsets forward,
	// crossing an oldTag with an explicit delete, then repeated compactions.
	state := coreApplyState{
		Version: 1,
		Pending: []coreApplyTask{r9LegacyTask(tagCount, upsertCount, restartCount)},
	}
	state.Pending[0].Req.InboundDeleteTags = []string{"r9-cross-delete"}
	state.Pending[0].Req.InboundDeleteIntentTokens = map[string]uint64{"r9-cross-delete": 1}
	state.Pending[0].Req = normalizeCoreApplyRequest(state.Pending[0].Req)
	r9AppendCompact(&state, 40, CoreApplyRequest{InboundUpsertIDs: []uint{upsertIDs[0], upsertIDs[1]}})
	r9AppendCompact(&state, 41, CoreApplyRequest{RestartInboundIDs: []uint{restartIDs[0]}})
	r9AppendCompact(&state, 42, CoreApplyRequest{InboundDeleteTags: []string{oldTags[0]}})
	r9AppendCompact(&state, 43, CoreApplyRequest{InboundUpsertIDs: []uint{upsertIDs[2]}})
	for v := uint64(50); v <= 109; v++ {
		r9AppendCompact(&state, v, CoreApplyRequest{IdentityChanged: true})
	}
	if len(state.Pending) != 1 {
		t.Fatalf("compacted outer pending = %d, want 1", len(state.Pending))
	}
	parts := round8PartCount(state.Pending)
	t.Logf("round9 synthetic tags=%d upserts=%d restarts=%d commits=65 pending=%d parts=%d pendingBytes=%d stateBytes=%d", tagCount, upsertCount, restartCount, len(state.Pending), parts, round8PendingBytes(t, state), round8StateBytes(t, state))
	if parts > tagCount+upsertCount+restartCount+8 {
		t.Fatalf("compacted parts=%d exceeded distinct intent bound", parts)
	}

	all := unionPendingRequest(expandPendingTasksForApply(state.Pending))
	for i, tag := range oldTags {
		if i == 0 {
			if !containsString(all.InboundDeleteTags, tag) || all.InboundDeleteIntentTokens[tag] != 42 {
				t.Fatalf("crossing explicit delete for %s not preserved: tags=%v tokens=%v", tag, all.InboundDeleteTags, all.InboundDeleteIntentTokens)
			}
		} else if containsString(all.InboundDeleteTags, tag) || all.InboundDeleteIntentTokens[tag] != 0 {
			t.Fatalf("plain oldTag %s was reclassified as explicit delete: %+v", tag, all.InboundDeleteIntentTokens)
		}
		if !containsString(all.InboundRemovals, tag) {
			t.Fatalf("plain oldTag %s lost from removals: %v", tag, all.InboundRemovals)
		}
	}
	if !containsString(all.InboundDeleteTags, "r9-cross-delete") || all.InboundDeleteIntentTokens["r9-cross-delete"] != 1 {
		t.Fatalf("initial explicit delete token lost: %+v", all.InboundDeleteIntentTokens)
	}
	for _, id := range upsertIDs {
		if !containsUint(all.InboundUpsertIDs, id) {
			t.Fatalf("upsert id %d lost in compaction: %+v", id, all.InboundUpsertIDs)
		}
	}
	for _, id := range restartIDs {
		if !containsUint(all.RestartInboundIDs, id) {
			t.Fatalf("restart id %d lost in compaction: %+v", id, all.RestartInboundIDs)
		}
	}

	// Version prefix filtering: the old task at v1 is covered, newer moved
	// subsets/delete/identity remain. Covered old restart IDs must not be
	// replayed via any guard marker attached to a plain removal part.
	afterV1 := unionPendingRequest(filterUncoveredPendingTasks(expandPendingTasksForApply(state.Pending), 1))
	if containsString(afterV1.InboundDeleteTags, "r9-cross-delete") {
		t.Fatalf("covered initial delete survived prefix filter: %+v", afterV1)
	}
	if !containsString(afterV1.InboundDeleteTags, oldTags[0]) || afterV1.InboundDeleteIntentTokens[oldTags[0]] != 42 {
		t.Fatalf("newer crossing delete missing after prefix filter: %+v", afterV1)
	}
	for i, tag := range oldTags {
		if i != 0 && containsString(afterV1.InboundRemovals, tag) {
			t.Fatalf("covered oldTag %s survived prefix filter", tag)
		}
	}
	if len(afterV1.InboundUpsertIDs) != 3 || !containsUint(afterV1.InboundUpsertIDs, upsertIDs[0]) || !containsUint(afterV1.InboundUpsertIDs, upsertIDs[1]) || !containsUint(afterV1.InboundUpsertIDs, upsertIDs[2]) {
		t.Fatalf("newer moved upsert subset wrong after prefix filter: %+v", afterV1.InboundUpsertIDs)
	}
	if len(afterV1.RestartInboundIDs) != 1 || afterV1.RestartInboundIDs[0] != restartIDs[0] {
		t.Fatalf("covered old restart replayed or newer restart lost: %+v", afterV1.RestartInboundIDs)
	}

	// Covering through v42 keeps only the newer v43 upsert and identity task;
	// no old removal/restart/delete marker may leak through guard fields.
	afterV42 := unionPendingRequest(filterUncoveredPendingTasks(expandPendingTasksForApply(state.Pending), 42))
	if !afterV42.IdentityChanged {
		t.Fatalf("newer identity intent lost after v42 filter: %+v", afterV42)
	}
	if len(afterV42.InboundRemovals) != 0 || len(afterV42.RestartInboundIDs) != 0 || len(afterV42.InboundDeleteTags) != 0 {
		t.Fatalf("covered removal/restart/delete leaked through guard fields after v42: %+v", afterV42)
	}
	if len(afterV42.InboundUpsertIDs) != 1 || afterV42.InboundUpsertIDs[0] != upsertIDs[2] {
		t.Fatalf("newer v43 upsert lost after v42 filter: %+v", afterV42.InboundUpsertIDs)
	}
	afterV43 := unionPendingRequest(filterUncoveredPendingTasks(expandPendingTasksForApply(state.Pending), 43))
	if !afterV43.IdentityChanged || len(afterV43.InboundRemovals) != 0 || len(afterV43.InboundUpsertIDs) != 0 || len(afterV43.RestartInboundIDs) != 0 || len(afterV43.InboundDeleteTags) != 0 {
		t.Fatalf("covered actions leaked through guard fields after v43: %+v", afterV43)
	}
	afterAll := filterUncoveredPendingTasks(expandPendingTasksForApply(state.Pending), 109)
	if len(afterAll) != 0 {
		t.Fatalf("fully covered pending still uncovered: %+v", afterAll)
	}
}

func TestCoreApplyRound9CompactionGuardAttachedWhenUpsertsMoveForward(t *testing.T) {
	oldTags := []string{"r9-moved-old-0", "r9-moved-old-1", "r9-moved-old-2"}
	upsertIDs := []uint{3001, 3002, 3003, 3004}
	restartIDs := []uint{4001, 4002}
	state := coreApplyState{
		Version: 1,
		Pending: []coreApplyTask{{
			Version: 1,
			Req: CoreApplyRequest{
				InboundRemovals:   oldTags,
				InboundUpsertIDs:  upsertIDs,
				RestartInboundIDs: restartIDs,
				IdentityChanged:   true,
			},
		}},
	}
	// Every paired upsert/restart moves to v2, leaving the v1 part with only
	// plain removals; the guard must carry a real marker so normalization does
	// not upgrade those old tags to explicit deletes.
	r9AppendCompact(&state, 2, CoreApplyRequest{InboundUpsertIDs: upsertIDs, RestartInboundIDs: restartIDs})
	for v := uint64(3); v <= 33; v++ {
		r9AppendCompact(&state, v, CoreApplyRequest{IdentityChanged: true})
	}
	if len(state.Pending) != 1 {
		t.Fatalf("moved guard compaction pending=%d, want 1", len(state.Pending))
	}
	t.Logf("round9 moved-guard pending=%d parts=%d pendingBytes=%d stateBytes=%d", len(state.Pending), round8PartCount(state.Pending), round8PendingBytes(t, state), round8StateBytes(t, state))
	all := unionPendingRequest(expandPendingTasksForApply(state.Pending))
	for _, tag := range oldTags {
		if !containsString(all.InboundRemovals, tag) || containsString(all.InboundDeleteTags, tag) || all.InboundDeleteIntentTokens[tag] != 0 {
			t.Fatalf("moved plain tag %s misclassified or lost: removals=%v deletes=%v tokens=%v", tag, all.InboundRemovals, all.InboundDeleteTags, all.InboundDeleteIntentTokens)
		}
	}
	for _, id := range upsertIDs {
		if !containsUint(all.InboundUpsertIDs, id) {
			t.Fatalf("moved upsert id %d lost", id)
		}
	}
	for _, id := range restartIDs {
		if !containsUint(all.RestartInboundIDs, id) {
			t.Fatalf("moved restart id %d lost", id)
		}
	}
	prefixV1 := unionPendingRequest(filterUncoveredPendingTasks(expandPendingTasksForApply(state.Pending), 1))
	if len(prefixV1.InboundRemovals) != 0 || len(prefixV1.InboundDeleteTags) != 0 {
		t.Fatalf("covered v1 removal part survived prefix filter: %+v", prefixV1)
	}
	if len(prefixV1.InboundUpsertIDs) != len(upsertIDs) || len(prefixV1.RestartInboundIDs) != len(restartIDs) {
		t.Fatalf("newer moved markers wrong after v1 filter: upserts=%v restarts=%v", prefixV1.InboundUpsertIDs, prefixV1.RestartInboundIDs)
	}
	prefixV2 := unionPendingRequest(filterUncoveredPendingTasks(expandPendingTasksForApply(state.Pending), 2))
	if !prefixV2.IdentityChanged || len(prefixV2.InboundUpsertIDs) != 0 || len(prefixV2.RestartInboundIDs) != 0 || len(prefixV2.InboundRemovals) != 0 || len(prefixV2.InboundDeleteTags) != 0 {
		t.Fatalf("covered moved part leaked after v2 filter: %+v", prefixV2)
	}
}

func TestCoreApplyRound9CompactionSerializedBound(t *testing.T) {
	for _, size := range []int{8, 32, 64} {
		pending := make([]coreApplyTask, 0, maxCoreApplyPending+1)
		pending = append(pending, r9LegacyTask(size, size, size))
		for v := 2; v <= maxCoreApplyPending+1; v++ {
			pending = append(pending, coreApplyTask{Version: uint64(v), Req: CoreApplyRequest{IdentityChanged: true}})
		}
		state := coreApplyState{Version: maxCoreApplyPending + 1, Pending: pending}
		compactPendingLocked(&state, maxCoreApplyPending+1)
		parts := round8PartCount(state.Pending)
		pendingBytes := round8PendingBytes(t, state)
		stateBytes := round8StateBytes(t, state)
		t.Logf("round9 serialized tags=%d upserts=%d restarts=%d pending=%d parts=%d pendingBytes=%d stateBytes=%d", size, size, size, len(state.Pending), parts, pendingBytes, stateBytes)
		if len(state.Pending) != 1 || parts > 2*size+4 {
			t.Fatalf("size=%d compacted pending=%d parts=%d", size, len(state.Pending), parts)
		}
	}
}

func TestCoreApplyRound9GuardRealDBSaveReopen(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inboundA, _ := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		inboundB, _ := addProductionInboundWithOptions(t, "r9-in-b", map[string]any{"multiplex": map[string]any{"enabled": true}})
		cfg := &ConfigService{}
		if err := cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		oldTags := []string{"r9-real-old-0", "r9-real-old-1", "r9-real-old-2", "r9-real-old-3"}
		first, err := RunCoreApplyTx(CoreApplyRequest{
			InboundRemovals:           oldTags,
			InboundUpsertIDs:          []uint{inboundA.Id, inboundB.Id},
			RestartInboundIDs:         []uint{inboundA.Id, inboundB.Id},
			InboundDeleteTags:         []string{"r9-real-del"},
			InboundDeleteIntentTokens: map[string]uint64{"r9-real-del": 1},
			SyncProxyPolicies:         true,
			IdentityChanged:           true,
		}, nil)
		if err != nil {
			t.Fatalf("register legacy multi-tag request: %v", err)
		}
		if _, err := RunCoreApplyTx(CoreApplyRequest{InboundUpsertIDs: []uint{inboundB.Id}, RestartInboundIDs: []uint{inboundA.Id}}, nil); err != nil {
			t.Fatalf("register moved subset: %v", err)
		}
		before, err := loadCoreApplyStateTx(database.GetDB(), false)
		if err != nil {
			t.Fatal(err)
		}
		beforeUnion := unionPendingRequest(expandPendingTasksForApply(before.Pending))
		for i := 0; i < 6*maxCoreApplyPending-1; i++ {
			if _, err := RunCoreApplyTx(CoreApplyRequest{IdentityChanged: true}, nil); err != nil {
				t.Fatalf("fill identity commit %d: %v", i, err)
			}
		}
		// Reopen committed state from the DB JSON after two compaction rounds.
		reopened, err := loadCoreApplyStateTx(database.GetDB(), false)
		if err != nil {
			t.Fatal(err)
		}
		if len(reopened.Pending) != 1 {
			t.Fatalf("reopened outer pending = %d, want 1", len(reopened.Pending))
		}
		parts := round8PartCount(reopened.Pending)
		t.Logf("round9 realdb firstVersion=%d pending=%d parts=%d pendingBytes=%d stateBytes=%d", first.Version, len(reopened.Pending), parts, round8PendingBytes(t, reopened), round8StateBytes(t, reopened))
		if parts > 12 {
			t.Fatalf("reopened compacted parts=%d not bounded", parts)
		}
		after := unionPendingRequest(expandPendingTasksForApply(reopened.Pending))
		for _, tag := range oldTags {
			if !containsString(after.InboundRemovals, tag) {
				t.Fatalf("real DB oldTag %s lost after save/reopen: %v", tag, after.InboundRemovals)
			}
			if containsString(after.InboundDeleteTags, tag) {
				t.Fatalf("real DB plain oldTag %s upgraded to delete: %+v", tag, after.InboundDeleteTags)
			}
		}
		if !containsString(after.InboundDeleteTags, "r9-real-del") || after.InboundDeleteIntentTokens["r9-real-del"] != 1 {
			t.Fatalf("real DB explicit delete token changed: %+v", after.InboundDeleteIntentTokens)
		}
		if len(after.InboundUpsertIDs) != len(beforeUnion.InboundUpsertIDs) || len(after.RestartInboundIDs) != len(beforeUnion.RestartInboundIDs) || len(after.InboundRemovals) != len(beforeUnion.InboundRemovals) {
			t.Fatalf("real DB save/reopen changed intent sets: before=%+v after=%+v", beforeUnion, after)
		}
		prefix := unionPendingRequest(filterUncoveredPendingTasks(expandPendingTasksForApply(reopened.Pending), first.Version))
		if len(prefix.InboundDeleteTags) != 0 || len(prefix.InboundRemovals) != 0 {
			t.Fatalf("real DB covered old tags/delete survived prefix filter: removals=%v deletes=%v", prefix.InboundRemovals, prefix.InboundDeleteTags)
		}
		if len(prefix.InboundUpsertIDs) != 1 || prefix.InboundUpsertIDs[0] != inboundB.Id {
			t.Fatalf("real DB moved upsert subset wrong: %+v", prefix.InboundUpsertIDs)
		}
		if len(prefix.RestartInboundIDs) != 1 || prefix.RestartInboundIDs[0] != inboundA.Id {
			t.Fatalf("real DB moved restart subset wrong: %+v", prefix.RestartInboundIDs)
		}
	})
}

func BenchmarkCoreApplyRound9LegacyGuardCompaction(b *testing.B) {
	for _, size := range []int{8, 32, 64} {
		size := size
		b.Run(fmt.Sprintf("tags%d_upserts%d_restarts%d", size, size, size), func(b *testing.B) {
			pending := make([]coreApplyTask, 0, maxCoreApplyPending+1)
			pending = append(pending, r9LegacyTask(size, size, size))
			for v := 2; v <= maxCoreApplyPending+1; v++ {
				pending = append(pending, coreApplyTask{Version: uint64(v), Req: CoreApplyRequest{IdentityChanged: true}})
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				state := coreApplyState{Version: maxCoreApplyPending + 1, Pending: pending}
				compactPendingLocked(&state, maxCoreApplyPending+1)
				if len(state.Pending) != 1 {
					b.Fatalf("compacted pending=%d", len(state.Pending))
				}
			}
		})
	}
}
