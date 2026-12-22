package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func cyclePreserveOnlineProjection(t *testing.T) func() {
	t.Helper()
	statsMu.Lock()
	prev := &onlines{
		Inbound:  append([]string(nil), onlineResources.Inbound...),
		User:     append([]string(nil), onlineResources.User...),
		Outbound: append([]string(nil), onlineResources.Outbound...),
	}
	statsMu.Unlock()
	return func() { publishOnlineResources(prev) }
}

func cycleOnlineSnapshot() onlines {
	statsMu.Lock()
	defer statsMu.Unlock()
	return onlines{
		Inbound:  append([]string(nil), onlineResources.Inbound...),
		User:     append([]string(nil), onlineResources.User...),
		Outbound: append([]string(nil), onlineResources.Outbound...),
	}
}

func cycleRequireOnlineTags(t *testing.T, label string, in, out, users []string) {
	t.Helper()
	got := cycleOnlineSnapshot()
	if !slices.Equal(got.Inbound, in) || !slices.Equal(got.Outbound, out) || !slices.Equal(got.User, users) {
		t.Fatalf("%s online projection = in:%v out:%v user:%v, want in:%v out:%v user:%v", label, got.Inbound, got.Outbound, got.User, in, out, users)
	}
}

func cycleWaitSession(t *testing.T, c *core.Core, user string, clientID uint64) core.SessionInfo {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if instance := c.GetInstance(); instance != nil {
			for _, session := range instance.SessionTracker().Sessions() {
				if session.User == user && session.ClientID == clientID {
					return session
				}
			}
		}
		if time.Now().After(deadline) {
			var seen []core.SessionInfo
			if instance := c.GetInstance(); instance != nil {
				seen = instance.SessionTracker().Sessions()
			}
			t.Fatalf("no live session user=%q clientID=%d (seen=%+v)", user, clientID, seen)
		}
		runtime.Gosched()
	}
}

func cycleWaitTrackerUserBytes(t *testing.T, tracker *core.SessionTracker, user string, up, down int64) {
	t.Helper()
	if err := cycleWaitTrackerUserBytesErr(tracker, user, up, down, 3*time.Second); err != nil {
		t.Fatal(err)
	}
}

func cycleWaitTrackerUserBytesErr(tracker *core.SessionTracker, user string, up, down int64, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		got := tracker.UserSpeedSnapshot([]string{user}).Users[user]
		if got.Up == up && got.Down == down {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("tracker bytes for %s = %d/%d, want confirmed %d/%d", user, got.Up, got.Down, up, down)
		}
		runtime.Gosched()
	}
}

func cycleAwait[T any](ch <-chan T, timeout time.Duration, what string) (T, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case value := <-ch:
		return value, nil
	case <-timer.C:
		var zero T
		return zero, fmt.Errorf("%s timed out after %s", what, timeout)
	}
}

func cycleAwaitSignal(ch <-chan struct{}, timeout time.Duration, what string) error {
	_, err := cycleAwait(ch, timeout, what)
	return err
}

func cycleTryLockMustFail(label string) error {
	if trafficAccountingResetMu.TryLock() {
		trafficAccountingResetMu.Unlock()
		return fmt.Errorf("%s: trafficAccountingResetMu.TryLock unexpectedly succeeded while holder active", label)
	}
	return nil
}

func cycleExchangeErr(conn *iv306aEchoConn, msg string) (int, int, error) {
	if conn == nil || conn.conn == nil || conn.r == nil {
		return 0, 0, errors.New("nil echo connection")
	}
	_ = conn.conn.SetDeadline(time.Now().Add(5 * time.Second))
	defer func() { _ = conn.conn.SetDeadline(time.Time{}) }()
	request := msg + "\n"
	if _, err := conn.conn.Write([]byte(request)); err != nil {
		return 0, 0, fmt.Errorf("echo write %q: %w", msg, err)
	}
	reply, err := conn.r.ReadString('\n')
	if err != nil {
		return 0, 0, fmt.Errorf("echo read %q: %w", msg, err)
	}
	if want := msg + "!\n"; reply != want {
		return 0, 0, fmt.Errorf("echo reply = %q, want %q", reply, want)
	}
	return len(request), len(reply), nil
}

type cycleRunOutcome struct {
	res TrafficAccountingCycleResult
	err error
}

const (
	cycleInterleaveHelperEnv         = "SUI_CYCLE_INTERLEAVE_HELPER"
	cycleInterleaveSubprocessTimeout = 45 * time.Second
)

func cycleJoinFirstError(first, next error) error {
	if next == nil {
		return first
	}
	if first == nil {
		return next
	}
	return errors.Join(first, next)
}

// cycleExecutorSet is the narrow barrier release/join helper shared by the
// reset-holds-boundary, cycle-holds-boundary and injected-failure scenarios.
// Cleanup releases the blocking barrier and truly joins every started executor
// without a timeout, so a hung executor blocks before outer defer/t.Cleanup
// fixture release; the isolated child process is killed by the parent's hard
// deadline. Expected injected errors are judged against the original expected
// sentinel, while unexpected executor errors are joined with the first error.
type cycleExecutorSet struct {
	release                      func()
	cycleDone                    <-chan cycleRunOutcome
	resetDone                    <-chan error
	cycleStarted, cycleCollected bool
	resetStarted, resetCollected bool
	expectedCycleErr             error
}

func (s *cycleExecutorSet) takeCycle() (cycleRunOutcome, error) {
	if !s.cycleStarted || s.cycleCollected {
		return cycleRunOutcome{}, errors.New("cycle executor not started or already collected")
	}
	out := <-s.cycleDone
	s.cycleCollected = true
	return out, nil
}

func (s *cycleExecutorSet) takeReset() (error, error) {
	if !s.resetStarted || s.resetCollected {
		return nil, errors.New("reset executor not started or already collected")
	}
	err := <-s.resetDone
	s.resetCollected = true
	return err, nil
}

func (s *cycleExecutorSet) cycleVerdict(out cycleRunOutcome) error {
	if out.err == nil || (s.expectedCycleErr != nil && errors.Is(out.err, s.expectedCycleErr)) {
		return nil
	}
	return fmt.Errorf("cycle executor: %w", out.err)
}

func (s *cycleExecutorSet) resetVerdict(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("reset executor: %w", err)
}

func (s *cycleExecutorSet) cleanup() error {
	s.release()
	var errs []error
	if s.cycleStarted && !s.cycleCollected {
		out := <-s.cycleDone
		s.cycleCollected = true
		if err := s.cycleVerdict(out); err != nil {
			errs = append(errs, err)
		}
	}
	if s.resetStarted && !s.resetCollected {
		err := <-s.resetDone
		s.resetCollected = true
		if err := s.resetVerdict(err); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *cycleExecutorSet) allJoined() bool {
	return (!s.cycleStarted || s.cycleCollected) && (!s.resetStarted || s.resetCollected)
}

func cycleRunHelperProcess(ctx context.Context, mode string) (string, error) {
	var output bytes.Buffer
	cmd := exec.CommandContext(ctx, os.Args[0],
		"-test.run=^TestTrafficAccountingCycleInterleaveHelper$", "-test.v", "-test.count=1")
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.Env = append(os.Environ(), cycleInterleaveHelperEnv+"="+mode)
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start cycle interleave helper %s: %w", mode, err)
	}
	waitErr := cmd.Wait()
	return output.String(), waitErr
}

func cycleExpectedBackendMarkerCount() int {
	if os.Getenv("SUI_TEST_PG_DSN") != "" {
		return 2
	}
	return 1
}

func runCycleIsolatedSubprocessTest(t *testing.T, mode string, timeout time.Duration, marker string, wantCount int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	output, waitErr := cycleRunHelperProcess(ctx, mode)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("cycle helper %s exceeded hard timeout %s and was killed: %v\n%s", mode, timeout, waitErr, output)
	}
	if waitErr != nil {
		t.Fatalf("cycle helper %s failed: %v\n%s", mode, waitErr, output)
	}
	if got := strings.Count(output, marker); got < wantCount {
		t.Fatalf("cycle helper %s real business marker %q count=%d, want >= %d\n%s", mode, marker, got, wantCount, output)
	}
	t.Logf("CYCLE_SUBPROCESS mode=%s hard_timeout=%s parent_context_wait_ok=true business_marker_count=%d output:\n%s",
		mode, timeout, strings.Count(output, marker), output)
}

// TestTrafficAccountingCycleInterleaveHelper is the child-process entry for the
// two fault-sensitive interleave scenarios. It runs both SQLite and PostgreSQL
// subtests in this isolated process and is skipped in normal package runs.
func TestTrafficAccountingCycleInterleaveHelper(t *testing.T) {
	mode := os.Getenv(cycleInterleaveHelperEnv)
	if mode == "" {
		t.Skip("subprocess helper")
	}
	switch mode {
	case "reset_interleave":
		runTrafficAccountingCycleResetInterleaveBothBackends(t)
	case "failure_recovery":
		runTrafficAccountingCycleInterleaveFailureCleanupThenSuccessBothBackends(t)
	case "final_wait_cancel_retry":
		runFinalIsolatedBothBackends(t, runFinalWaitCancelRetryScenario)
	case "final_reset_lock_cancel":
		runFinalIsolatedBothBackends(t, runFinalCancelWhileResetLockWaitScenario)
	case "final_opmu_wait_cancel":
		runFinalIsolatedBothBackends(t, runFinalCancelWhileOpMuWaitScenario)
	case "timeout_probe":
		<-make(chan struct{})
	default:
		t.Fatalf("unknown cycle interleave helper mode %q", mode)
	}
}

func TestTrafficAccountingCycleInterleaveHelperTimeoutIsolation(t *testing.T) {
	const timeout = 500 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	output, waitErr := cycleRunHelperProcess(ctx, "timeout_probe")
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("timeout probe child was not killed at %s: waitErr=%v ctxErr=%v\n%s", timeout, waitErr, ctx.Err(), output)
	}
	if waitErr == nil {
		t.Fatalf("timeout probe child unexpectedly exited successfully\n%s", output)
	}
	t.Logf("CYCLE_SUBPROCESS_TIMEOUT mode=timeout_probe hard_timeout=%s context_deadline=true killed=true wait_error=%v output_bytes=%d",
		timeout, waitErr, len(output))
}

func cycleRequireUsage(t *testing.T, db *gorm.DB, id uint, wantUp, wantDown int64, label string) model.ClientUsage {
	t.Helper()
	usage, err := database.LoadClientUsage(db, []uint{id})
	if err != nil {
		t.Fatalf("%s LoadClientUsage: %v", label, err)
	}
	row, ok := usage[id]
	if !ok {
		t.Fatalf("%s usage row missing for client %d", label, id)
	}
	if row.TotalUp != wantUp || row.TotalDown != wantDown {
		t.Fatalf("%s usage client %d = total %d/%d, want %d/%d", label, id, row.TotalUp, row.TotalDown, wantUp, wantDown)
	}
	return row
}

func cycleRequireClientHistory(t *testing.T, db *gorm.DB, clientID uint, wantUp, wantDown int64, label string) {
	t.Helper()
	var rows []struct {
		Direction bool
		Traffic   int64
	}
	tag := statsClientTag(uint64(clientID))
	if err := db.Raw(`SELECT direction, COALESCE(SUM(traffic),0) AS traffic FROM stats WHERE resource = ? AND tag = ? GROUP BY direction`, statsClientResource, tag).Scan(&rows).Error; err != nil {
		t.Fatalf("%s history query for client %d: %v", label, clientID, err)
	}
	var up, down int64
	for _, row := range rows {
		if row.Direction {
			up = row.Traffic
		} else {
			down = row.Traffic
		}
	}
	if up != wantUp || down != wantDown {
		t.Fatalf("%s client history for %d = %d/%d, want %d/%d", label, clientID, up, down, wantUp, wantDown)
	}
}

// cycleRequireHistory resolves the fixture's current stable id by name and
// checks the stable-id client history, never legacy name-keyed user rows.
func cycleRequireHistory(t *testing.T, db *gorm.DB, user string, wantUp, wantDown int64, label string) {
	t.Helper()
	var client model.Client
	if err := db.Where("name = ?", user).First(&client).Error; err != nil {
		t.Fatalf("%s history client lookup for %s: %v", label, user, err)
	}
	cycleRequireClientHistory(t, db, client.Id, wantUp, wantDown, label)
}

func cycleRequireNoLegacyUserHistory(t *testing.T, db *gorm.DB, label string, users ...string) {
	t.Helper()
	var count int64
	if err := db.Model(&model.Stats{}).Where("resource = ? AND tag IN ?", "user", users).Count(&count).Error; err != nil {
		t.Fatalf("%s legacy user history query: %v", label, err)
	}
	if count != 0 {
		t.Fatalf("%s wrote %d legacy name-keyed user history rows for %v", label, count, users)
	}
}

