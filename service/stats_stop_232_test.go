package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/gorm"
)

func TestDefaultTrafficStop232(t *testing.T) {
	for _, scenario := range []string{"wait_and_rollback", "confirmed_commit_outer_error", "unknown_commit", "generation_changed", "unconfirmed_stop", "explicit_binding", "unproved_packet"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("SUI_DB_TYPE", "sqlite")
			t.Setenv("SUI_DB_DSN", "")
			DatabaseSwitchFence.ResetForTest()
			t.Cleanup(DatabaseSwitchFence.ResetForTest)
			db := manualResetSimpleDB(t)
			row := createClient(t, db, &model.Client{Name: "tail-232", Enable: true})
			if err := db.Create(&model.ClientUsage{ClientId: row.Id}).Error; err != nil {
				t.Fatal(err)
			}
			oldBlock, oldHook := trafficCycleStopBlock.Load(), trafficCycleStopCoreCallHook
			t.Cleanup(func() {
				trafficCycleStopBlock.Store(oldBlock)
				trafficCycleStopCoreCallHook = oldHook
			})
			tracker := legacyResetTestTracker(t)
			binding := currentResetStatsScheduler.Load()
			if binding == nil || !binding.legacy || !currentResetStatsScheduler.CompareAndSwap(binding, nil) {
				t.Fatal("expected to retire the default fixture scheduler binding")
			}
			cfg, appCore := &ConfigService{}, corePtr
			appCore.SetClientIdentities(map[string]uint64{row.Name: uint64(row.Id)})
			generation := binding.generation
			stop := NewDefaultTrafficStop(db, generation, true, 1)
			attempt := func(timeout time.Duration) (bool, error) {
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()
				return stop.StopCore(ctx, cfg, appCore)
			}
			samples := 0
			afterStatsDrainHook = func() { samples++ }
			commits := 0
			statsCommit = func(tx *gorm.DB) error {
				commits++
				return tx.Commit().Error
			}
			if scenario == "explicit_binding" {
				defer BindResetStatsScheduler(db, generation, false, true, 1)()
				if retry, err := attempt(time.Second); retry || !errors.Is(err, ErrTrafficCycleLifecycleUnproven) || !appCore.IsRunning() || samples != 0 {
					t.Fatalf("legacy stop took over explicit scheduler: retry=%t err=%v samples=%d", retry, err, samples)
				}
				t.Log("TAIL232_EXPLICIT_BLOCK running=true sampled=0")
				return
			}

			if scenario == "unproved_packet" {
				raw, err := net.ListenPacket("udp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = raw.Close() })
				packet := tracker.RoutedPacketConnection(finalStandaloneCtx(), bufio.NewPacketConn(raw), finalUDPMetadata(), nil, nil)
				if err := packet.Close(); err != nil {
					t.Fatal(err)
				}
				if retry, err := attempt(time.Second); retry || !errors.Is(err, core.ErrTrafficDrainPacketUnsupported) || samples != 0 || appCore.IsRunning() {
					t.Fatalf("unproved packet stop: retry=%t err=%v samples=%d", retry, err, samples)
				}
				tail232RequireCoreBlocked(t, cfg)
				t.Log("TAIL232_PACKET unsupported=true sampled=0 restart_blocked=true")
				return
			}

			if scenario == "generation_changed" {
				if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
					t.Fatalf("simulated switch admission: %s", reason)
				}
				retry, err := attempt(time.Second)
				DatabaseSwitchFence.EndSwitch()
				if !retry || err == nil || !appCore.IsRunning() || samples != 0 {
					t.Fatalf("exclusive fence denial retry=%t err=%v running=%t samples=%d", retry, err, appCore.IsRunning(), samples)
				}
			}

			client, server := finalLoopbackPair(t)
			barrier := newFinalBarrierConn(bufio.NewExtendedConn(server))
			t.Cleanup(barrier.release)
			meta := finalTCPMetadata()
			meta.User = row.Name
			meta.Destination = M.ParseSocksaddr(fmt.Sprintf("127.0.0.1:%d", iv306aStartEcho(t)))
			principal := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(row.Id), Name: row.Name})
			principal = core.WithTrafficOrigin(principal, core.TrafficOriginPanel, uint64(row.Id))
			closed := make(chan error, 1)
			appCore.GetInstance().Router().RouteConnectionEx(principal, barrier, meta, func(err error) { closed <- err })
			_ = client.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err := io.WriteString(client, "a1\n"); err != nil {
				t.Fatal(err)
			}
			reply := make([]byte, 4)
			if _, err := io.ReadFull(client, reply); err != nil || string(reply) != "a1!\n" {
				t.Fatalf("delivered reply %q: %v", reply, err)
			}
			if _, err := cycleAwait(barrier.hit, time.Second, "write held below counter"); err != nil {
				t.Fatal(err)
			}
			cycleWaitTrackerUserBytes(t, tracker, row.Name, 3, 0)

			if scenario == "unconfirmed_stop" {
				lostStop := errors.New("test lost stop confirmation")
				trafficCycleStopCoreCallHook = func() error {
					if err := cfg.stopCoreLocked(); err != nil {
						return err
					}
					return lostStop
				}
				if retry, err := attempt(time.Second); retry || !errors.Is(err, lostStop) || samples != 0 {
					t.Fatalf("unconfirmed stop: retry=%t err=%v samples=%d", retry, err, samples)
				}
				barrier.release()
				if _, err := cycleAwait(closed, 2*time.Second, "unconfirmed-stop copy cleanup"); err != nil {
					t.Fatal(err)
				}
				if retry, err := attempt(time.Second); retry || !errors.Is(err, ErrTrafficCycleLifecycleUnproven) || samples != 0 {
					t.Fatalf("unconfirmed stop retry: retry=%t err=%v samples=%d", retry, err, samples)
				}
				tail232RequireCoreBlocked(t, cfg)
				t.Log("TAIL232_UNCONFIRMED_STOP samples=0 restart_blocked=true")
				return
			}

			retry, err := attempt(150 * time.Millisecond)
			status := tracker.TrafficDrainStatus()
			if !retry || !errors.Is(err, context.DeadlineExceeded) || !status.Sealed || status.InFlightTCP != 1 || appCore.GetInstance() != nil || samples != 0 || commits != 0 {
				t.Fatalf("held stop retry=%t err=%v drain=%+v samples=%d commits=%d", retry, err, status, samples, commits)
			}
			cycleRequireUsage(t, db, row.Id, 0, 0, "deferred final save")
			tail232RequireCoreBlocked(t, cfg)
			unlock, ce := beginDefaultTrafficReset(db)
			if unlock != nil {
				unlock()
			}
			if ce == nil || ce.Code != "DB_BUSY" {
				t.Fatalf("reset during pending stop: %+v", ce)
			}
			barrier.release()
			if _, err := cycleAwait(closed, 2*time.Second, "both copy directions finished"); err != nil {
				t.Fatal(err)
			}
			cycleWaitTrackerUserBytes(t, tracker, row.Name, 3, 4)
			t.Log("TAIL232_LATE delivered=3/4 timeout_unsampled=true detached=true release_completed=true")

			switch scenario {
			case "generation_changed":
				// Advance only the fence epoch, under its exclusive slot. The
				// database handle and file remain the same.
				if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
					t.Fatalf("simulated generation advance: %s", reason)
				}
				DatabaseSwitchFence.InvalidateGeneration()
				DatabaseSwitchFence.EndSwitch()
				if retry, err := attempt(time.Second); retry || err == nil || samples != 0 {
					t.Fatalf("stale stop: retry=%t err=%v samples=%d", retry, err, samples)
				}
				tail232RequireCoreBlocked(t, cfg)
				t.Log("TAIL232_STALE exclusive_busy_retryable=true same_handle_new_generation_rejected=true samples=0 restart_blocked=true")
			case "confirmed_commit_outer_error":
				outer := errors.New("test error after confirmed commit")
				statsCommit = func(tx *gorm.DB) error {
					commits++
					if err := tx.Commit().Error; err != nil {
						return err
					}
					return outer
				}
				if retry, err := attempt(time.Second); !retry || !errors.Is(err, outer) || samples != 1 {
					t.Fatalf("confirmed commit outer error: retry=%t err=%v samples=%d", retry, err, samples)
				}
				cycleRequireUsage(t, db, row.Id, 3, 4, "confirmed commit despite outer error")
				if retry, err := attempt(time.Second); retry || err != nil || commits != 1 {
					t.Fatalf("confirmed commit recovery: retry=%t err=%v commits=%d", retry, err, commits)
				}
				cycleRequireUsage(t, db, row.Id, 3, 4, "no duplicate after confirmed commit")
				t.Log("TAIL232_CONFIRMED_OUTER_ERROR commits=1 replay_added_zero=true")
			case "unknown_commit":
				lost := errors.New("test lost commit receipt")
				statsCommit = func(tx *gorm.DB) error {
					commits++
					receipt := tx.Statement.ConnPool.(*statsCommitReceipt)
					receipt.TxCommitter = statsLostDriverACK{TxCommitter: receipt.TxCommitter, lost: lost}
					return tx.Commit().Error
				}
				for range 2 {
					if retry, err := attempt(time.Second); retry || !errors.Is(err, errStatsCommitUnknown) || samples != 1 || commits != 1 {
						t.Fatalf("unknown outcome retry=%t err=%v samples=%d commits=%d", retry, err, samples, commits)
					}
				}
				cycleRequireUsage(t, db, row.Id, 3, 4, "committed despite lost receipt")
				tail232RequireCoreBlocked(t, cfg)
				t.Log("TAIL232_UNKNOWN commits=1 samples=1 replay_blocked=true restart_blocked=true")
			case "wait_and_rollback":
				rollback := errors.New("test pre-commit failure")
				statsCommit = func(*gorm.DB) error { return rollback }
				if retry, err := attempt(time.Second); !retry || !errors.Is(err, rollback) || samples != 1 {
					t.Fatalf("known rollback: retry=%t err=%v samples=%d", retry, err, samples)
				}
				cycleRequireUsage(t, db, row.Id, 0, 0, "confirmed rollback")
				tail232RequireCoreBlocked(t, cfg)
				statsCommit = func(tx *gorm.DB) error {
					commits++
					return tx.Commit().Error
				}
				for range 2 {
					if retry, err := attempt(time.Second); retry || err != nil {
						t.Fatalf("retry=%t err=%v", retry, err)
					}
				}
				cycleRequireUsage(t, db, row.Id, 3, 4, "one final commit")
				var history int64
				if err := db.Model(&model.Stats{}).Where("resource = ? AND tag = ?", "user", row.Name).Select("SUM(traffic)").Scan(&history).Error; err != nil || history != 7 || samples != 2 || commits != 1 {
					t.Fatalf("history=%d err=%v samples=%d commits=%d", history, err, samples, commits)
				}
				if trafficCycleStartBlockedError() != nil {
					t.Fatal("confirmed settlement did not clear the stop blocker")
				}
				t.Log("TAIL232_ROLLBACK usage=3/4 history=7 committed_once=true repeated_stop_noop=true")
			}
		})
	}
}

func tail232RequireCoreBlocked(t *testing.T, cfg *ConfigService) {
	t.Helper()
	if err := cfg.StartCore(); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
		t.Fatalf("core start with unresolved legacy tail: %v", err)
	}
}
