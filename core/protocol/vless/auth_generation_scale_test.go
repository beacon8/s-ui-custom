package vless

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"

	"github.com/gofrs/uuid/v5"
	"github.com/sagernet/sing-box/option"
)

func authScaleUUID(index int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", index+1)
}

func authScaleRotatedUUID(index int) string {
	return fmt.Sprintf("ffffffff-ffff-4fff-8fff-%012d", index+1)
}

func snapshotTokens(snapshot *authSnapshot, uids [][16]byte) []*identity.AuthGeneration {
	tokens := make([]*identity.AuthGeneration, len(uids))
	for i, uid := range uids {
		tokens[i] = snapshot.byUUID[uid].principal.AuthGeneration()
	}
	return tokens
}

func measureAuthUpdate(s *service, users []option.VLESSUser) (uint64, time.Duration, error) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	err := s.UpdateUsers(users)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, elapsed, err
}

func measureAuthRetire(s *service) (uint64, time.Duration, []*identity.AuthGeneration) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	retired := s.retireInvalidGenerations()
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, elapsed, retired
}

// TestAuthGenerationScaleMicro exercises synthetic in-memory auth tables at
// 1k/50k/100k users: reissue (no token roll), single-user credential rotation
// (only that token replaced/retired), and revoke (only pending stale token).
// It creates no network connections or external state. Run with
// SUI_RUN_SCALE_MICRO=1.
func TestAuthGenerationScaleMicro(t *testing.T) {
	if os.Getenv("SUI_RUN_SCALE_MICRO") != "1" {
		t.Skip("set SUI_RUN_SCALE_MICRO=1 to run synthetic auth-table scale micro")
	}
	for _, size := range []int{1000, 50000, 100000} {
		size := size
		t.Run(fmt.Sprintf("n_%d", size), func(t *testing.T) {
			users := make([]option.VLESSUser, size)
			uids := make([][16]byte, size)
			identities := make(map[string]uint64, size)
			for i := 0; i < size; i++ {
				name := fmt.Sprintf("scale-user-%d", i)
				raw := authScaleUUID(i)
				parsed, err := uuid.FromString(raw)
				if err != nil {
					t.Fatalf("parse %s: %v", raw, err)
				}
				uids[i] = parsed
				users[i] = option.VLESSUser{Name: name, UUID: raw}
				identities[name] = uint64(i + 1)
			}
			registry := identity.NewRegistry()
			registry.Replace(identities)
			s := newService(nil, nil, fmt.Sprintf("vless-scale-%d", size), registry)
			runtime.GC()
			baseAlloc, baseElapsed, err := measureAuthUpdate(s, users)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("size=%d case=initial_build alloc_bytes=%d elapsed=%s tokens=%d", size, baseAlloc, baseElapsed, size)

			// Reissue the exact same table: every token must stay identical and
			// nothing may enter pending stale / retire.
			oldSnapshot := s.snapshot.Load()
			oldTokens := snapshotTokens(oldSnapshot, uids)
			oldSnapshot = nil
			runtime.GC()
			reissueAlloc, reissueElapsed, err := measureAuthUpdate(s, users)
			if err != nil {
				t.Fatal(err)
			}
			reissueSnap := s.snapshot.Load()
			unchangedReissue := 0
			for i, uid := range uids {
				if reissueSnap.byUUID[uid].principal.AuthGeneration() == oldTokens[i] {
					unchangedReissue++
				}
			}
			if unchangedReissue != size {
				t.Fatalf("size=%d reissue unchanged tokens=%d, want %d", size, unchangedReissue, size)
			}
			if len(s.pendingStale) != 0 {
				t.Fatalf("size=%d reissue pendingStale=%d, want 0", size, len(s.pendingStale))
			}
			reissueRetireAlloc, reissueRetireElapsed, reissueRetired := measureAuthRetire(s)
			if len(reissueRetired) != 0 {
				t.Fatalf("size=%d reissue retired=%d, want 0", size, len(reissueRetired))
			}
			t.Logf("size=%d case=reissue alloc_bytes=%d elapsed=%s unchanged_tokens=%d/%d stale_retired=0 retire_alloc_bytes=%d retire_elapsed=%s",
				size, reissueAlloc, reissueElapsed, unchangedReissue, size, reissueRetireAlloc, reissueRetireElapsed)
			reissueSnap = nil

			// Rotate one user's credential (same user/ID/name, new UUID): only
			// that old token becomes stale/retired; all other tokens stay intact.
			idx := size / 2
			rotated := append([]option.VLESSUser(nil), users...)
			rotatedRaw := authScaleRotatedUUID(idx)
			rotated[idx].UUID = rotatedRaw
			rotatedUID, err := uuid.FromString(rotatedRaw)
			if err != nil {
				t.Fatal(err)
			}
			runtime.GC()
			rotateAlloc, rotateElapsed, err := measureAuthUpdate(s, rotated)
			if err != nil {
				t.Fatal(err)
			}
			rotateSnap := s.snapshot.Load()
			unchangedRotate := 0
			for i, uid := range uids {
				if i == idx {
					continue
				}
				if rotateSnap.byUUID[uid].principal.AuthGeneration() == oldTokens[i] {
					unchangedRotate++
				}
			}
			if unchangedRotate != size-1 {
				t.Fatalf("size=%d rotate unchanged tokens=%d, want %d", size, unchangedRotate, size-1)
			}
			rotatedRec, ok := rotateSnap.byUUID[rotatedUID]
			if !ok {
				t.Fatalf("size=%d rotated UUID missing from snapshot", size)
			}
			rotatedToken := rotatedRec.principal.AuthGeneration()
			if rotatedToken == nil || rotatedToken == oldTokens[idx] || rotatedToken.Retired() {
				t.Fatalf("size=%d rotated token invalid/reused", size)
			}
			if len(s.pendingStale) != 1 {
				t.Fatalf("size=%d rotate pendingStale=%d, want 1", size, len(s.pendingStale))
			}
			revokeAlloc, revokeElapsed, retired := measureAuthRetire(s)
			if len(retired) != 1 || retired[0] != oldTokens[idx] || !retired[0].Retired() {
				t.Fatalf("size=%d rotate retired=%v, want exactly old token", size, retired)
			}
			if rotatedToken.Retired() {
				t.Fatalf("size=%d current rotated token retired", size)
			}
			if len(s.pendingStale) != 0 {
				t.Fatalf("size=%d pendingStale after retire=%d", size, len(s.pendingStale))
			}
			t.Logf("size=%d case=rotate_one alloc_bytes=%d elapsed=%s unchanged_tokens=%d/%d stale_retired=1 retire_alloc_bytes=%d retire_elapsed=%s",
				size, rotateAlloc, rotateElapsed, unchangedRotate, size, revokeAlloc, revokeElapsed)
			rotateSnap = nil
		})
	}
}