func cycleRequireCheckpoint(t *testing.T, db *gorm.DB, instance string, batchID uint64, digest string, label string) database.TrafficCheckpointState {
	t.Helper()
	cp, err := database.LoadTrafficCheckpoint(db, instance, false)
	if err != nil {
		t.Fatalf("%s LoadTrafficCheckpoint: %v", label, err)
	}
	if !cp.Exists || cp.LastBatchID != batchID || cp.LastDigest != digest || cp.Status != model.TrafficCheckpointActive {
		t.Fatalf("%s checkpoint = %+v, want active batch %d digest %s", label, cp, batchID, digest)
	}
	return cp
}

func cycleFindSettled(t *testing.T, results []TrafficAccountingSettlementResult, batchID uint64, digest string, wantAlready bool, label string) TrafficAccountingSettlementResult {
	t.Helper()
	for _, result := range results {
		if result.BatchID == batchID {
			if result.BatchDigest != digest || result.AlreadyCommitted != wantAlready || !result.RemovedEntry {
				t.Fatalf("%s settlement %d = %+v, want already=%v removed", label, batchID, result, wantAlready)
			}
			return result
		}
	}
	t.Fatalf("%s settlement for batch %d missing in %+v", label, batchID, results)
	return TrafficAccountingSettlementResult{}
}

func cycleRequireSettled(t *testing.T, results []TrafficAccountingSettlementResult, batchID uint64, digest string, wantAlready bool, label string) TrafficAccountingSettlementResult {
	t.Helper()
	result := cycleFindSettled(t, results, batchID, digest, wantAlready, label)
	if !result.ACKed {
		t.Fatalf("%s settlement %d = %+v, want ACKed", label, batchID, result)
	}
	return result
}

func cycleRequireNoPending(t *testing.T, acc *TrafficAccounting, tracker *core.SessionTracker, label string) {
	t.Helper()
	if count := spoolEntryCount(t, acc); count != 0 {
		t.Fatalf("%s spool entries = %d, want 0", label, count)
	}
	if tracker != nil {
		if pending, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatalf("%s tracker pending = %+v, want none", label, pending)
		}
	}
}

func cycleProductionFixture(t *testing.T, name, uuid string) (*gorm.DB, *model.Inbound, *core.Box, *core.SessionTracker, *iv306aEchoConn, int, int) {
	t.Helper()
	db, inbound, inboundPort := setupProductionApplyCore(t, nil)
	if count := v7b6ProductionTableCount(t, db); count != 22 {
		t.Fatalf("production InitDB tables = %d, want 22", count)
	}
	echoPort := iv306aStartEcho(t)
	row := saveVLESSClientNew(t, name, uuid, []uint{inbound.Id})
	box := corePtr.GetInstance()
	if box == nil || box.SessionTracker() == nil {
		t.Fatal("production Save did not publish a running Box/SessionTracker")
	}
	tracker := box.SessionTracker()
	if got := corePtr.ClientIdentities()[name]; got != uint64(row.Id) {
		t.Fatalf("production identity %s = %d, want %d", name, got, row.Id)
	}
	socksPort := iv306aStartClientCore(t, inboundPort, uuid)
	conn := iv306aOpenSocks(t, socksPort, echoPort)
	cycleWaitSession(t, corePtr, name, uint64(row.Id))
	return db, inbound, box, tracker, conn, inboundPort, echoPort
}

// TestTrafficAccountingCycleProductionVlessBothBackends drives the new cycle
// entry through production 05 Save identities, the formal 21-table schema, the
// same Box SessionTracker, and a real local VLESS asymmetric TCP loopback.
func TestTrafficAccountingCycleProductionVlessBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const (
			uuid    = "c6c6c6c6-06c1-406c-806c-06060606c101"
			oldName = "cycle-alice"
			newName = "cycle-alice-renamed"
		)
		db, inbound, box, tracker, conn, inboundPort, echoPort := cycleProductionFixture(t, oldName, uuid)
		row := model.Client{}
		if err := db.Where("name = ?", oldName).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		optsHistory := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		optsNoHistory := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}

		// Cycle 1: normal first cycle.
		if up, down := conn.exchange(t, "a1"); up != 3 || down != 4 {
			t.Fatalf("asymmetric echo = %d/%d, want 3/4", up, down)
		}
		cycleWaitTrackerUserBytes(t, tracker, oldName, 3, 4)
		cy1, err := acc.RunTrafficCycle(tracker, db, optsHistory)
		if err != nil {
			t.Fatalf("cycle1: %v", err)
		}
		if !cy1.Succeeded || !cy1.Sampled || !cy1.OnlineUpdated || !cy1.Sample.Persisted || cy1.Sample.ReusedExisting || cy1.Sample.AlreadyCommitted {
			t.Fatalf("cycle1 result = %+v", cy1)
		}
		if len(cy1.Settlements) != 1 {
			t.Fatalf("cycle1 settlements = %+v", cy1.Settlements)
		}
		if cy1.Settlements[0].HistoryRows == 0 || cy1.Settlements[0].Usage.AssignedUp != 3 || cy1.Settlements[0].Usage.AssignedDown != 4 || cy1.Settlements[0].Usage.ChangedClients != 1 {
			t.Fatalf("cycle1 settlement = %+v", cy1.Settlements[0])
		}
		cycleRequireSettled(t, cy1.Settlements, cy1.Sample.BatchID, cy1.Sample.Digest, false, "cycle1")
		cycleRequireUsage(t, db, row.Id, 3, 4, "cycle1")
		cycleRequireHistory(t, db, oldName, 3, 4, "cycle1")
		cycleRequireCheckpoint(t, db, cy1.Sample.Instance, cy1.Sample.BatchID, cy1.Sample.Digest, "cycle1")
		cycleRequireNoPending(t, acc, tracker, "cycle1")
		if !tracker.TrafficBatchMode() {
			t.Fatal("cycle1 did not switch Box tracker into batch mode")
		}
		if tracker.AckTrafficBatch(cy1.Sample.BatchID) {
			t.Fatal("cycle1 duplicate ACK succeeded")
		}
		cycleRequireOnlineTags(t, "cycle1", []string{inbound.Tag}, []string{"direct"}, []string{oldName})
		gotOnlines, err := (&StatsService{}).GetOnlines()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(gotOnlines.Inbound, inbound.Tag) || !slices.Contains(gotOnlines.User, oldName) {
			t.Fatalf("cycle1 GetOnlines = %+v, want inbound %q and user %q", gotOnlines, inbound.Tag, oldName)
		}

		// Cycle 2: second normal cycle adds only its new tail.
		conn.exchange(t, "a2")
		cycleWaitTrackerUserBytes(t, tracker, oldName, 6, 8)
		cy2, err := acc.RunTrafficCycle(tracker, db, optsHistory)
		if err != nil {
			t.Fatalf("cycle2: %v", err)
		}
		if !cy2.Succeeded || !cy2.Sampled || !cy2.OnlineUpdated || len(cy2.Settlements) != 1 || cy2.Sample.BatchID <= cy1.Sample.BatchID {
			t.Fatalf("cycle2 result = %+v", cy2)
		}
		cycleRequireSettled(t, cy2.Settlements, cy2.Sample.BatchID, cy2.Sample.Digest, false, "cycle2")
		cycleRequireUsage(t, db, row.Id, 6, 8, "cycle2")
		cycleRequireHistory(t, db, oldName, 6, 8, "cycle2")
		cycleRequireCheckpoint(t, db, cy2.Sample.Instance, cy2.Sample.BatchID, cy2.Sample.Digest, "cycle2")
		cycleRequireNoPending(t, acc, tracker, "cycle2")
		cycleRequireOnlineTags(t, "cycle2", []string{inbound.Tag}, []string{"direct"}, []string{oldName})
		if tracker.AckTrafficBatch(cy2.Sample.BatchID) {
			t.Fatal("cycle2 duplicate ACK succeeded")
		}

		// Cycle 3: successful retry with no new traffic takes one empty tail
		// cut, commits an empty checkpoint, does not re-count bytes, and clears
		// traffic-active labels while GetOnlines still merges live idle users.
		cy3, err := acc.RunTrafficCycle(tracker, db, optsHistory)
		if err != nil {
			t.Fatalf("cycle3 empty retry: %v", err)
		}
		if !cy3.Succeeded || !cy3.Sampled || !cy3.OnlineUpdated || len(cy3.Settlements) != 1 || cy3.Sample.BatchID <= cy2.Sample.BatchID {
			t.Fatalf("cycle3 result = %+v", cy3)
		}
		if cy3.Settlements[0].HistoryRows != 0 || cy3.Settlements[0].Usage.ChangedClients != 0 || cy3.Settlements[0].Usage.AssignedUp != 0 || cy3.Settlements[0].Usage.AssignedDown != 0 {
			t.Fatalf("cycle3 empty settlement = %+v", cy3.Settlements[0])
		}
		cycleRequireSettled(t, cy3.Settlements, cy3.Sample.BatchID, cy3.Sample.Digest, false, "cycle3")
		cycleRequireUsage(t, db, row.Id, 6, 8, "cycle3")
		cycleRequireHistory(t, db, oldName, 6, 8, "cycle3")
		cycleRequireCheckpoint(t, db, cy3.Sample.Instance, cy3.Sample.BatchID, cy3.Sample.Digest, "cycle3")
		cycleRequireNoPending(t, acc, tracker, "cycle3")
		cycleRequireOnlineTags(t, "cycle3 empty window", nil, nil, nil)
		gotOnlines, err = (&StatsService{}).GetOnlines()
		if err != nil {
			t.Fatal(err)
		}
		if len(gotOnlines.Inbound) != 0 || len(gotOnlines.Outbound) != 0 || !slices.Contains(gotOnlines.User, oldName) {
			t.Fatalf("cycle3 GetOnlines = %+v, want cleared traffic tags and live idle user %q", gotOnlines, oldName)
		}

		// Cycle 4: history disabled still settles usage and publishes tags.
		conn.exchange(t, "a3")
		cycleWaitTrackerUserBytes(t, tracker, oldName, 9, 12)
		cy4, err := acc.RunTrafficCycle(tracker, db, optsNoHistory)
		if err != nil {
			t.Fatalf("cycle4 history disabled: %v", err)
		}
		if !cy4.Succeeded || !cy4.Sampled || !cy4.OnlineUpdated || len(cy4.Settlements) != 1 || cy4.Settlements[0].EnableTraffic || cy4.Settlements[0].HistoryRows != 0 {
			t.Fatalf("cycle4 result = %+v", cy4)
		}
		cycleRequireUsage(t, db, row.Id, 9, 12, "cycle4 history disabled")
		cycleRequireHistory(t, db, oldName, 6, 8, "cycle4 history disabled")
		cycleRequireCheckpoint(t, db, cy4.Sample.Instance, cy4.Sample.BatchID, cy4.Sample.Digest, "cycle4")
		cycleRequireNoPending(t, acc, tracker, "cycle4")
		cycleRequireOnlineTags(t, "cycle4 history disabled", []string{inbound.Tag}, []string{"direct"}, []string{oldName})
		if tracker.AckTrafficBatch(cy4.Sample.BatchID) {
			t.Fatal("cycle4 duplicate ACK succeeded")
		}

		// Rename in place after a real pending batch was sampled; the cycle must
		// settle the old persisted batch to the same stable id, then sample and
		// settle the renamed tail to that same id, and publish online tags only
		// from the active tail.
		conn.exchange(t, "a4")
		cycleWaitTrackerUserBytes(t, tracker, oldName, 12, 16)
		oldSample, err := acc.Sample(tracker, db, optsHistory)
		if err != nil || !oldSample.Persisted || oldSample.ReusedExisting {
			t.Fatalf("sample old-name pending = %+v err=%v", oldSample, err)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("old-name pending batch not persisted as one spool entry")
		}
		pendingOld, ok := tracker.PendingTrafficBatch()
		if !ok || pendingOld.ID != oldSample.BatchID || pendingOld.Instance != oldSample.Instance {
			t.Fatalf("old-name pending = %+v ok=%v sample=%+v", pendingOld, ok, oldSample)
		}
		if err := saveClientEdit(t, row, func(payload map[string]any) {
			payload["name"] = newName
			payload["config"] = map[string]any{"vless": map[string]any{"name": newName, "uuid": row.UUID, "flow": ""}}
		}); err != nil {
			t.Fatalf("rename client in place: %v", err)
		}
		if corePtr.GetInstance() != box {
			t.Fatal("in-place rename replaced the running Box")
		}
		if got := corePtr.ClientIdentities()[newName]; got != uint64(row.Id) {
			t.Fatalf("renamed identity %s = %d, want %d", newName, got, row.Id)
		}
		if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.ID != pendingOld.ID || pending.Instance != pendingOld.Instance {
			t.Fatalf("rename changed pending batch: %+v ok=%v", pending, ok)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("rename changed persisted spool entry")
		}
		newSocks := iv306aStartClientCore(t, inboundPort, uuid)
		newConn := iv306aOpenSocks(t, newSocks, echoPort)
		newConn.exchange(t, "b1")
		cycleWaitSession(t, corePtr, newName, uint64(row.Id))
		cycleWaitTrackerUserBytes(t, tracker, newName, 15, 20)

		cy5, err := acc.RunTrafficCycle(tracker, db, optsHistory)
		if err != nil {
			t.Fatalf("cycle5 rename pending+tail: %v", err)
		}
		if !cy5.Succeeded || !cy5.Sampled || !cy5.OnlineUpdated || len(cy5.Settlements) != 2 || cy5.Sample.BatchID != oldSample.BatchID+1 {
			t.Fatalf("cycle5 result = %+v", cy5)
		}
		settledOld := cycleRequireSettled(t, cy5.Settlements, oldSample.BatchID, oldSample.Digest, false, "cycle5 old pending")
		settledNew := cycleRequireSettled(t, cy5.Settlements, cy5.Sample.BatchID, cy5.Sample.Digest, false, "cycle5 renamed tail")
		if settledOld.Usage.ChangedClients != 1 || settledOld.EnableTraffic != true || settledOld.HistoryRows == 0 {
			t.Fatalf("cycle5 old settlement = %+v", settledOld)
		}
		if settledNew.Usage.ChangedClients != 1 || settledNew.EnableTraffic != true || settledNew.HistoryRows == 0 {
			t.Fatalf("cycle5 renamed settlement = %+v", settledNew)
		}
		cycleRequireUsage(t, db, row.Id, 15, 20, "cycle5 rename")
		cycleRequireClientHistory(t, db, row.Id, 12, 16, "cycle5 renamed stable history")
		cycleRequireNoLegacyUserHistory(t, db, "cycle5 rename", oldName, newName)
		cycleRequireCheckpoint(t, db, cy5.Sample.Instance, cy5.Sample.BatchID, cy5.Sample.Digest, "cycle5")
		cycleRequireNoPending(t, acc, tracker, "cycle5")
		// Both batches belong to the same live tracker instance: the old
		// pending batch keeps its captured display label, the renamed tail adds
		// the new one, while billing still uses the same stable id.
		cycleRequireOnlineTags(t, "cycle5 rename active tracker", []string{inbound.Tag}, []string{"direct"}, []string{oldName, newName})
		gotOnlines, err = (&StatsService{}).GetOnlines()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(gotOnlines.User, newName) || !slices.Contains(gotOnlines.User, oldName) {
			t.Fatalf("cycle5 GetOnlines = %+v snapshot=%+v, want display labels old=%q new=%q", gotOnlines, cycleOnlineSnapshot(), oldName, newName)
		}
		if tracker.AckTrafficBatch(oldSample.BatchID) || tracker.AckTrafficBatch(cy5.Sample.BatchID) {
			t.Fatal("cycle5 duplicate ACK succeeded")
		}
		var finalClient model.Client
		if err := db.First(&finalClient, row.Id).Error; err != nil || finalClient.Id != row.Id || finalClient.Name != newName {
			t.Fatalf("final stable client = %+v err=%v, want id=%d name=%s", finalClient, err, row.Id, newName)
		}

		// Successful repeat after rename does not recount bytes and clears the
		// traffic-active labels again.
		cy6, err := acc.RunTrafficCycle(tracker, db, optsHistory)
		if err != nil {
			t.Fatalf("cycle6 post-success retry: %v", err)
		}
		if !cy6.Succeeded || !cy6.Sampled || !cy6.OnlineUpdated || len(cy6.Settlements) != 1 || cy6.Settlements[0].Usage.ChangedClients != 0 || cy6.Settlements[0].HistoryRows != 0 {
			t.Fatalf("cycle6 result = %+v", cy6)
		}
		cycleRequireUsage(t, db, row.Id, 15, 20, "cycle6 retry")
		cycleRequireClientHistory(t, db, row.Id, 12, 16, "cycle6 retry stable history")
		cycleRequireNoLegacyUserHistory(t, db, "cycle6 retry rename", oldName, newName)
		cycleRequireCheckpoint(t, db, cy6.Sample.Instance, cy6.Sample.BatchID, cy6.Sample.Digest, "cycle6")
		cycleRequireNoPending(t, acc, tracker, "cycle6")
		cycleRequireOnlineTags(t, "cycle6 empty retry", nil, nil, nil)
		t.Logf("CYCLE_PRODUCTION_SUMMARY old=%s new=%s usage=15/20 stable_history=12/16 batches=%d/%d/%d/%d/%d/%d",
			oldName, newName, cy1.Sample.BatchID, cy2.Sample.BatchID, cy3.Sample.BatchID, cy4.Sample.BatchID, cy5.Sample.BatchID, cy6.Sample.BatchID)
	})
}

