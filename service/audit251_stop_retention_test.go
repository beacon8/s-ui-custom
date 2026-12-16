package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core/identity"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/gorm"
)

func TestAudit251StopRetryRequiresOriginalRootAndGeneration(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		for _, variant := range []string{"normal", "stale_generation", "changed_target"} {
			t.Run(variant, func(t *testing.T) {
				DatabaseSwitchFence.ResetForTest()
				t.Cleanup(DatabaseSwitchFence.ResetForTest)
				t.Setenv("SUI_DB_FOLDER", t.TempDir())
				db := manualResetSimpleDB(t)
				legacyResetTestTracker(t)
				audit248ClearUnwritten(t)
				oldBlock := trafficCycleStopBlock.Load()
				t.Cleanup(func() { trafficCycleStopBlock.Store(oldBlock) })
				binding := currentResetStatsScheduler.Load()
				if binding == nil || !currentResetStatsScheduler.CompareAndSwap(binding, nil) {
					t.Fatal("expected frozen scheduler binding")
				}
				drains := 0
				afterStatsDrainHook = func() { drains++ }
				path := filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir)
				if err := os.WriteFile(path, []byte("fixture unavailable directory"), 0o600); err != nil {
					t.Fatal(err)
				}
				badID := uint64(math.MaxInt64) + 1
				if uint64(uint(badID)) != badID {
					t.Skip("fixture requires a 64-bit unsigned in-memory ID")
				}
				client, server := finalLoopbackPair(t)
				meta := finalTCPMetadata()
				meta.User = "audit251-invalid"
				meta.Destination = M.ParseSocksaddr(fmt.Sprintf("127.0.0.1:%d", iv306aStartEcho(t)))
				principal := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: badID, Name: meta.User})
				closed := make(chan error, 1)
				corePtr.GetInstance().Router().RouteConnectionEx(principal, server, meta, func(err error) { closed <- err })
				_ = client.SetDeadline(time.Now().Add(time.Second))
				if _, err := io.WriteString(client, "a1\n"); err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadFull(client, make([]byte, 4)); err != nil {
					t.Fatal(err)
				}
				if err := client.Close(); err != nil {
					t.Fatal(err)
				}
				if _, err := cycleAwait(closed, time.Second, "both directions of synthetic TCP drained"); err != nil {
					t.Fatal(err)
				}
				stop := NewDefaultTrafficStop(db, binding.generation, true, 60)
				oldCtx, cancel := context.WithTimeout(context.Background(), time.Second)
				retry, err := stop.StopCore(oldCtx, &ConfigService{}, corePtr)
				cancel()
				if !retry || !errors.Is(err, errLegacyStatsRetentionUnconfirmed) || drains != 1 {
					t.Fatalf("first stop did not leave one write to retry: retry=%t err=%v drains=%d", retry, err, drains)
				}
				stillBroken, cancelBroken := context.WithTimeout(context.Background(), time.Second)
				retry, err = stop.StopCore(stillBroken, &ConfigService{}, corePtr)
				cancelBroken()
				if !retry || !errors.Is(err, errLegacyStatsRetentionUnconfirmed) || drains != 1 {
					t.Fatalf("second failed write drained again: retry=%t err=%v drains=%d", retry, err, drains)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				otherPool, err := gorm.Open(db.Dialector, &gorm.Config{})
				if err != nil {
					t.Fatal(err)
				}
				originalSQL, err := db.DB()
				if err != nil {
					t.Fatal(err)
				}
				otherSQL, err := otherPool.DB()
				if err != nil || otherSQL == originalSQL {
					t.Fatalf("fixture did not open an independent SQL pool: %v", err)
				}
				t.Cleanup(func() { _ = otherSQL.Close() })
				for _, other := range []*gorm.DB{db.Session(&gorm.Session{NewDB: true}), otherPool} {
					if err := retryRejectedLegacyStats(other, ctx); !errors.Is(err, errLegacyStatsRetentionUnconfirmed) || !strings.Contains(err.Error(), "different database handle") {
						t.Fatalf("independent root/session accepted: %v", err)
					}
				}
				if err := retryRejectedLegacyStats(db, oldCtx); !errors.Is(err, context.Canceled) || !errors.Is(err, errLegacyStatsRetentionUnconfirmed) {
					t.Fatalf("canceled context was ignored: %v", err)
				}
				if variant == "stale_generation" {
					if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
						t.Fatal(reason)
					}
					DatabaseSwitchFence.InvalidateGeneration()
					DatabaseSwitchFence.EndSwitch()
					if err := retryRejectedLegacyStats(db, ctx); !errors.Is(err, errLegacyStatsRetentionUnconfirmed) || !strings.Contains(err.Error(), "generation") {
						t.Fatalf("same handle with different generation accepted: %v", err)
					}
				} else if variant == "changed_target" {
					statsMu.Lock()
					unwrittenRejectedLegacyStats.record.Target += "-changed"
					statsMu.Unlock()
					if err := retryRejectedLegacyStats(db, ctx); !errors.Is(err, errLegacyStatsRetentionUnconfirmed) || !strings.Contains(err.Error(), "target changed") {
						t.Fatalf("same handle and generation with different identity accepted: %v", err)
					}
				} else {
					if retry, err := stop.StopCore(ctx, &ConfigService{}, corePtr); retry || err != nil || drains != 2 {
						t.Fatalf("fresh context retry: retry=%t err=%v drains=%d", retry, err, drains)
					}
					files := audit248RecordPaths(t, path)
					if len(files) != 1 {
						t.Fatalf("durable files: %v", files)
					}
					record, err := readRejectedLegacyStats(files[0])
					if err != nil || record.Generation != binding.generation || len(record.Sample.Users) != 1 || record.Sample.Users[0].ClientID != badID || record.Sample.Users[0].Down != 4 {
						t.Fatalf("wrong durable binding or sample: %+v %v", record, err)
					}
				}
				if variant != "normal" && (len(audit248RecordPaths(t, path)) != 0 || drains != 1) {
					t.Fatal("rejected retry persisted or consumed traffic")
				}
				t.Logf("backend=%s variant=%s drains=%d", db.Dialector.Name(), variant, drains)
			})
		}
	})
}