// TestTrafficAccountingCyclePendingAAndNewBRecoveryBothBackends leaves a real
// sampled batch A pending in the spool via the after-apply rollback hook, adds
// new real traffic B before retry, and verifies the cycle settles A and then B
// exactly once.
func TestTrafficAccountingCyclePendingAAndNewBRecoveryBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "c6c6c6c6-06c1-406c-806c-06060606c102"
		const name = "cycle-pending-ab"
		db, inbound, _, tracker, conn, _, _ := cycleProductionFixture(t, name, uuid)
		var row model.Client
		if err := db.Where("name = ?", name).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}

		conn.exchange(t, "a1") // A = 3/4
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		sentinel := errors.New("injected pending-A after-apply failure")
		prevHook := trafficAccountingAfterApplyHook
		t.Cleanup(func() { trafficAccountingAfterApplyHook = prevHook })
		trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error { return sentinel }
		failed, failErr := acc.RunTrafficCycle(tracker, db, opts)
		trafficAccountingAfterApplyHook = prevHook
		if !errors.Is(failErr, sentinel) {
			t.Fatalf("cycle A failure err = %v, want injected sentinel", failErr)
		}
		if failed.Succeeded || failed.OnlineUpdated || !failed.Sampled || !failed.Sample.Persisted || !errors.Is(failErr, sentinel) {
			t.Fatalf("failed cycle result = %+v", failed)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatalf("failed cycle spool entries = %d, want 1", spoolEntryCount(t, acc))
		}
		pendingA, ok := tracker.PendingTrafficBatch()
		if !ok || pendingA.ID != failed.Sample.BatchID || pendingA.Instance != failed.Sample.Instance {
			t.Fatalf("pending A = %+v ok=%v sample=%+v", pendingA, ok, failed.Sample)
		}
		if up, down := iv306aBatchSum(pendingA, uint64(row.Id)); up != 3 || down != 4 {
			t.Fatalf("pending A bytes = %d/%d, want 3/4", up, down)
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "failed A")
		cycleRequireHistory(t, db, name, 0, 0, "failed A")
		cycleRequireOnlineTags(t, "failed A", nil, nil, nil)
		if cp, err := database.LoadTrafficCheckpoint(db, pendingA.Instance, false); err != nil || (cp.Exists && cp.LastBatchID != 0) {
			t.Fatalf("failed A checkpoint advanced = %+v err=%v", cp, err)
		}

		// B arrives before the retry; the cycle must settle pending A first,
		// then sample and settle only the new tail B.
		conn.exchange(t, "b1") // cumulative A+B = 6/8
		cycleWaitTrackerUserBytes(t, tracker, name, 6, 8)
		recovered, err := acc.RunTrafficCycle(tracker, db, opts)
		if err != nil {
			t.Fatalf("recovery cycle A+B: %v", err)
		}
		if !recovered.Succeeded || !recovered.Sampled || !recovered.OnlineUpdated || len(recovered.Settlements) != 2 {
			t.Fatalf("recovery result = %+v", recovered)
		}
		cycleRequireSettled(t, recovered.Settlements, pendingA.ID, trafficBatchDigest(pendingA), false, "recovery pending A")
		cycleRequireSettled(t, recovered.Settlements, recovered.Sample.BatchID, recovered.Sample.Digest, false, "recovery new B")
		if recovered.Sample.BatchID <= pendingA.ID {
			t.Fatalf("new B batch %d did not advance after A batch %d", recovered.Sample.BatchID, pendingA.ID)
		}
		cycleRequireUsage(t, db, row.Id, 6, 8, "recovery A+B")
		cycleRequireHistory(t, db, name, 6, 8, "recovery A+B")
		cycleRequireCheckpoint(t, db, recovered.Sample.Instance, recovered.Sample.BatchID, recovered.Sample.Digest, "recovery A+B")
		cycleRequireNoPending(t, acc, tracker, "recovery A+B")
		cycleRequireOnlineTags(t, "recovery active B tail", []string{inbound.Tag}, []string{"direct"}, []string{name})
		if tracker.AckTrafficBatch(pendingA.ID) || tracker.AckTrafficBatch(recovered.Sample.BatchID) {
			t.Fatal("recovery duplicate ACK succeeded")
		}
		t.Logf("CYCLE_PENDING_A_NEW_B err_preserved=true pending_a_settled=true new_b_settled=true usage=6/8 history=6/8 a_batch=%d b_batch=%d online_from_tail=true",
			pendingA.ID, recovered.Sample.BatchID)
	})
}

// TestTrafficAccountingCyclePostCommitACKLossBothBackends commits a real batch
// then fails the post-commit report/cleanup seam. Replay must prove the
// checkpoint, ACK without recounting, settle one empty tail (clearing traffic
// labels), and a further retry must remain idempotent.
func TestTrafficAccountingCyclePostCommitACKLossBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "c6c6c6c6-06c1-406c-806c-06060606c103"
		const name = "cycle-ack-loss"
		db, _, _, tracker, conn, _, _ := cycleProductionFixture(t, name, uuid)
		var row model.Client
		if err := db.Where("name = ?", name).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)

		sentinel := errors.New("injected post-commit report loss")
		prevHook := trafficAccountingAfterCommitHook
		t.Cleanup(func() { trafficAccountingAfterCommitHook = prevHook })
		trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error { return sentinel }
		first, firstErr := acc.RunTrafficCycle(tracker, db, opts)
		trafficAccountingAfterCommitHook = prevHook
		if !errors.Is(firstErr, sentinel) || !strings.Contains(firstErr.Error(), sentinel.Error()) {
			t.Fatalf("post-commit ACK-loss cycle err = %v, want injected sentinel", firstErr)
		}
		if first.Succeeded || first.OnlineUpdated || !first.Sampled || !first.Sample.Persisted {
			t.Fatalf("post-commit ACK-loss result = %+v", first)
		}
		// The transaction committed even though the cycle reported failure.
		cycleRequireUsage(t, db, row.Id, 3, 4, "post-commit loss committed")
		cycleRequireHistory(t, db, name, 3, 4, "post-commit loss committed")
		cycleRequireCheckpoint(t, db, first.Sample.Instance, first.Sample.BatchID, first.Sample.Digest, "post-commit loss committed")
		if spoolEntryCount(t, acc) != 1 {
			t.Fatalf("post-commit loss spool entries = %d, want 1", spoolEntryCount(t, acc))
		}
		pending, ok := tracker.PendingTrafficBatch()
		if !ok || pending.ID != first.Sample.BatchID {
			t.Fatalf("post-commit loss pending = %+v ok=%v", pending, ok)
		}
		cycleRequireOnlineTags(t, "failed post-commit cycle", nil, nil, nil)

		retry, err := acc.RunTrafficCycle(tracker, db, opts)
		if err != nil {
			t.Fatalf("post-commit loss retry: %v", err)
		}
		if !retry.Succeeded || !retry.Sampled || !retry.OnlineUpdated || len(retry.Settlements) != 2 || retry.Sample.BatchID <= first.Sample.BatchID {
			t.Fatalf("retry result = %+v", retry)
		}
		oldSettlement := cycleRequireSettled(t, retry.Settlements, first.Sample.BatchID, first.Sample.Digest, true, "ACK-lost replay")
		if oldSettlement.Usage.ChangedClients != 0 || oldSettlement.HistoryRows != 0 {
			t.Fatalf("ACK-lost replay re-applied accounting: %+v", oldSettlement)
		}
		cycleRequireSettled(t, retry.Settlements, retry.Sample.BatchID, retry.Sample.Digest, false, "post-replay empty tail")
		cycleRequireUsage(t, db, row.Id, 3, 4, "post-commit loss after retry")
		cycleRequireHistory(t, db, name, 3, 4, "post-commit loss after retry")
		cycleRequireCheckpoint(t, db, retry.Sample.Instance, retry.Sample.BatchID, retry.Sample.Digest, "post-commit loss after retry")
		cycleRequireNoPending(t, acc, tracker, "post-commit loss after retry")
		cycleRequireOnlineTags(t, "post-commit loss recovered active labels", []string{"apply-in"}, []string{"direct"}, []string{name})
		if tracker.AckTrafficBatch(first.Sample.BatchID) || tracker.AckTrafficBatch(retry.Sample.BatchID) {
			t.Fatal("post-commit loss duplicate ACK succeeded")
		}

		// A further successful retry must not recount anything.
		again, err := acc.RunTrafficCycle(tracker, db, opts)
		if err != nil {
			t.Fatalf("post-commit loss extra retry: %v", err)
		}
		if !again.Succeeded || !again.Sampled || !again.OnlineUpdated || len(again.Settlements) != 1 || again.Sample.BatchID <= retry.Sample.BatchID {
			t.Fatalf("extra retry result = %+v", again)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "post-commit loss extra retry")
		cycleRequireHistory(t, db, name, 3, 4, "post-commit loss extra retry")
		cycleRequireCheckpoint(t, db, again.Sample.Instance, again.Sample.BatchID, again.Sample.Digest, "post-commit loss extra retry")
		cycleRequireNoPending(t, acc, tracker, "post-commit loss extra retry")
		cycleRequireOnlineTags(t, "post-commit loss extra retry clears", nil, nil, nil)
		t.Logf("CYCLE_ACK_LOSS err_preserved=true commit_watermark=%d replay_batch=%d retry_tail=%d above_watermark=%d extra_retry=%d usage=3/4 history=3/4",
			first.Sample.BatchID, first.Sample.BatchID, retry.Sample.BatchID, retry.Sample.BatchID, again.Sample.BatchID)
	})
}

// TestTrafficAccountingCycleContextCancelBothBackends cancels the caller's DB
// context inside the settlement transaction before commit. The driver must
// abort/roll back via the passed context; retry with a live context settles
// exactly once.
func TestTrafficAccountingCycleContextCancelBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "c6c6c6c6-06c1-406c-806c-06060606c104"
		const name = "cycle-context-cancel"
		db, _, _, tracker, conn, _, _ := cycleProductionFixture(t, name, uuid)
		var row model.Client
		if err := db.Where("name = ?", name).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		dbCtx := db.WithContext(ctx)
		prevHook := trafficAccountingBeforeCommitHook
		t.Cleanup(func() { trafficAccountingBeforeCommitHook = prevHook })
		trafficAccountingBeforeCommitHook = func(tx *gorm.DB) error {
			cancel()
			return nil
		}
		canceled, err := acc.RunTrafficCycle(tracker, dbCtx, opts)
		trafficAccountingBeforeCommitHook = prevHook
		if err == nil || canceled.Succeeded || canceled.OnlineUpdated {
			t.Fatalf("context-canceled cycle = result:%+v err:%v, want explicit failure", canceled, err)
		}
		if !errors.Is(err, ErrTrafficCommitUncertain) {
			t.Fatalf("context-canceled cycle err = %v, want ErrTrafficCommitUncertain", err)
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "context cancel")
		cycleRequireHistory(t, db, name, 0, 0, "context cancel")
		cycleRequireOnlineTags(t, "context cancel", nil, nil, nil)
		if spoolEntryCount(t, acc) != 1 {
			t.Fatalf("context-cancel spool entries = %d, want 1", spoolEntryCount(t, acc))
		}
		pending, ok := tracker.PendingTrafficBatch()
		if !ok || pending.ID != canceled.Sample.BatchID {
			t.Fatalf("context-cancel pending = %+v ok=%v sample=%+v", pending, ok, canceled.Sample)
		}
		if cp, cpErr := database.LoadTrafficCheckpoint(db, pending.Instance, false); cpErr != nil || (cp.Exists && cp.LastBatchID != 0) {
			t.Fatalf("context-cancel advanced checkpoint = %+v err=%v", cp, cpErr)
		}
		canceledErr := err
		if !errors.Is(canceledErr, context.Canceled) {
			t.Fatalf("context-canceled cycle error lost context cancellation cause: %v", canceledErr)
		}

		retry, err := acc.RunTrafficCycle(tracker, db, opts)
		if err != nil {
			t.Fatalf("context-cancel retry: %v", err)
		}
		if !retry.Succeeded || !retry.Sampled || !retry.OnlineUpdated || len(retry.Settlements) != 2 || retry.Sample.BatchID <= canceled.Sample.BatchID {
			t.Fatalf("context-cancel retry result = %+v", retry)
		}
		cycleRequireSettled(t, retry.Settlements, canceled.Sample.BatchID, canceled.Sample.Digest, false, "context-cancel pending A retry")
		cycleRequireSettled(t, retry.Settlements, retry.Sample.BatchID, retry.Sample.Digest, false, "context-cancel empty tail retry")
		cycleRequireUsage(t, db, row.Id, 3, 4, "context-cancel retry")
		cycleRequireHistory(t, db, name, 3, 4, "context-cancel retry")
		cycleRequireCheckpoint(t, db, retry.Sample.Instance, retry.Sample.BatchID, retry.Sample.Digest, "context-cancel retry")
		cycleRequireNoPending(t, acc, tracker, "context-cancel retry")
		cycleRequireOnlineTags(t, "context-cancel recovered active labels", []string{"apply-in"}, []string{"direct"}, []string{name})
		t.Logf("CYCLE_CONTEXT_CANCEL original_err=%q commit_uncertain=true context_canceled_cause=true retry_batch=%d canceled_batch=%d usage=3/4", canceledErr, retry.Sample.BatchID, canceled.Sample.BatchID)
	})
}

// TestTrafficAccountingCycleResetInterleaveBothBackends runs the fault-sensitive
// boundary interleave scenario in an isolated test-binary child with a hard
// parent bound; the child executes both SQLite and PostgreSQL subtests.
func TestTrafficAccountingCycleResetInterleaveBothBackends(t *testing.T) {
	runCycleIsolatedSubprocessTest(t, "reset_interleave", cycleInterleaveSubprocessTimeout,
		"CYCLE_RESET_INTERLEAVE reset_holder_trylock_held=true", cycleExpectedBackendMarkerCount())
}

func runTrafficAccountingCycleResetInterleaveBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "c6c6c6c6-06c1-406c-806c-06060606c105"
		const name = "cycle-reset-interleave"
		db, inbound, _, tracker, conn, _, _ := cycleProductionFixture(t, name, uuid)
		var row model.Client
		if err := db.Where("name = ?", name).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		resetTx := func() error {
			return db.Transaction(func(tx *gorm.DB) error {
				return database.ResetClientUsage(tx, []uint{row.Id})
			})
		}

		// Direction 1: reset boundary holds the lock inside its callback.
		if up, down, err := cycleExchangeErr(conn, "a1"); err != nil || up != 3 || down != 4 {
			t.Fatalf("exchange a1 = %d/%d err=%v, want 3/4", up, down, err)
		}
		if err := cycleWaitTrackerUserBytesErr(tracker, name, 3, 4, 3*time.Second); err != nil {
			t.Fatal(err)
		}
		var firstCycle cycleRunOutcome
		scenarioErr := func() (retErr error) {
			resetEntered := make(chan struct{})
			releaseResetCh := make(chan struct{})
			var releaseResetOnce sync.Once
			releaseReset := func() { releaseResetOnce.Do(func() { close(releaseResetCh) }) }
			resetDone := make(chan error, 1)
			cycleCh := make(chan cycleRunOutcome, 1)
			exec := &cycleExecutorSet{release: releaseReset, cycleDone: cycleCh, resetDone: resetDone}
			defer func() {
				cleanupErr := exec.cleanup()
				if cleanupErr != nil {
					retErr = cycleJoinFirstError(retErr, cleanupErr)
				}
			}()

			exec.resetStarted = true
			go func() {
				resetDone <- acc.RunTrafficResetBoundary(tracker, db, opts, func() error {
					close(resetEntered)
					<-releaseResetCh
					return resetTx()
				})
			}()
			if err := cycleAwaitSignal(resetEntered, 10*time.Second, "reset callback entry"); err != nil {
				return err
			}
			if err := cycleTryLockMustFail("reset callback holds boundary"); err != nil {
				return err
			}

			cycleLaunched := make(chan struct{})
			exec.cycleStarted = true
			go func() {
				close(cycleLaunched)
				res, err := acc.RunTrafficCycle(tracker, db, opts)
				cycleCh <- cycleRunOutcome{res: res, err: err}
			}()
			if err := cycleAwaitSignal(cycleLaunched, 10*time.Second, "cycle competitor launch"); err != nil {
				return err
			}
			if err := cycleTryLockMustFail("cycle competitor launched while reset held boundary"); err != nil {
				return err
			}
			select {
			case out := <-cycleCh:
				exec.cycleCollected = true
				return fmt.Errorf("cycle completed while reset boundary held: res=%+v err=%v", out.res, out.err)
			default:
			}

			// B arrives after the reset tail cut while reset callback is blocked:
			// it must belong to the next cycle, which runs after reset completes.
			if up, down, err := cycleExchangeErr(conn, "b1"); err != nil || up != 3 || down != 4 {
				return fmt.Errorf("exchange b1 = %d/%d err=%w", up, down, err)
			}
			if err := cycleWaitTrackerUserBytesErr(tracker, name, 6, 8, 3*time.Second); err != nil {
				return err
			}
			releaseReset()
			resetVal, err := exec.takeReset()
			if err != nil {
				return err
			}
			if resetVal != nil {
				return fmt.Errorf("reset boundary: %w", resetVal)
			}
			out, err := exec.takeCycle()
			if err != nil {
				return err
			}
			if out.err != nil || !out.res.Succeeded || !out.res.Sampled || !out.res.OnlineUpdated {
				return fmt.Errorf("cycle after reset = %+v err=%v", out.res, out.err)
			}
			firstCycle = out
			return nil
		}()
		if scenarioErr != nil {
			t.Fatalf("reset-holds-boundary interleave: %v", scenarioErr)
		}
		cycleRequireSettled(t, firstCycle.res.Settlements, firstCycle.res.Sample.BatchID, firstCycle.res.Sample.Digest, false, "cycle after reset")
		usage := cycleRequireUsage(t, db, row.Id, 6, 8, "reset then cycle")
		if usage.BaseUp != 3 || usage.BaseDown != 4 || usage.Cycle != 1 || usage.TotalUp-usage.BaseUp != 3 || usage.TotalDown-usage.BaseDown != 4 {
			t.Fatalf("usage after reset then cycle = %+v, want total 6/8 base 3/4 cycle 1 current 3/4", usage)
		}
		cycleRequireHistory(t, db, name, 6, 8, "reset then cycle")
		cycleRequireCheckpoint(t, db, firstCycle.res.Sample.Instance, firstCycle.res.Sample.BatchID, firstCycle.res.Sample.Digest, "reset then cycle")
		cycleRequireNoPending(t, acc, tracker, "reset then cycle")
		cycleRequireOnlineTags(t, "reset then cycle", []string{inbound.Tag}, []string{"direct"}, []string{name})
		resetBatchID := firstCycle.res.Sample.BatchID

		// Direction 2: cycle holds the boundary inside its settlement hook.
		if up, down, err := cycleExchangeErr(conn, "c1"); err != nil || up != 3 || down != 4 {
			t.Fatalf("exchange c1 = %d/%d err=%v, want 3/4", up, down, err)
		}
		if err := cycleWaitTrackerUserBytesErr(tracker, name, 9, 12, 3*time.Second); err != nil {
			t.Fatal(err)
		}
		var secondCycle cycleRunOutcome
		scenarioErr2 := func() (retErr error) {
			cycleEntered := make(chan struct{})
			releaseCycleCh := make(chan struct{})
			var releaseCycleOnce sync.Once
			releaseCycle := func() { releaseCycleOnce.Do(func() { close(releaseCycleCh) }) }
			cycleCh := make(chan cycleRunOutcome, 1)
			resetDone := make(chan error, 1)
			resetCallback := make(chan struct{})
			exec := &cycleExecutorSet{release: releaseCycle, cycleDone: cycleCh, resetDone: resetDone}
			prevHook := trafficAccountingAfterApplyHook
			hookInstalled, hookRestored := false, false
			var hookOnce sync.Once
			restoreHook := func() {
				if !hookInstalled || hookRestored || !exec.allJoined() {
					return
				}
				trafficAccountingAfterApplyHook = prevHook
				hookRestored = true
			}
			defer func() {
				cleanupErr := exec.cleanup()
				restoreHook()
				if !hookRestored {
					cleanupErr = errors.Join(cleanupErr, errors.New("cycle hook not restored while executor active"))
				}
				if cleanupErr != nil {
					retErr = cycleJoinFirstError(retErr, cleanupErr)
				}
			}()

			hookInstalled = true
			trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error {
				hookOnce.Do(func() { close(cycleEntered) })
				<-releaseCycleCh
				return nil
			}
			exec.cycleStarted = true
			go func() {
				res, err := acc.RunTrafficCycle(tracker, db, opts)
				cycleCh <- cycleRunOutcome{res: res, err: err}
			}()
			if err := cycleAwaitSignal(cycleEntered, 10*time.Second, "cycle settlement hook entry"); err != nil {
				return err
			}
			if err := cycleTryLockMustFail("cycle settlement hook holds boundary"); err != nil {
				return err
			}

			resetLaunched := make(chan struct{})
			exec.resetStarted = true
			go func() {
				close(resetLaunched)
				resetDone <- acc.RunTrafficResetBoundary(tracker, db, opts, func() error {
					close(resetCallback)
					return resetTx()
				})
			}()
			if err := cycleAwaitSignal(resetLaunched, 10*time.Second, "reset competitor launch"); err != nil {
				return err
			}
			if err := cycleTryLockMustFail("reset competitor launched while cycle held boundary"); err != nil {
				return err
			}
			select {
			case errVal := <-resetDone:
				exec.resetCollected = true
				return fmt.Errorf("reset boundary completed while cycle held boundary: %v", errVal)
			case <-resetCallback:
				return errors.New("reset callback ran while cycle held boundary")
			default:
			}

			releaseCycle()
			out, err := exec.takeCycle()
			if err != nil {
				return err
			}
			if out.err != nil || !out.res.Succeeded || !out.res.Sampled || !out.res.OnlineUpdated {
				return fmt.Errorf("second cycle = %+v err=%v", out.res, out.err)
			}
			secondCycle = out
			resetVal, err := exec.takeReset()
			if err != nil {
				return err
			}
			if resetVal != nil {
				return fmt.Errorf("reset boundary waiting for cycle: %w", resetVal)
			}
			restoreHook()
			if !hookRestored {
				return errors.New("cycle hook was not restored after joining executors")
			}
			return nil
		}()
		if scenarioErr2 != nil {
			t.Fatalf("cycle-holds-boundary interleave: %v", scenarioErr2)
		}
		cycleRequireSettled(t, secondCycle.res.Settlements, secondCycle.res.Sample.BatchID, secondCycle.res.Sample.Digest, false, "cycle holding boundary")
		usage = cycleRequireUsage(t, db, row.Id, 9, 12, "cycle then reset")
		if usage.BaseUp != 9 || usage.BaseDown != 12 || usage.Cycle != 2 || usage.TotalUp-usage.BaseUp != 0 || usage.TotalDown-usage.BaseDown != 0 {
			t.Fatalf("usage after cycle then reset = %+v, want total=base=9/12 cycle 2 current 0", usage)
		}
		cycleRequireHistory(t, db, name, 9, 12, "cycle then reset")
		cp, err := database.LoadTrafficCheckpoint(db, secondCycle.res.Sample.Instance, false)
		if err != nil || !cp.Exists || cp.Status != model.TrafficCheckpointActive || cp.LastBatchID <= secondCycle.res.Sample.BatchID || cp.LastDigest == "" {
			t.Fatalf("checkpoint after cycle then reset = %+v err=%v, want empty reset-tail batch advancing beyond %d", cp, err, secondCycle.res.Sample.BatchID)
		}
		cycleRequireNoPending(t, acc, tracker, "cycle then reset")
		cycleRequireOnlineTags(t, "cycle active tail remains after reset", []string{inbound.Tag}, []string{"direct"}, []string{name})
		if tracker.AckTrafficBatch(resetBatchID) || tracker.AckTrafficBatch(secondCycle.res.Sample.BatchID) {
			t.Fatal("interleave duplicate ACK succeeded")
		}
		t.Logf("CYCLE_RESET_INTERLEAVE reset_holder_trylock_held=true cycle_holder_trylock_held=true competitor_launch_signaled=true usage=9/12 base=9/12 cycle=2 reset_batch=%d cycle_batch=%d empty_reset_tail_batch=%d",
			resetBatchID, secondCycle.res.Sample.BatchID, cp.LastBatchID)
	})
}

// TestTrafficAccountingCycleInterleaveFailureCleanupThenSuccessBothBackends
// runs the injected mid-flight failure/recovery scenario in an isolated
// test-binary child with a hard parent bound; the child executes both SQLite
// and PostgreSQL subtests.
func TestTrafficAccountingCycleInterleaveFailureCleanupThenSuccessBothBackends(t *testing.T) {
	runCycleIsolatedSubprocessTest(t, "failure_recovery", cycleInterleaveSubprocessTimeout,
		"CYCLE_INTERLEAVE_FAILURE_RECOVERY first_error_preserved=true", cycleExpectedBackendMarkerCount())
}

func runTrafficAccountingCycleInterleaveFailureCleanupThenSuccessBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "c6c6c6c6-06c1-406c-806c-06060606c10c"
		const name = "cycle-interleave-recovery"
		db, inbound, _, tracker, conn, _, _ := cycleProductionFixture(t, name, uuid)
		var row model.Client
		if err := db.Where("name = ?", name).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		resetTx := func() error {
			return db.Transaction(func(tx *gorm.DB) error {
				return database.ResetClientUsage(tx, []uint{row.Id})
			})
		}
		if up, down, err := cycleExchangeErr(conn, "a1"); err != nil || up != 3 || down != 4 {
			t.Fatalf("exchange a1 = %d/%d err=%v, want 3/4", up, down, err)
		}
		if err := cycleWaitTrackerUserBytesErr(tracker, name, 3, 4, 3*time.Second); err != nil {
			t.Fatal(err)
		}

		sentinel := errors.New("injected first-cycle settlement failure while reset waits")
		var failedCycle cycleRunOutcome
		scenarioErr := func() (retErr error) {
			cycleEntered := make(chan struct{})
			releaseCycleCh := make(chan struct{})
			var releaseCycleOnce sync.Once
			releaseCycle := func() { releaseCycleOnce.Do(func() { close(releaseCycleCh) }) }
			cycleCh := make(chan cycleRunOutcome, 1)
			resetDone := make(chan error, 1)
			resetCallback := make(chan struct{})
			exec := &cycleExecutorSet{
				release:          releaseCycle,
				cycleDone:        cycleCh,
				resetDone:        resetDone,
				expectedCycleErr: sentinel,
			}
			prevHook := trafficAccountingAfterApplyHook
			hookInstalled, hookRestored := false, false
			var hookMu sync.Mutex
			hookFired := false
			restoreHook := func() {
				if !hookInstalled || hookRestored || !exec.allJoined() {
					return
				}
				trafficAccountingAfterApplyHook = prevHook
				hookRestored = true
			}
			defer func() {
				cleanupErr := exec.cleanup()
				restoreHook()
				if !hookRestored {
					cleanupErr = errors.Join(cleanupErr, errors.New("cycle hook not restored while executor active"))
				}
				if cleanupErr != nil {
					retErr = cycleJoinFirstError(retErr, cleanupErr)
				}
			}()

			hookInstalled = true
			trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error {
				hookMu.Lock()
				first := !hookFired
				hookFired = true
				hookMu.Unlock()
				if !first {
					return nil
				}
				close(cycleEntered)
				<-releaseCycleCh
				return sentinel
			}
			exec.cycleStarted = true
			go func() {
				res, err := acc.RunTrafficCycle(tracker, db, opts)
				cycleCh <- cycleRunOutcome{res: res, err: err}
			}()
			if err := cycleAwaitSignal(cycleEntered, 10*time.Second, "failing cycle settlement hook entry"); err != nil {
				return err
			}
			if err := cycleTryLockMustFail("failing cycle settlement hook holds boundary"); err != nil {
				return err
			}

			resetLaunched := make(chan struct{})
			exec.resetStarted = true
			go func() {
				close(resetLaunched)
				resetDone <- acc.RunTrafficResetBoundary(tracker, db, opts, func() error {
					close(resetCallback)
					return resetTx()
				})
			}()
			if err := cycleAwaitSignal(resetLaunched, 10*time.Second, "reset competitor launch"); err != nil {
				return err
			}
			if err := cycleTryLockMustFail("reset competitor launched while failing cycle held boundary"); err != nil {
				return err
			}
			select {
			case errVal := <-resetDone:
				exec.resetCollected = true
				return fmt.Errorf("reset boundary completed while failing cycle held boundary: %v", errVal)
			case <-resetCallback:
				return errors.New("reset callback ran while failing cycle held boundary")
			default:
			}

			releaseCycle()
			out, err := exec.takeCycle()
			if err != nil {
				return err
			}
			failedCycle = out
			if !errors.Is(out.err, sentinel) || out.res.Succeeded || out.res.OnlineUpdated {
				return fmt.Errorf("failing cycle outcome = res:%+v err:%v, want preserved sentinel and failed result", out.res, out.err)
			}
			resetVal, err := exec.takeReset()
			if err != nil {
				return err
			}
			if resetVal != nil {
				return fmt.Errorf("reset recovery boundary: %w", resetVal)
			}
			restoreHook()
			if !hookRestored {
				return errors.New("cycle hook was not restored after joining both executors")
			}
			return nil
		}()
		if scenarioErr != nil {
			t.Fatalf("interleave failure cleanup: %v", scenarioErr)
		}

		usage := cycleRequireUsage(t, db, row.Id, 3, 4, "failure cleanup reset recovery")
		if usage.BaseUp != 3 || usage.BaseDown != 4 || usage.Cycle != 1 || usage.TotalUp-usage.BaseUp != 0 || usage.TotalDown-usage.BaseDown != 0 {
			t.Fatalf("usage after failure recovery = %+v, want total=base=3/4 cycle 1 current 0", usage)
		}
		cycleRequireHistory(t, db, name, 3, 4, "failure cleanup reset recovery")
		cp, err := database.LoadTrafficCheckpoint(db, failedCycle.res.Sample.Instance, false)
		if err != nil || !cp.Exists || cp.Status != model.TrafficCheckpointActive || cp.LastBatchID <= failedCycle.res.Sample.BatchID || cp.LastDigest == "" {
			t.Fatalf("checkpoint after failure cleanup = %+v err=%v, want reset empty tail beyond failed batch %d", cp, err, failedCycle.res.Sample.BatchID)
		}
		cycleRequireNoPending(t, acc, tracker, "failure cleanup reset recovery")
		cycleRequireOnlineTags(t, "failure cleanup before next success", nil, nil, nil)

		// Same process, same backend, next real successful group after the
		// controlled failure cleanup.
		if up, down, err := cycleExchangeErr(conn, "b1"); err != nil || up != 3 || down != 4 {
			t.Fatalf("exchange b1 = %d/%d err=%v, want 3/4", up, down, err)
		}
		if err := cycleWaitTrackerUserBytesErr(tracker, name, 6, 8, 3*time.Second); err != nil {
			t.Fatal(err)
		}
		next, err := acc.RunTrafficCycle(tracker, db, opts)
		if err != nil {
			t.Fatalf("next successful cycle after failure cleanup: %v", err)
		}
		if !next.Succeeded || !next.Sampled || !next.OnlineUpdated || len(next.Settlements) != 1 {
			t.Fatalf("next successful cycle result = %+v", next)
		}
		cycleRequireSettled(t, next.Settlements, next.Sample.BatchID, next.Sample.Digest, false, "next successful cycle")
		usage = cycleRequireUsage(t, db, row.Id, 6, 8, "next successful cycle")
		if usage.BaseUp != 3 || usage.BaseDown != 4 || usage.Cycle != 1 || usage.TotalUp-usage.BaseUp != 3 || usage.TotalDown-usage.BaseDown != 4 {
			t.Fatalf("usage after next successful cycle = %+v, want total 6/8 base 3/4 cycle1 current 3/4", usage)
		}
		cycleRequireHistory(t, db, name, 6, 8, "next successful cycle")
		cycleRequireCheckpoint(t, db, next.Sample.Instance, next.Sample.BatchID, next.Sample.Digest, "next successful cycle")
		cycleRequireNoPending(t, acc, tracker, "next successful cycle")
		cycleRequireOnlineTags(t, "next successful cycle", []string{inbound.Tag}, []string{"direct"}, []string{name})
		if tracker.AckTrafficBatch(failedCycle.res.Sample.BatchID) || tracker.AckTrafficBatch(next.Sample.BatchID) {
			t.Fatal("failure cleanup duplicate ACK succeeded")
		}
		t.Logf("CYCLE_INTERLEAVE_FAILURE_RECOVERY first_error_preserved=true joined_both=true hook_restored=true reset_recovered=true next_cycle_success=true usage=6/8 base=3/4 cycle=1")
	})
}

// TestTrafficAccountingCycleReconcileNoTrackerReopenBothBackends persists a
// real sampled batch, stops the core, reopens the database with no tracker,
// and replays through the startup/stop reconciliation entry. It verifies the
// ledger target/anchor/block path and that no-tracker replay never updates the
// current online projection or ACKs the old tracker.
func TestTrafficAccountingCycleReconcileNoTrackerReopenBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "c6c6c6c6-06c1-406c-806c-06060606c106"
		const name = "cycle-reopen"
		db, _, _, tracker, conn, _, _ := cycleProductionFixture(t, name, uuid)
		var row model.Client
		if err := db.Where("name = ?", name).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		spoolDir := trafficSpoolTestDir(t)
		acc, err := NewTrafficAccounting(spoolDir)
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		sample, err := acc.Sample(tracker, db, opts)
		if err != nil || !sample.Persisted || sample.ReusedExisting {
			t.Fatalf("sample before reopen = %+v err=%v", sample, err)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatalf("pre-reopen spool entries = %d, want 1", spoolEntryCount(t, acc))
		}
		publishOnlineResources(&onlines{Inbound: []string{"sentinel-in"}, Outbound: []string{"sentinel-out"}, User: []string{"sentinel-user"}})
		if err := corePtr.Stop(); err != nil {
			t.Fatalf("stop production core: %v", err)
		}
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatalf("close original DB: %v", err)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("reopen database: %v", err)
		}
		db = database.GetDB()
		t.Cleanup(func() {
			if sqlConn, err := db.DB(); err == nil {
				_ = sqlConn.Close()
			}
		})
		if count := v7b6ProductionTableCount(t, db); count != 22 {
			t.Fatalf("reopened InitDB tables = %d, want 22", count)
		}
		reopened, err := NewTrafficAccounting(spoolDir)
		if err != nil {
			t.Fatalf("reopen accounting spool: %v", err)
		}
		replayed, err := reopened.RunTrafficCycle(nil, db, opts)
		if err != nil {
			t.Fatalf("no-tracker reconcile replay: %v", err)
		}
		if !replayed.Succeeded || replayed.Sampled || replayed.OnlineUpdated || len(replayed.Settlements) != 1 {
			t.Fatalf("no-tracker reconcile result = %+v", replayed)
		}
		settled := cycleFindSettled(t, replayed.Settlements, sample.BatchID, sample.Digest, false, "no-tracker replay")
		if settled.ACKed {
			t.Fatalf("no-tracker replay ACKed the old tracker: %+v", settled)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "no-tracker replay")
		cycleRequireHistory(t, db, name, 3, 4, "no-tracker replay")
		cycleRequireCheckpoint(t, db, sample.Instance, sample.BatchID, sample.Digest, "no-tracker replay")
		cycleRequireNoPending(t, reopened, nil, "no-tracker replay")
		if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.ID != sample.BatchID {
			t.Fatalf("no-tracker replay changed old tracker pending: %+v ok=%v", pending, ok)
		}
		cycleRequireOnlineTags(t, "no-tracker replay", []string{"sentinel-in"}, []string{"sentinel-out"}, []string{"sentinel-user"})
		ledger, err := reopened.spool.loadLedger()
		if err != nil || ledger.Target == "" || ledger.LastBatchID != sample.BatchID || ledger.LastDigest != sample.Digest {
			t.Fatalf("ledger after no-tracker replay = %+v err=%v", ledger, err)
		}
		if quarantineCount(t, reopened.spool.quarantineDir) != 0 {
			t.Fatal("no-tracker replay quarantined something unexpectedly")
		}

		// A second nil-tracker reconcile with no pending entries still verifies
		// ledger target/anchor and leaves everything unchanged.
		again, err := reopened.RunTrafficCycle(nil, db, opts)
		if err != nil || !again.Succeeded || again.Sampled || again.OnlineUpdated || len(again.Settlements) != 0 {
			t.Fatalf("repeated no-tracker reconcile = %+v err=%v", again, err)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "repeated no-tracker reconcile")
		cycleRequireHistory(t, db, name, 3, 4, "repeated no-tracker reconcile")
		cycleRequireCheckpoint(t, db, sample.Instance, sample.BatchID, sample.Digest, "repeated no-tracker reconcile")
		cycleRequireOnlineTags(t, "repeated no-tracker reconcile", []string{"sentinel-in"}, []string{"sentinel-out"}, []string{"sentinel-user"})
		t.Logf("CYCLE_RECONCILE_NO_TRACKER reopen=true sampled=false online_updated=false replay_batch=%d ledger_anchor=%d usage=3/4",
			sample.BatchID, ledger.LastBatchID)
	})
}

// TestTrafficAccountingCycleOldInstanceDoesNotForgeOnlineBothBackends creates
// an old-instance persisted batch from a real Box/tracker, restarts the
// production core to obtain a fresh tracker, and verifies old-instance replay
// neither updates the online projection (even when the new cycle later fails)
// nor ACKs the new tracker; a subsequent cycle publishes only the active tail.
func TestTrafficAccountingCycleOldInstanceDoesNotForgeOnlineBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const (
			uuidOld = "c6c6c6c6-06c1-406c-806c-06060606c107"
			uuidNew = "c6c6c6c6-06c1-406c-806c-06060606c108"
			nameOld = "cycle-old-instance"
			nameNew = "cycle-new-instance"
		)
		db, inbound, box1, tracker1, conn, inboundPort, echoPort := cycleProductionFixture(t, nameOld, uuidOld)
		var rowOld model.Client
		if err := db.Where("name = ?", nameOld).First(&rowOld).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker1, nameOld, 3, 4)
		oldSample, err := acc.Sample(tracker1, db, opts)
		if err != nil || !oldSample.Persisted || oldSample.ReusedExisting {
			t.Fatalf("old instance sample = %+v err=%v", oldSample, err)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("old instance sample not persisted as one entry")
		}

		cfgBytes, _ := iv306aEffectiveConfig(t)
		if err := corePtr.Stop(); err != nil {
			t.Fatalf("stop first production core: %v", err)
		}
		if err := corePtr.StartWithInboundOrigins(cfgBytes, nil, nil); err != nil {
			t.Fatalf("restart production core: %v", err)
		}
		box2 := corePtr.GetInstance()
		if box2 == nil || box2 == box1 || box2.SessionTracker() == nil {
			t.Fatal("core restart did not produce a fresh Box/SessionTracker")
		}
		tracker2 := box2.SessionTracker()
		if tracker2 == tracker1 {
			t.Fatal("core restart reused the old SessionTracker")
		}

		// Phase 1: old-instance entry settles; the new tracker's empty tail
		// sample then fails its spool write. The failed cycle must leave the
		// online sentinel untouched (old-instance replay cannot forge online).
		publishOnlineResources(&onlines{Inbound: []string{"sentinel-in"}, Outbound: []string{"sentinel-out"}, User: []string{"sentinel-user"}})
		sentinel := errors.New("injected new-tracker tail write failure")
		prevWrite := trafficAccountingSpoolWriteHook
		t.Cleanup(func() { trafficAccountingSpoolWriteHook = prevWrite })
		trafficAccountingSpoolWriteHook = func() error { return sentinel }
		failed, failErr := acc.RunTrafficCycle(tracker2, db, opts)
		trafficAccountingSpoolWriteHook = prevWrite
		if !errors.Is(failErr, sentinel) {
			t.Fatalf("old-instance phase failure err = %v, want injected sentinel", failErr)
		}
		if failed.Succeeded || failed.OnlineUpdated {
			t.Fatalf("failed old-instance phase result = %+v", failed)
		}
		cycleRequireUsage(t, db, rowOld.Id, 3, 4, "old instance phase")
		cycleRequireHistory(t, db, nameOld, 3, 4, "old instance phase")
		if spoolEntryCount(t, acc) != 0 {
			t.Fatalf("old instance entry not removed after commit: %d pending files", spoolEntryCount(t, acc))
		}
		cycleRequireOnlineTags(t, "old-instance replay with failed new tail", []string{"sentinel-in"}, []string{"sentinel-out"}, []string{"sentinel-user"})
		if pendingOld, ok := tracker1.PendingTrafficBatch(); !ok || pendingOld.ID != oldSample.BatchID {
			t.Fatalf("old tracker pending changed = %+v ok=%v", pendingOld, ok)
		}
		pendingNew, ok := tracker2.PendingTrafficBatch()
		if !ok {
			t.Fatal("new tracker lost memory pending from failed tail write")
		}

		// Phase 2: production Save adds a new client on the restarted Box, real
		// VLESS traffic is counted by the new tracker, and the next cycle
		// resolves its memory-only pending first then publishes only the new
		// tail's active labels.
		rowNew := saveVLESSClientNew(t, nameNew, uuidNew, []uint{inbound.Id})
		if corePtr.GetInstance() != box2 {
			t.Fatal("production Save replaced the restarted Box")
		}
		if got := corePtr.ClientIdentities()[nameNew]; got != uint64(rowNew.Id) {
			t.Fatalf("new identity %s = %d, want %d", nameNew, got, rowNew.Id)
		}
		socksNew := iv306aStartClientCore(t, inboundPort, uuidNew)
		connNew := iv306aOpenSocks(t, socksNew, echoPort)
		connNew.exchange(t, "b1")
		cycleWaitSession(t, corePtr, nameNew, uint64(rowNew.Id))
		cycleWaitTrackerUserBytes(t, tracker2, nameNew, 3, 4)
		res, err := acc.RunTrafficCycle(tracker2, db, opts)
		if err != nil {
			t.Fatalf("old-instance recovery cycle: %v", err)
		}
		if !res.Succeeded || !res.Sampled || !res.OnlineUpdated || len(res.Settlements) != 2 {
			t.Fatalf("old-instance recovery result = %+v", res)
		}
		cycleRequireSettled(t, res.Settlements, pendingNew.ID, trafficBatchDigest(pendingNew), false, "new tracker memory pending")
		cycleRequireSettled(t, res.Settlements, res.Sample.BatchID, res.Sample.Digest, false, "new tracker bob tail")
		cycleRequireUsage(t, db, rowOld.Id, 3, 4, "old instance recovery old client")
		cycleRequireUsage(t, db, rowNew.Id, 3, 4, "old instance recovery new client")
		cycleRequireHistory(t, db, nameOld, 3, 4, "old instance recovery old history")
		cycleRequireHistory(t, db, nameNew, 3, 4, "old instance recovery new history")
		cycleRequireCheckpoint(t, db, res.Sample.Instance, res.Sample.BatchID, res.Sample.Digest, "old instance recovery")
		cycleRequireNoPending(t, acc, tracker2, "old instance recovery")
		cycleRequireOnlineTags(t, "old-instance active tail", []string{inbound.Tag}, []string{"direct"}, []string{nameNew})
		if slices.Contains(cycleOnlineSnapshot().User, nameOld) {
			t.Fatalf("old-instance replay forged old online label: %+v", cycleOnlineSnapshot())
		}
		if pendingOld, ok := tracker1.PendingTrafficBatch(); !ok || pendingOld.ID != oldSample.BatchID {
			t.Fatalf("old tracker ACK changed across instance replay: %+v ok=%v", pendingOld, ok)
		}
		t.Logf("CYCLE_OLD_INSTANCE_PROJECTION sentinel_preserved_on_failed_replay=true active_user=%s old_user_absent=true usage_old=3/4 usage_new=3/4",
			nameNew)
	})
}

// TestTrafficAccountingCycleOldInstanceSuccessIsolationBothBackends settles a
// real persisted old-instance batch and a real new-instance tail batch in the
// same successful cycle. Both accounts are billed correctly, the old tracker is
// never ACKed, and only the new tracker instance's active display labels appear
// in the online projection.
func TestTrafficAccountingCycleOldInstanceSuccessIsolationBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const (
			uuidOld = "c6c6c6c6-06c1-406c-806c-06060606c10d"
			uuidNew = "c6c6c6c6-06c1-406c-806c-06060606c10e"
			nameOld = "cycle-old-success"
			nameNew = "cycle-new-success"
		)
		db, inbound, box1, tracker1, connOld, inboundPort, echoPort := cycleProductionFixture(t, nameOld, uuidOld)
		var rowOld model.Client
		if err := db.Where("name = ?", nameOld).First(&rowOld).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		if up, down, err := cycleExchangeErr(connOld, "a1"); err != nil || up != 3 || down != 4 {
			t.Fatalf("old-instance exchange = %d/%d err=%v, want 3/4", up, down, err)
		}
		if err := cycleWaitTrackerUserBytesErr(tracker1, nameOld, 3, 4, 3*time.Second); err != nil {
			t.Fatal(err)
		}
		oldSample, err := acc.Sample(tracker1, db, opts)
		if err != nil || !oldSample.Persisted || oldSample.ReusedExisting {
			t.Fatalf("old-instance persisted sample = %+v err=%v", oldSample, err)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatalf("old-instance pending spool entries = %d, want 1", spoolEntryCount(t, acc))
		}
		cycleRequireUsage(t, db, rowOld.Id, 0, 0, "old-instance sampled only")
		if pendingOld, ok := tracker1.PendingTrafficBatch(); !ok || pendingOld.ID != oldSample.BatchID {
			t.Fatalf("old tracker pending before restart = %+v ok=%v", pendingOld, ok)
		}

		cfgBytes, _ := iv306aEffectiveConfig(t)
		if err := corePtr.Stop(); err != nil {
			t.Fatalf("stop old production core: %v", err)
		}
		if err := corePtr.StartWithInboundOrigins(cfgBytes, nil, nil); err != nil {
			t.Fatalf("start new production core: %v", err)
		}
		box2 := corePtr.GetInstance()
		if box2 == nil || box2 == box1 || box2.SessionTracker() == nil {
			t.Fatal("core restart did not produce a fresh Box/SessionTracker")
		}
		tracker2 := box2.SessionTracker()
		if tracker2 == tracker1 {
			t.Fatal("core restart reused the old SessionTracker")
		}
		rowNew := saveVLESSClientNew(t, nameNew, uuidNew, []uint{inbound.Id})
		if corePtr.GetInstance() != box2 {
			t.Fatal("production Save replaced the restarted Box")
		}
		if got := corePtr.ClientIdentities()[nameNew]; got != uint64(rowNew.Id) {
			t.Fatalf("new identity %s = %d, want %d", nameNew, got, rowNew.Id)
		}
		socksNew := iv306aStartClientCore(t, inboundPort, uuidNew)
		connNew := iv306aOpenSocks(t, socksNew, echoPort)
		if up, down, err := cycleExchangeErr(connNew, "b1"); err != nil || up != 3 || down != 4 {
			t.Fatalf("new-instance exchange = %d/%d err=%v, want 3/4", up, down, err)
		}
		cycleWaitSession(t, corePtr, nameNew, uint64(rowNew.Id))
		if err := cycleWaitTrackerUserBytesErr(tracker2, nameNew, 3, 4, 3*time.Second); err != nil {
			t.Fatal(err)
		}

		res, err := acc.RunTrafficCycle(tracker2, db, opts)
		if err != nil {
			t.Fatalf("same-cycle old-instance + new-instance settlement: %v", err)
		}
		if !res.Succeeded || !res.Sampled || !res.OnlineUpdated || len(res.Settlements) != 2 {
			t.Fatalf("same-cycle old/new result = %+v", res)
		}
		if res.Sample.Instance == oldSample.Instance || res.Sample.BatchID == oldSample.BatchID {
			t.Fatalf("new tail did not use a fresh tracker instance/batch: old=%+v new=%+v", oldSample, res.Sample)
		}
		oldSettlement := cycleFindSettled(t, res.Settlements, oldSample.BatchID, oldSample.Digest, false, "old-instance batch in success cycle")
		if oldSettlement.ACKed {
			t.Fatalf("old-instance batch was ACKed on the wrong tracker: %+v", oldSettlement)
		}
		newSettlement := cycleRequireSettled(t, res.Settlements, res.Sample.BatchID, res.Sample.Digest, false, "new-instance tail in success cycle")
		if !newSettlement.ACKed {
			t.Fatalf("new-instance tail not ACKed: %+v", newSettlement)
		}
		cycleRequireUsage(t, db, rowOld.Id, 3, 4, "old-instance success cycle old client")
		cycleRequireUsage(t, db, rowNew.Id, 3, 4, "old-instance success cycle new client")
		cycleRequireHistory(t, db, nameOld, 3, 4, "old-instance success cycle old history")
		cycleRequireHistory(t, db, nameNew, 3, 4, "old-instance success cycle new history")
		cycleRequireCheckpoint(t, db, res.Sample.Instance, res.Sample.BatchID, res.Sample.Digest, "old-instance success cycle")
		cycleRequireNoPending(t, acc, tracker2, "old-instance success cycle")
		if pendingOld, ok := tracker1.PendingTrafficBatch(); !ok || pendingOld.ID != oldSample.BatchID {
			t.Fatalf("old tracker was wrongly ACKed in success cycle: %+v ok=%v", pendingOld, ok)
		}
		cycleRequireOnlineTags(t, "old-instance success cycle only new labels", []string{inbound.Tag}, []string{"direct"}, []string{nameNew})
		gotOnlines, err := (&StatsService{}).GetOnlines()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(gotOnlines.User, nameNew) || slices.Contains(gotOnlines.User, nameOld) || slices.Contains(cycleOnlineSnapshot().User, nameOld) {
			t.Fatalf("old-instance success cycle online leaked old labels: GetOnlines=%+v snapshot=%+v", gotOnlines, cycleOnlineSnapshot())
		}
		if tracker2.AckTrafficBatch(oldSample.BatchID) || tracker2.AckTrafficBatch(res.Sample.BatchID) {
			t.Fatal("old-instance success cycle duplicate ACK succeeded")
		}
		t.Logf("CYCLE_OLD_INSTANCE_SUCCESS old_batch=%d old_not_acked=true new_batch=%d new_acked=true old_usage=3/4 new_usage=3/4 online_old_absent=true",
			oldSample.BatchID, res.Sample.BatchID)
	})
}

func cycleOpenOtherDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	if database.GetDB().Dialector.Name() == "postgres" {
		dsn := newTestPostgres(t)
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
	} else {
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("open other target database: %v", err)
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if count := v7b6ProductionTableCount(t, db); count != 22 {
		t.Fatalf("other target InitDB tables = %d, want 22", count)
	}
	return db
}

// TestTrafficAccountingCycleOldTargetRejectedBothBackends binds a real spool
// entry to the production target, then tries to replay it against a different
// formal 21-table target. The mismatch must quarantine the entry, persist the
// reconciliation block, leave both databases untouched, and not update the
// online projection; a subsequent nil-tracker reconcile must refuse the block.
func TestTrafficAccountingCycleOldTargetRejectedBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "c6c6c6c6-06c1-406c-806c-06060606c109"
		const name = "cycle-old-target"
		db, _, _, tracker, conn, _, _ := cycleProductionFixture(t, name, uuid)
		var row model.Client
		if err := db.Where("name = ?", name).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		sample, err := acc.Sample(tracker, db, opts)
		if err != nil || !sample.Persisted {
			t.Fatalf("sample for old target test = %+v err=%v", sample, err)
		}
		publishOnlineResources(&onlines{Inbound: []string{"sentinel-in"}, Outbound: []string{"sentinel-out"}, User: []string{"sentinel-user"}})

		otherDB := cycleOpenOtherDatabase(t)
		res, err := acc.RunTrafficCycle(tracker, otherDB, opts)
		if err == nil {
			t.Fatalf("old target replay unexpectedly succeeded: %+v", res)
		}
		if !errors.Is(err, ErrTrafficTargetMismatch) {
			t.Fatalf("old target replay err = %v, want ErrTrafficTargetMismatch", err)
		}
		var qerr *TrafficQuarantineError
		if !errors.As(err, &qerr) || qerr.Reason != "target_mismatch" {
			t.Fatalf("old target replay quarantine err = %v, want target_mismatch quarantine", err)
		}
		if res.Succeeded || res.Sampled || res.OnlineUpdated {
			t.Fatalf("old target replay result = %+v", res)
		}
		if quarantineCount(t, acc.spool.quarantineDir) != 1 || spoolEntryCount(t, acc) != 0 {
			t.Fatalf("old target replay quarantine=%d pending=%d, want 1/0", quarantineCount(t, acc.spool.quarantineDir), spoolEntryCount(t, acc))
		}
		status, err := acc.ReconciliationStatus()
		if err != nil || !status.Blocked || status.Reason != "target_mismatch" {
			t.Fatalf("old target reconciliation status = %+v err=%v", status, err)
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "old target source remains untouched")
		if cp, cpErr := database.LoadTrafficCheckpoint(db, sample.Instance, false); cpErr != nil || (cp.Exists && cp.LastBatchID != 0) {
			t.Fatalf("old target source checkpoint advanced = %+v err=%v", cp, cpErr)
		}
		var statsCount, usageCount, checkpointCount int64
		if err := otherDB.Model(&model.Stats{}).Count(&statsCount).Error; err != nil {
			t.Fatal(err)
		}
		if err := otherDB.Model(&model.ClientUsage{}).Count(&usageCount).Error; err != nil {
			t.Fatal(err)
		}
		if err := otherDB.Model(&model.TrafficCheckpoint{}).Count(&checkpointCount).Error; err != nil {
			t.Fatal(err)
		}
		if statsCount != 0 || usageCount != 0 || checkpointCount != 0 {
			t.Fatalf("old target replay touched new target: stats=%d usage=%d checkpoints=%d", statsCount, usageCount, checkpointCount)
		}
		cycleRequireOnlineTags(t, "old target rejection", []string{"sentinel-in"}, []string{"sentinel-out"}, []string{"sentinel-user"})

		// Nil-tracker reconcile must reject the persistent block before doing
		// any work or touching the projection.
		res2, err2 := acc.RunTrafficCycle(nil, otherDB, opts)
		if !errors.Is(err2, ErrTrafficNeedsReconciliation) {
			t.Fatalf("blocked no-tracker reconcile err = %v, want ErrTrafficNeedsReconciliation", err2)
		}
		if res2.Succeeded || res2.Sampled || res2.OnlineUpdated || len(res2.Settlements) != 0 {
			t.Fatalf("blocked no-tracker reconcile result = %+v", res2)
		}
		cycleRequireOnlineTags(t, "blocked no-tracker reconcile", []string{"sentinel-in"}, []string{"sentinel-out"}, []string{"sentinel-user"})
		if err := otherDB.Model(&model.Stats{}).Count(&statsCount).Error; err != nil || statsCount != 0 {
			t.Fatalf("blocked reconcile wrote stats: count=%d err=%v", statsCount, err)
		}
		t.Logf("CYCLE_OLD_TARGET_REJECTED target_mismatch=true quarantine=true blocked=true source_untouched=true other_untouched=true online_unchanged=true")
	})
}

// TestTrafficAccountingCycleSafetyBasicsBothBackends covers nil DB, spool lock
// contention of the cross-process lock, first use on an empty formal database,
// empty batch checkpoint/ACK behavior, and online label clearing without
// touching real data rows.
func TestTrafficAccountingCycleSafetyBasicsBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{Inbound: []string{"sentinel-in"}, Outbound: []string{"sentinel-out"}, User: []string{"sentinel-user"}})

		db, _, _ := setupProductionApplyCore(t, nil)
		if count := v7b6ProductionTableCount(t, db); count != 22 {
			t.Fatalf("production InitDB tables = %d, want 22", count)
		}
		box := corePtr.GetInstance()
		if box == nil || box.SessionTracker() == nil {
			t.Fatal("production Save did not publish a running Box/SessionTracker")
		}
		tracker := box.SessionTracker()
		spoolDir := trafficSpoolTestDir(t)
		acc, err := NewTrafficAccounting(spoolDir)
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}

		// No usable DB handle: explicit ErrTrafficDatabaseUnavailable, no sample,
		// no online mutation, nothing pending.
		resNil, err := acc.RunTrafficCycle(tracker, nil, opts)
		if !errors.Is(err, ErrTrafficDatabaseUnavailable) {
			t.Fatalf("nil db cycle err = %v, want ErrTrafficDatabaseUnavailable", err)
		}
		if resNil.Succeeded || resNil.Sampled || resNil.OnlineUpdated || spoolEntryCount(t, acc) != 0 {
			t.Fatalf("nil db cycle result = %+v spool=%d", resNil, spoolEntryCount(t, acc))
		}
		if _, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatal("nil db cycle created tracker pending")
		}
		cycleRequireOnlineTags(t, "nil db cycle", []string{"sentinel-in"}, []string{"sentinel-out"}, []string{"sentinel-user"})

		// Spool lock held by another accounting instance: explicit refusal before
		// sampling/settling, no online mutation.
		other, err := NewTrafficAccounting(spoolDir)
		if err != nil {
			t.Fatal(err)
		}
		release, err := other.spool.lock()
		if err != nil {
			t.Fatalf("hold spool lock: %v", err)
		}
		resLock, lockErr := acc.RunTrafficCycle(tracker, db, opts)
		release()
		if !errors.Is(lockErr, ErrTrafficSpoolLocked) {
			t.Fatalf("locked spool cycle err = %v, want ErrTrafficSpoolLocked", lockErr)
		}
		if resLock.Succeeded || resLock.Sampled || resLock.OnlineUpdated || spoolEntryCount(t, acc) != 0 {
			t.Fatalf("locked spool cycle result = %+v spool=%d", resLock, spoolEntryCount(t, acc))
		}
		if _, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatal("locked spool cycle created tracker pending")
		}
		cycleRequireOnlineTags(t, "locked spool cycle", []string{"sentinel-in"}, []string{"sentinel-out"}, []string{"sentinel-user"})

		// First use on an empty formal DB with an empty tail: one empty batch is
		// persisted, checkpointed, ACKed, and the active empty window clears
		// online traffic tags.
		empty1, err := acc.RunTrafficCycle(tracker, db, opts)
		if err != nil {
			t.Fatalf("empty first cycle: %v", err)
		}
		if !empty1.Succeeded || !empty1.Sampled || !empty1.OnlineUpdated || len(empty1.Settlements) != 1 {
			t.Fatalf("empty first cycle result = %+v", empty1)
		}
		if empty1.Settlements[0].Usage.ChangedClients != 0 || empty1.Settlements[0].Usage.AssignedUp != 0 || empty1.Settlements[0].HistoryRows != 0 {
			t.Fatalf("empty first settlement = %+v", empty1.Settlements[0])
		}
		cycleRequireSettled(t, empty1.Settlements, empty1.Sample.BatchID, empty1.Sample.Digest, false, "empty first cycle")
		cycleRequireCheckpoint(t, db, empty1.Sample.Instance, empty1.Sample.BatchID, empty1.Sample.Digest, "empty first cycle")
		cycleRequireNoPending(t, acc, tracker, "empty first cycle")
		cycleRequireOnlineTags(t, "empty first cycle", nil, nil, nil)
		var statsCount, usageCount int64
		if err := db.Model(&model.Stats{}).Count(&statsCount).Error; err != nil || statsCount != 0 {
			t.Fatalf("empty first cycle stats count = %d err=%v", statsCount, err)
		}
		if err := db.Model(&model.ClientUsage{}).Count(&usageCount).Error; err != nil || usageCount != 0 {
			t.Fatalf("empty first cycle usage count = %d err=%v", usageCount, err)
		}
		if tracker.AckTrafficBatch(empty1.Sample.BatchID) {
			t.Fatal("empty first cycle duplicate ACK succeeded")
		}

		// Another empty window advances only the checkpoint/ACK, no data rows.
		empty2, err := acc.RunTrafficCycle(tracker, db, opts)
		if err != nil {
			t.Fatalf("empty second cycle: %v", err)
		}
		if !empty2.Succeeded || !empty2.Sampled || !empty2.OnlineUpdated || len(empty2.Settlements) != 1 || empty2.Sample.BatchID <= empty1.Sample.BatchID {
			t.Fatalf("empty second cycle result = %+v", empty2)
		}
		cycleRequireSettled(t, empty2.Settlements, empty2.Sample.BatchID, empty2.Sample.Digest, false, "empty second cycle")
		cycleRequireCheckpoint(t, db, empty2.Sample.Instance, empty2.Sample.BatchID, empty2.Sample.Digest, "empty second cycle")
		cycleRequireNoPending(t, acc, tracker, "empty second cycle")
		cycleRequireOnlineTags(t, "empty second cycle", nil, nil, nil)
		if err := db.Model(&model.Stats{}).Count(&statsCount).Error; err != nil || statsCount != 0 {
			t.Fatalf("empty second cycle stats count = %d err=%v", statsCount, err)
		}
		if err := db.Model(&model.ClientUsage{}).Count(&usageCount).Error; err != nil || usageCount != 0 {
			t.Fatalf("empty second cycle usage count = %d err=%v", usageCount, err)
		}
		t.Logf("CYCLE_SAFETY_BASICS nil_db_refused=true lock_refused=true empty_first_batch=%d empty_second_batch=%d stats=0 usage=0 online_cleared=true",
			empty1.Sample.BatchID, empty2.Sample.BatchID)
	})
}

// TestTrafficAccountingCycleMemoryPendingAndNewBRecoveryBothBackends fails the
// first spool write after sampling real traffic A, leaving A only in tracker
// memory. After new real traffic B, the cycle must persist/settle A and then
// sample/settle B exactly once.
func TestTrafficAccountingCycleMemoryPendingAndNewBRecoveryBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "c6c6c6c6-06c1-406c-806c-06060606c10a"
		const name = "cycle-memory-ab"
		db, inbound, _, tracker, conn, _, _ := cycleProductionFixture(t, name, uuid)
		var row model.Client
		if err := db.Where("name = ?", name).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)

		sentinel := errors.New("injected first spool write failure")
		prevWrite := trafficAccountingSpoolWriteHook
		t.Cleanup(func() { trafficAccountingSpoolWriteHook = prevWrite })
		trafficAccountingSpoolWriteHook = func() error { return sentinel }
		failed, failErr := acc.RunTrafficCycle(tracker, db, opts)
		trafficAccountingSpoolWriteHook = prevWrite
		if !errors.Is(failErr, sentinel) {
			t.Fatalf("memory pending cycle err = %v, want injected sentinel", failErr)
		}
		if failed.Succeeded || failed.OnlineUpdated {
			t.Fatalf("memory pending cycle result = %+v", failed)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatalf("failed first write left spool files = %d, want 0", spoolEntryCount(t, acc))
		}
		pendingA, ok := tracker.PendingTrafficBatch()
		if !ok {
			t.Fatal("failed first write lost memory pending A")
		}
		if up, down := iv306aBatchSum(pendingA, uint64(row.Id)); up != 3 || down != 4 {
			t.Fatalf("memory pending A bytes = %d/%d, want 3/4", up, down)
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "memory pending A")
		cycleRequireHistory(t, db, name, 0, 0, "memory pending A")
		cycleRequireOnlineTags(t, "memory pending A", nil, nil, nil)

		conn.exchange(t, "b1") // new tail B = 3/4, cumulative 6/8
		cycleWaitTrackerUserBytes(t, tracker, name, 6, 8)
		recovered, err := acc.RunTrafficCycle(tracker, db, opts)
		if err != nil {
			t.Fatalf("memory pending recovery cycle: %v", err)
		}
		if !recovered.Succeeded || !recovered.Sampled || !recovered.OnlineUpdated || len(recovered.Settlements) != 2 {
			t.Fatalf("memory pending recovery result = %+v", recovered)
		}
		cycleRequireSettled(t, recovered.Settlements, pendingA.ID, trafficBatchDigest(pendingA), false, "memory pending A recovery")
		cycleRequireSettled(t, recovered.Settlements, recovered.Sample.BatchID, recovered.Sample.Digest, false, "memory pending new B")
		if recovered.Sample.BatchID <= pendingA.ID {
			t.Fatalf("new tail batch %d did not advance beyond memory pending %d", recovered.Sample.BatchID, pendingA.ID)
		}
		cycleRequireUsage(t, db, row.Id, 6, 8, "memory pending recovery")
		cycleRequireHistory(t, db, name, 6, 8, "memory pending recovery")
		cycleRequireCheckpoint(t, db, recovered.Sample.Instance, recovered.Sample.BatchID, recovered.Sample.Digest, "memory pending recovery")
		cycleRequireNoPending(t, acc, tracker, "memory pending recovery")
		cycleRequireOnlineTags(t, "memory pending active tail", []string{inbound.Tag}, []string{"direct"}, []string{name})
		if tracker.AckTrafficBatch(pendingA.ID) || tracker.AckTrafficBatch(recovered.Sample.BatchID) {
			t.Fatal("memory pending recovery duplicate ACK succeeded")
		}
		t.Logf("CYCLE_MEMORY_PENDING_A_NEW_B disk_failure_preserved=true memory_pending_settled=true new_b_tail_settled=true usage=6/8 memory_batch=%d tail_batch=%d",
			pendingA.ID, recovered.Sample.BatchID)
	})
}

// TestTrafficAccountingCycleOldBackupRestoreRejectedBothBackends takes a real
// .suibak backup at a committed watermark, commits a newer cycle, persists a
// newer real batch, restores the old backup in place, and verifies the cycle
// refuses the stale snapshot/ledger, quarantines the pending batch, persists a
// reconciliation block, and leaves restored usage/history/checkpoint untouched.
func TestTrafficAccountingCycleOldBackupRestoreRejectedBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "c6c6c6c6-06c1-406c-806c-06060606c10b"
		const name = "cycle-restore-stale"
		db, _, _, tracker, conn, _, _ := cycleProductionFixture(t, name, uuid)
		var row model.Client
		if err := db.Where("name = ?", name).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}

		// Cycle A commits 3/4, then take a real backup at that watermark.
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		cy1, err := acc.RunTrafficCycle(tracker, db, opts)
		if err != nil {
			t.Fatalf("pre-backup cycle A: %v", err)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "pre-backup cycle A")
		cycleRequireHistory(t, db, name, 3, 4, "pre-backup cycle A")
		backupPath := filepath.Join(t.TempDir(), "cycle-backup.suibak")
		f, err := os.OpenFile(backupPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := database.BuildBackup(f, "")
		if err != nil {
			_ = f.Close()
			t.Fatalf("BuildBackup: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if manifest.SchemaLayout != "s-ui-22" {
			t.Fatalf("build manifest layout = %q, want s-ui-22", manifest.SchemaLayout)
		}
		inspected, err := database.InspectBackup(backupPath)
		if err != nil || inspected.SchemaLayout != "s-ui-22" {
			t.Fatalf("InspectBackup layout=%q err=%v", inspected.SchemaLayout, err)
		}

		// Cycle B commits another 3/4 (total 6/8); cycle C is sampled/persisted
		// but not settled, then the old backup is restored.
		conn.exchange(t, "a2")
		cycleWaitTrackerUserBytes(t, tracker, name, 6, 8)
		cy2, err := acc.RunTrafficCycle(tracker, db, opts)
		if err != nil {
			t.Fatalf("post-backup cycle B: %v", err)
		}
		cycleRequireUsage(t, db, row.Id, 6, 8, "post-backup cycle B")
		cycleRequireHistory(t, db, name, 6, 8, "post-backup cycle B")
		ledgerBeforeRestore, err := acc.spool.loadLedger()
		if err != nil || ledgerBeforeRestore.LastBatchID != cy2.Sample.BatchID {
			t.Fatalf("ledger before restore = %+v err=%v, want anchor %d", ledgerBeforeRestore, err, cy2.Sample.BatchID)
		}

		conn.exchange(t, "a3") // unsampled C = 3/4, cumulative 9/12
		cycleWaitTrackerUserBytes(t, tracker, name, 9, 12)
		sampleC, err := acc.Sample(tracker, db, opts)
		if err != nil || !sampleC.Persisted {
			t.Fatalf("sample pending C: %+v err=%v", sampleC, err)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatalf("pending C spool entries = %d, want 1", spoolEntryCount(t, acc))
		}
		cycleRequireUsage(t, db, row.Id, 6, 8, "before restore")
		publishOnlineResources(&onlines{Inbound: []string{"sentinel-in"}, Outbound: []string{"sentinel-out"}, User: []string{"sentinel-user"}})

		if _, err := database.RestoreBackupConfirmed(backupPath, inspected); err != nil {
			t.Fatalf("RestoreBackupConfirmed: %v", err)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "restored backup")
		cycleRequireHistory(t, db, name, 3, 4, "restored backup")
		cycleRequireCheckpoint(t, db, cy1.Sample.Instance, cy1.Sample.BatchID, cy1.Sample.Digest, "restored backup")
		ledgerAfterRestore, err := acc.spool.loadLedger()
		if err != nil || ledgerAfterRestore.LastBatchID != cy2.Sample.BatchID {
			t.Fatalf("ledger after restore = %+v err=%v, want anchor still %d", ledgerAfterRestore, err, cy2.Sample.BatchID)
		}

		res, restoreErr := acc.RunTrafficCycle(tracker, db, opts)
		if restoreErr == nil || (!errors.Is(restoreErr, ErrTrafficRestoredSnapshot) && !errors.Is(restoreErr, ErrTrafficTargetMismatch)) {
			t.Fatalf("cycle after old backup restore err = %v, want restored-snapshot/target-mismatch refusal (result=%+v)", restoreErr, res)
		}
		var qerr *TrafficQuarantineError
		if !errors.As(restoreErr, &qerr) {
			t.Fatalf("cycle after old backup restore err = %v, want quarantine error", restoreErr)
		}
		if res.Succeeded || res.OnlineUpdated {
			t.Fatalf("cycle after old backup restore result = %+v", res)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "cycle refused old backup")
		cycleRequireHistory(t, db, name, 3, 4, "cycle refused old backup")
		cycleRequireCheckpoint(t, db, cy1.Sample.Instance, cy1.Sample.BatchID, cy1.Sample.Digest, "cycle refused old backup")
		if spoolEntryCount(t, acc) != 0 || quarantineCount(t, acc.spool.quarantineDir) != 1 {
			t.Fatalf("old-backup refusal spool=%d quarantine=%d, want 0/1", spoolEntryCount(t, acc), quarantineCount(t, acc.spool.quarantineDir))
		}
		status, err := acc.ReconciliationStatus()
		if err != nil || !status.Blocked {
			t.Fatalf("old-backup reconciliation status = %+v err=%v", status, err)
		}
		if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.ID != sampleC.BatchID {
			t.Fatalf("old-backup refusal changed pending C: %+v ok=%v", pending, ok)
		}
		// The restored backup still has A's pre-backup history; cycle refusal
		// must not have applied C or mutated online projection.
		cycleRequireOnlineTags(t, "old backup refusal", []string{"sentinel-in"}, []string{"sentinel-out"}, []string{"sentinel-user"})

		blocked, blockErr := acc.RunTrafficCycle(nil, db, opts)
		if !errors.Is(blockErr, ErrTrafficNeedsReconciliation) || blocked.Succeeded || blocked.OnlineUpdated {
			t.Fatalf("blocked no-tracker cycle after old backup = result:%+v err:%v", blocked, blockErr)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "blocked after old backup")
		cycleRequireHistory(t, db, name, 3, 4, "blocked after old backup")
		cycleRequireOnlineTags(t, "blocked after old backup", []string{"sentinel-in"}, []string{"sentinel-out"}, []string{"sentinel-user"})
		t.Logf("CYCLE_OLD_BACKUP_REJECTED refusal=%v restore_layout=s-ui-21 restored_batch=%d ledger_anchor=%d quarantine=true blocked=true",
			qerr.Reason, cy1.Sample.BatchID, ledgerAfterRestore.LastBatchID)
	})
}
