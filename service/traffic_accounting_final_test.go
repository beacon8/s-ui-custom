package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/buf"
	singbufio "github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"gorm.io/gorm"
)

func finalWaitFor(timeout time.Duration, what string, cond func() bool) error {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not become true within %s", what, timeout)
		}
		runtime.Gosched()
	}
}

func finalStack() string {
	b := make([]byte, 1<<20)
	for {
		n := runtime.Stack(b, true)
		if n < len(b) {
			return string(b[:n])
		}
		b = make([]byte, len(b)*2)
	}
}

func finalStopCore(t *testing.T) {
	t.Helper()
	stopCh := make(chan error, 1)
	go func() { stopCh <- corePtr.Stop() }()
	err, waitErr := cycleAwait(stopCh, 3*time.Second, "Core.Stop")
	if waitErr != nil {
		t.Fatalf("real Core.Stop did not return: %v\n%s", waitErr, finalStack())
	}
	if err != nil {
		t.Fatalf("real Core.Stop error: %v", err)
	}
	if corePtr.GetInstance() != nil || corePtr.IsRunning() {
		t.Fatalf("Core.Stop did not detach/stop: instance=%v running=%v", corePtr.GetInstance() != nil, corePtr.IsRunning())
	}
}

func finalSetOnlineSentinel() {
	publishOnlineResources(&onlines{
		Inbound:  []string{"final-sentinel-in"},
		Outbound: []string{"final-sentinel-out"},
		User:     []string{"final-sentinel-user"},
	})
}

func finalRequireOnlineSentinel(t *testing.T, label string) {
	t.Helper()
	cycleRequireOnlineTags(t, label, []string{"final-sentinel-in"}, []string{"final-sentinel-out"}, []string{"final-sentinel-user"})
}

func finalLedger(t *testing.T, acc *TrafficAccounting) *trafficSpoolLedger {
	t.Helper()
	unlock, err := acc.spool.lock()
	if err != nil {
		t.Fatalf("lock spool for ledger: %v", err)
	}
	defer unlock()
	ledger, err := acc.spool.loadLedger()
	if err != nil {
		t.Fatalf("load ledger: %v", err)
	}
	return ledger
}

func finalRequireDBEmpty(t *testing.T, db *gorm.DB, label string) {
	t.Helper()
	var stats, checkpoints int64
	if err := db.Model(&model.Stats{}).Count(&stats).Error; err != nil {
		t.Fatal(err)
	}
	var usageSum struct {
		TotalUp   int64 `gorm:"column:total_up"`
		TotalDown int64 `gorm:"column:total_down"`
	}
	if err := db.Raw(`SELECT COALESCE(SUM(total_up),0) AS total_up, COALESCE(SUM(total_down),0) AS total_down FROM client_usage`).Scan(&usageSum).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.TrafficCheckpoint{}).Count(&checkpoints).Error; err != nil {
		t.Fatal(err)
	}
	if stats != 0 || usageSum.TotalUp != 0 || usageSum.TotalDown != 0 || checkpoints != 0 {
		t.Fatalf("%s DB consumption detected: stats=%d usage=%d/%d checkpoints=%d", label, stats, usageSum.TotalUp, usageSum.TotalDown, checkpoints)
	}
}

func finalRequireNoConsumption(t *testing.T, acc *TrafficAccounting, db *gorm.DB, tracker *core.SessionTracker, label string) {
	t.Helper()
	if entries := spoolEntryCount(t, acc); entries != 0 {
		t.Fatalf("%s spool entries = %d, want 0", label, entries)
	}
	if quarantined := quarantineCount(t, acc.spool.quarantineDir); quarantined != 0 {
		t.Fatalf("%s quarantine entries = %d, want 0", label, quarantined)
	}
	if tracker != nil {
		if pending, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatalf("%s tracker pending = %+v, want none", label, pending)
		}
	}
	ledger := finalLedger(t, acc)
	if ledger.LastBatchID != 0 || len(ledger.Instances) != 0 || ledger.BlockedReason != "" || ledger.BlockedFile != "" {
		t.Fatalf("%s ledger unexpectedly mutated: %+v", label, ledger)
	}
	state, err := acc.ReconciliationStatus()
	if err != nil || state.Blocked {
		t.Fatalf("%s reconciliation status = %+v err=%v, want unblocked", label, state, err)
	}
	finalRequireDBEmpty(t, db, label)
	finalRequireOnlineSentinel(t, label)
}

func finalFixture(t *testing.T, smux bool, name, uuid string) (*gorm.DB, *model.Inbound, *core.Box, *core.SessionTracker, *iv306aEchoConn, *model.Client) {
	t.Helper()
	var inboundOptions map[string]any
	if smux {
		inboundOptions = map[string]any{"multiplex": map[string]any{"enabled": true}}
	}
	db, inbound, inboundPort := setupProductionApplyCore(t, inboundOptions)
	if count := v7b6ProductionTableCount(t, db); count != 25 {
		t.Fatalf("production InitDB tables = %d, want 25", count)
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
	var socksPort int
	if smux {
		socksPort = startApplySmuxClient(t, inboundPort, uuid)
	} else {
		socksPort = iv306aStartClientCore(t, inboundPort, uuid)
	}
	conn := iv306aOpenSocks(t, socksPort, echoPort)
	cycleWaitSession(t, corePtr, name, uint64(row.Id))
	return db, inbound, box, tracker, conn, &row
}

func finalWaitSessions(t *testing.T, tracker *core.SessionTracker, want int) {
	t.Helper()
	if err := finalWaitFor(2*time.Second, fmt.Sprintf("tracker sessions=%d", want), func() bool {
		return len(tracker.Sessions()) == want
	}); err != nil {
		t.Fatalf("%v sessions=%+v", err, tracker.Sessions())
	}
}

func runFinalRealVlessCase(t *testing.T, smux bool) {
	t.Helper()
	restoreOnline := cyclePreserveOnlineProjection(t)
	defer restoreOnline()
	publishOnlineResources(&onlines{})

	const uuid = "f6c2f6c2-06c2-406c-806c-06060606c201"
	name := "final-vless-tcp"
	if smux {
		name = "final-vless-smux"
	}
	db, inbound, _, tracker, conn, row := finalFixture(t, smux, name, uuid)
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
	oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
	if oldInstance == "" {
		t.Fatal("old tracker instance id is empty")
	}
	// Existing durable batch A from real traffic, settled before seal/Stop.
	conn.exchange(t, "a1")
	cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
	sampleA, err := acc.Sample(tracker, db, opts)
	if err != nil || !sampleA.Persisted {
		t.Fatalf("existing batch A sample = %+v err=%v", sampleA, err)
	}
	settledA, err := acc.Settle(tracker, db)
	if err != nil || len(settledA) != 1 || !settledA[0].ACKed || settledA[0].BatchID != sampleA.BatchID {
		t.Fatalf("existing batch A settle = %+v err=%v", settledA, err)
	}
	cycleRequireUsage(t, db, row.Id, 3, 4, "existing batch A")
	cycleRequireHistory(t, db, name, 3, 4, "existing batch A")
	cycleRequireCheckpoint(t, db, oldInstance, sampleA.BatchID, sampleA.Digest, "existing batch A")

	// New unsampled tail B on the same old tracker.
	conn.exchange(t, "b1")
	cycleWaitTrackerUserBytes(t, tracker, name, 6, 8)

	tracker.SealTrafficDrain()
	finalStopCore(t)
	finalWaitSessions(t, tracker, 0)
	finalSetOnlineSentinel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	finalResult, err := acc.RunTrafficFinalSettlement(ctx, tracker, db, opts)
	cancel()
	if err != nil {
		t.Fatalf("final settlement real VLESS take care: %v result=%+v", err, finalResult)
	}
	if !finalResult.Succeeded || !finalResult.Sampled || finalResult.Sample.Instance != oldInstance || finalResult.Sample.BatchID <= sampleA.BatchID {
		t.Fatalf("final settlement result = %+v, want success on old instance beyond batch %d", finalResult, sampleA.BatchID)
	}
	if !finalResult.Drain.Sealed || finalResult.Drain.InFlightTCP != 0 || finalResult.Drain.CompletedTCP != 1 || finalResult.Drain.Unhanded != 0 || finalResult.Drain.UnprovableClosed != 0 || finalResult.Drain.PacketUnsupported != 0 {
		t.Fatalf("final settlement drain status = %+v, want sealed completed TCP=1", finalResult.Drain)
	}
	if corePtr.GetInstance() != nil || corePtr.IsRunning() {
		t.Fatal("final settlement entry restarted or attached core unexpectedly")
	}
	if len(finalResult.Settlements) != 1 {
		t.Fatalf("final settlement settlements = %+v, want one tail settlement", finalResult.Settlements)
	}
	cycleRequireSettled(t, finalResult.Settlements, finalResult.Sample.BatchID, finalResult.Sample.Digest, false, "final tail B")
	cycleRequireUsage(t, db, row.Id, 6, 8, "final tail B")
	cycleRequireHistory(t, db, name, 6, 8, "final tail B")
	tailCheckpoint := cycleRequireCheckpoint(t, db, oldInstance, finalResult.Sample.BatchID, finalResult.Sample.Digest, "final tail B")
	if tailCheckpoint.Status != model.TrafficCheckpointActive {
		t.Fatalf("final checkpoint status = %q, want active (no retire)", tailCheckpoint.Status)
	}
	cycleRequireNoPending(t, acc, tracker, "final tail B")
	ledger := finalLedger(t, acc)
	if ledger.Target == "" || ledger.LastInstance != oldInstance || ledger.LastBatchID != finalResult.Sample.BatchID || ledger.LastDigest != finalResult.Sample.Digest {
		t.Fatalf("final ledger anchor = %+v, want old instance %s batch %d digest %s", ledger, oldInstance, finalResult.Sample.BatchID, finalResult.Sample.Digest)
	}
	if inst, ok := ledger.Instances[oldInstance]; !ok || inst.LastBatchID != finalResult.Sample.BatchID || inst.LastDigest != finalResult.Sample.Digest || inst.Retired {
		t.Fatalf("final ledger instance = %+v ok=%v, want active head at %d", inst, ok, finalResult.Sample.BatchID)
	}
	if tracker.AckTrafficBatch(sampleA.BatchID) || tracker.AckTrafficBatch(finalResult.Sample.BatchID) {
		t.Fatal("final settlement duplicate ACK unexpectedly succeeded")
	}
	finalRequireOnlineSentinel(t, "final tail B must not overwrite online labels")

	// Repeated final call is a new empty tail batch ID (no new bytes), never a
	// business duplicate: usage/history stay 6/8 and the old batch is unchanged.
	repeatCtx, repeatCancel := context.WithTimeout(context.Background(), 5*time.Second)
	repeated, repeatErr := acc.RunTrafficFinalSettlement(repeatCtx, tracker, db, opts)
	repeatCancel()
	if repeatErr != nil {
		t.Fatalf("repeated final settlement: %v result=%+v", repeatErr, repeated)
	}
	if !repeated.Succeeded || !repeated.Sampled || repeated.Sample.Instance != oldInstance ||
		repeated.Sample.BatchID <= finalResult.Sample.BatchID || repeated.Sample.Digest == finalResult.Sample.Digest {
		t.Fatalf("repeated final result = %+v, want distinct empty tail batch beyond %d", repeated, finalResult.Sample.BatchID)
	}
	if len(repeated.Settlements) != 1 {
		t.Fatalf("repeated final settlements = %+v, want one empty tail settlement", repeated.Settlements)
	}
	emptySettled := cycleRequireSettled(t, repeated.Settlements, repeated.Sample.BatchID, repeated.Sample.Digest, false, "repeated empty tail")
	if emptySettled.HistoryRows != 0 {
		t.Fatalf("empty tail history rows = %d, want 0", emptySettled.HistoryRows)
	}
	cycleRequireUsage(t, db, row.Id, 6, 8, "repeated final empty tail")
	cycleRequireHistory(t, db, name, 6, 8, "repeated final empty tail")
	cycleRequireCheckpoint(t, db, oldInstance, repeated.Sample.BatchID, repeated.Sample.Digest, "repeated final empty tail")
	cycleRequireNoPending(t, acc, tracker, "repeated final empty tail")
	ledgerRepeat := finalLedger(t, acc)
	if ledgerRepeat.LastBatchID != repeated.Sample.BatchID || ledgerRepeat.LastDigest != repeated.Sample.Digest || ledgerRepeat.LastInstance != oldInstance {
		t.Fatalf("repeated final ledger anchor = %+v, want batch %d", ledgerRepeat, repeated.Sample.BatchID)
	}
	if tracker.AckTrafficBatch(repeated.Sample.BatchID) || tracker.AckTrafficBatch(finalResult.Sample.BatchID) {
		t.Fatal("repeated final empty tail duplicate ACK succeeded")
	}
	finalRequireOnlineSentinel(t, "repeated final empty tail must not overwrite online labels")
	if finalResult.Drain.Sealed != true || finalResult.Drain.InFlightTCP != 0 || finalResult.Drain.Unhanded != 0 || finalResult.Drain.UnprovableClosed != 0 || finalResult.Drain.PacketUnsupported != 0 {
		t.Fatalf("final drain status = %+v", finalResult.Drain)
	}
	t.Logf("FINAL_REAL_VLESS transport=%s smux=%v instance=%s existing_batch=%d final_batch=%d repeated_empty_batch=%d usage=6/8 history=6/8 ledger_anchor=%d online_sentinel_preserved=true no_retire=true",
		map[bool]string{false: "tcp", true: "smux"}[smux], smux, oldInstance, sampleA.BatchID, finalResult.Sample.BatchID, repeated.Sample.BatchID, ledgerRepeat.LastBatchID)
	_ = inbound
}

func TestTrafficAccountingFinalSettlementRealVlesTcpBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		runFinalRealVlessCase(t, false)
	})
}

func TestTrafficAccountingFinalSettlementRealVlesSmuxBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		runFinalRealVlessCase(t, true)
	})
}

type finalManualContext struct {
	done    chan struct{}
	started chan struct{}
	once    sync.Once
	cancel  func()
}

func newFinalManualContext() *finalManualContext {
	ctx := &finalManualContext{done: make(chan struct{}), started: make(chan struct{})}
	ctx.cancel = func() {
		ctx.once.Do(func() { close(ctx.done) })
	}
	return ctx
}

func (c *finalManualContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *finalManualContext) Done() <-chan struct{} {
	select {
	case <-c.started:
	default:
		close(c.started)
	}
	return c.done
}
func (c *finalManualContext) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}
func (c *finalManualContext) Value(any) any { return nil }

type finalBarrierConn struct {
	N.ExtendedConn
	hit       chan struct{}
	releaseCh chan struct{}
	done      chan struct{}
	hitOnce   sync.Once
	relOnce   sync.Once
	doneOnce  sync.Once
}

func newFinalBarrierConn(base N.ExtendedConn) *finalBarrierConn {
	return &finalBarrierConn{
		ExtendedConn: base,
		hit:          make(chan struct{}),
		releaseCh:    make(chan struct{}),
		done:         make(chan struct{}),
	}
}

func (c *finalBarrierConn) release() {
	c.relOnce.Do(func() { close(c.releaseCh) })
}

func (c *finalBarrierConn) afterDelivery() {
	c.hitOnce.Do(func() {
		close(c.hit)
		<-c.releaseCh
		c.doneOnce.Do(func() { close(c.done) })
	})
}

func (c *finalBarrierConn) Write(p []byte) (int, error) {
	n, err := c.ExtendedConn.Write(p)
	if err == nil {
		c.afterDelivery()
	}
	return n, err
}

func (c *finalBarrierConn) WriteBuffer(buffer *buf.Buffer) error {
	err := c.ExtendedConn.WriteBuffer(buffer)
	if err == nil {
		c.afterDelivery()
	}
	return err
}

func (c *finalBarrierConn) FrontHeadroom() int {
	return N.CalculateFrontHeadroom(c.ExtendedConn)
}
func (c *finalBarrierConn) RearHeadroom() int {
	return N.CalculateRearHeadroom(c.ExtendedConn)
}
func (c *finalBarrierConn) ReaderOverhead() int {
	return N.CalculateReaderOverhead(c.ExtendedConn)
}
func (c *finalBarrierConn) HandshakeSuccess() error {
	return N.ReportHandshakeSuccess(c.ExtendedConn)
}
func (c *finalBarrierConn) HandshakeFailure(err error) error {
	return N.ReportHandshakeFailure(c.ExtendedConn, err)
}
func (c *finalBarrierConn) ConnHandshakeSuccess(conn net.Conn) error {
	return N.ReportConnHandshakeSuccess(c.ExtendedConn, conn)
}

func finalLoopbackPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen final loopback: %v", err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		conn, err := listener.AcceptTCP()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- conn
	}()
	client, err := net.DialTCP("tcp", nil, listener.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatalf("dial final loopback: %v", err)
	}
	select {
	case server := <-accepted:
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		return client, server
	case err := <-acceptErr:
		_ = client.Close()
		t.Fatalf("accept final loopback: %v", err)
	case <-time.After(3 * time.Second):
		_ = client.Close()
		t.Fatalf("final loopback timeout\n%s", finalStack())
	}
	return nil, nil
}

type finalEntryOutcome struct {
	result TrafficAccountingFinalSettlementResult
	err    error
}

const finalIsolatedCleanupCode = 9

func finalIsolatedCleanupFailure(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "FINAL_ISOLATED_CLEANUP_FAILURE "+format+"\n", args...)
	os.Exit(finalIsolatedCleanupCode)
}

func finalRunIsolatedSubprocessTest(t *testing.T, mode string, timeout time.Duration, marker string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	output, waitErr := cycleRunHelperProcess(ctx, mode)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("FINAL_SUBPROCESS mode=%s exceeded hard timeout %s and was killed: %v\n%s", mode, timeout, waitErr, output)
	}
	if waitErr != nil {
		t.Fatalf("FINAL_SUBPROCESS mode=%s failed: %v\n%s", mode, waitErr, output)
	}
	want := cycleExpectedBackendMarkerCount()
	if got := strings.Count(output, marker); got != want {
		t.Fatalf("FINAL_SUBPROCESS mode=%s real business marker %q count=%d, want %d\n%s", mode, marker, got, want, output)
	}
	t.Logf("FINAL_SUBPROCESS mode=%s hard_timeout=%s parent_context_wait_ok=true business_marker_count=%d output:\n%s",
		mode, timeout, strings.Count(output, marker), output)
}

func runFinalIsolatedBothBackends(t *testing.T, scenario func(*testing.T)) {
	t.Helper()
	if !t.Run("sqlite", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		scenario(t)
	}) {
		return
	}
	if !t.Run("postgres", func(t *testing.T) {
		dsn := newTestPostgres(t)
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
		scenario(t)
	}) {
		return
	}
}

type finalGateContextSnapshot struct {
	calls       int
	capturedNil bool
	returns     []error
}

// finalGateContext lets a deterministic test observe one Err() read before a
// target lock: that call captures the real underlying Err (must be nil),
// signals the test, waits on a barrier, and returns only the previously
// captured value (still nil) after the test cancels and releases the barrier.
// Later Err() calls observe the real canceled context.
type finalGateContext struct {
	context.Context
	barrierAt   int
	mu          sync.Mutex
	calls       int
	capturedNil bool
	returns     []error
	observed    chan struct{}
	releaseCh   chan struct{}
	observeOnce sync.Once
	releaseOnce sync.Once
}

func newFinalGateContext(base context.Context, barrierAt int) *finalGateContext {
	return &finalGateContext{
		Context:   base,
		barrierAt: barrierAt,
		observed:  make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
}

func (c *finalGateContext) Err() error {
	c.mu.Lock()
	c.calls++
	call := c.calls
	c.mu.Unlock()
	if call == c.barrierAt {
		captured := c.Context.Err()
		c.mu.Lock()
		c.capturedNil = captured == nil
		c.mu.Unlock()
		c.observeOnce.Do(func() { close(c.observed) })
		<-c.releaseCh
		c.mu.Lock()
		c.returns = append(c.returns, captured)
		c.mu.Unlock()
		return captured
	}
	err := c.Context.Err()
	c.mu.Lock()
	c.returns = append(c.returns, err)
	c.mu.Unlock()
	return err
}

func (c *finalGateContext) releaseBarrier() {
	c.releaseOnce.Do(func() { close(c.releaseCh) })
}

func (c *finalGateContext) snapshot() finalGateContextSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return finalGateContextSnapshot{
		calls:       c.calls,
		capturedNil: c.capturedNil,
		returns:     append([]error(nil), c.returns...),
	}
}

func runFinalWaitCancelRetryScenario(t *testing.T) {
	restoreOnline := cyclePreserveOnlineProjection(t)
	publishOnlineResources(&onlines{})

	const uuid = "f6c2f6c2-06c2-406c-806c-06060606c202"
	const name = "final-wait-retry"
	db, inbound, inboundPort := setupProductionApplyCore(t, nil)
	_ = inboundPort
	row := saveVLESSClientNew(t, name, uuid, []uint{inbound.Id})
	box := corePtr.GetInstance()
	if box == nil || box.SessionTracker() == nil {
		t.Fatal("no production Box/SessionTracker")
	}
	tracker := box.SessionTracker()
	echoPort := iv306aStartEcho(t)
	client, serverRaw := finalLoopbackPair(t)
	barrier := newFinalBarrierConn(singbufio.NewExtendedConn(serverRaw))
	t.Cleanup(func() {
		barrier.release()
		_ = client.Close()
	})
	var onCloseCalls atomic.Int64
	onCloseCh := make(chan error, 1)
	var onCloseOnce sync.Once
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(row.Id), Name: name})
	ctx = core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, uint64(row.Id))
	metadata := adapter.InboundContext{
		Inbound:       inbound.Tag,
		InboundType:   "vless",
		User:          name,
		Source:        M.ParseSocksaddr("127.0.0.1:12345"),
		Destination:   M.ParseSocksaddr(fmt.Sprintf("127.0.0.1:%d", echoPort)),
		Network:       N.NetworkTCP,
		RouteOutbound: "direct",
	}
	corePtr.GetInstance().Router().RouteConnectionEx(ctx, barrier, metadata, func(err error) {
		onCloseOnce.Do(func() {
			onCloseCalls.Add(1)
			select {
			case onCloseCh <- err:
			default:
			}
		})
	})
	if _, err := client.Write([]byte("a1\n")); err != nil {
		t.Fatalf("barrier client write: %v", err)
	}
	barrierHit := false
	barrierDoneCollected := false
	if _, err := cycleAwait(barrier.hit, 3*time.Second, "final barrier hit"); err != nil {
		t.Fatalf("barrier hit: %v\n%s", err, finalStack())
	}
	barrierHit = true
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	reply := make([]byte, 4)
	if _, err := io.ReadFull(client, reply); err != nil || string(reply) != "a1!\n" {
		t.Fatalf("barrier client reply = %q err=%v", reply, err)
	}
	_ = client.SetReadDeadline(time.Time{})
	cycleWaitTrackerUserBytes(t, tracker, name, 3, 0)
	oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
	if oldInstance == "" {
		t.Fatal("old tracker instance empty")
	}
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}

	var manual *finalManualContext
	var entryDone chan finalEntryOutcome
	entryStarted := false
	entryCollected := false
	var probeLockCh chan func()
	var probeErrCh chan error
	probeStarted := false
	probeCollected := false
	cleanupAsync := func() error {
		if manual != nil {
			manual.cancel()
		}
		barrier.release()
		if probeStarted && !probeCollected {
			select {
			case unlock := <-probeLockCh:
				probeCollected = true
				unlock()
			case <-probeErrCh:
				probeCollected = true
			default:
			}
		}
		if entryStarted && !entryCollected {
			timer := time.NewTimer(3 * time.Second)
			select {
			case <-entryDone:
				entryCollected = true
			case <-timer.C:
				timer.Stop()
				return errors.New("manual wait entry goroutine did not join within 3s")
			}
			timer.Stop()
		}
		if probeStarted && !probeCollected {
			timer := time.NewTimer(3 * time.Second)
			select {
			case unlock := <-probeLockCh:
				probeCollected = true
				unlock()
			case <-probeErrCh:
				probeCollected = true
			case <-timer.C:
				timer.Stop()
				return errors.New("lockOp probe goroutine did not join within 3s")
			}
			timer.Stop()
		}
		if barrierHit && !barrierDoneCollected {
			timer := time.NewTimer(3 * time.Second)
			select {
			case <-barrier.done:
				barrierDoneCollected = true
			case <-timer.C:
				timer.Stop()
				return errors.New("held barrier write callback did not finish within 3s")
			}
			timer.Stop()
		}
		return nil
	}
	cleanupDone := false
	defer func() {
		if cleanupDone {
			return
		}
		if err := cleanupAsync(); err != nil {
			finalIsolatedCleanupFailure("wait_retry cleanup: %v\n%s", err, finalStack())
		}
		restoreOnline()
	}()

	tracker.SealTrafficDrain()
	finalStopCore(t)
	_ = client.Close()
	finalWaitSessions(t, tracker, 0)
	status := tracker.TrafficDrainStatus()
	if !status.Sealed || status.InFlightTCP != 1 || status.CompletedTCP != 0 || status.Unhanded != 0 {
		t.Fatalf("held Stop status = %+v, want sealed inflight=1", status)
	}
	finalSetOnlineSentinel()

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled, cancelErr := acc.RunTrafficFinalSettlement(cancelCtx, tracker, db, opts)
	if !errors.Is(cancelErr, context.Canceled) || canceled.Succeeded || canceled.Sampled || len(canceled.Settlements) != 0 || canceled.Drain.InFlightTCP != 1 {
		t.Fatalf("canceled final settlement = result:%+v err:%v, want canceled with no work", canceled, cancelErr)
	}
	finalRequireNoConsumption(t, acc, db, tracker, "canceled final settlement")
	if _, ok := tracker.PendingTrafficBatch(); ok {
		t.Fatal("canceled final settlement sampled/pending batch")
	}

	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	timedOut, timeoutErr := acc.RunTrafficFinalSettlement(timeoutCtx, tracker, db, opts)
	timeoutCancel()
	if !errors.Is(timeoutErr, context.DeadlineExceeded) || timedOut.Succeeded || timedOut.Sampled || len(timedOut.Settlements) != 0 || timedOut.Drain.InFlightTCP != 1 {
		t.Fatalf("timed-out final settlement = result:%+v err:%v, want deadline with no work", timedOut, timeoutErr)
	}
	finalRequireNoConsumption(t, acc, db, tracker, "timed-out final settlement")

	// While entry waits on WaitTrafficDrain it must not hold reset boundary,
	// opMu or spool flock. A manual context signals entry into the wait select;
	// all failures cancel/release/join before the isolated child exits.
	manual = newFinalManualContext()
	entryDone = make(chan finalEntryOutcome, 1)
	entryStarted = true
	go func() {
		res, err := acc.RunTrafficFinalSettlement(manual, tracker, db, opts)
		entryDone <- finalEntryOutcome{result: res, err: err}
	}()
	if _, err := cycleAwait(manual.started, 2*time.Second, "manual wait entered"); err != nil {
		t.Fatalf("entry did not enter WaitTrafficDrain: %v\n%s", err, finalStack())
	}
	if !trafficAccountingResetMu.TryLock() {
		t.Fatalf("entry held trafficAccountingResetMu while waiting\n%s", finalStack())
	}
	trafficAccountingResetMu.Unlock()
	if !acc.opMu.TryLock() {
		t.Fatalf("entry held opMu while waiting\n%s", finalStack())
	}
	acc.opMu.Unlock()
	probeLockCh = make(chan func(), 1)
	probeErrCh = make(chan error, 1)
	probeStarted = true
	go func() {
		unlock, err := acc.lockOp()
		if err != nil {
			probeErrCh <- err
			return
		}
		probeLockCh <- unlock
	}()
	probeTimer := time.NewTimer(500 * time.Millisecond)
	select {
	case unlock := <-probeLockCh:
		probeTimer.Stop()
		probeCollected = true
		unlock()
	case err := <-probeErrCh:
		probeTimer.Stop()
		probeCollected = true
		t.Fatalf("probe lockOp while entry waiting: %v", err)
	case <-probeTimer.C:
		t.Fatalf("lockOp probe did not return while entry waiting (entry must not hold spool/opMu)\n%s", finalStack())
	}
	manual.cancel()
	waitOut, err := cycleAwait(entryDone, 2*time.Second, "manual cancel entry return")
	if err != nil {
		t.Fatalf("manual cancel entry return: %v\n%s", err, finalStack())
	}
	entryCollected = true
	if !errors.Is(waitOut.err, context.Canceled) || waitOut.result.Succeeded || waitOut.result.Sampled || len(waitOut.result.Settlements) != 0 {
		t.Fatalf("manual canceled entry = result:%+v err:%v", waitOut.result, waitOut.err)
	}
	finalRequireNoConsumption(t, acc, db, tracker, "manual canceled final settlement")

	// Release the held write and retry: the same old tracker completes the
	// waiting lease and the final settlement bills the real byte counts once.
	barrier.release()
	if _, err := cycleAwait(barrier.done, 3*time.Second, "barrier release"); err != nil {
		t.Fatalf("barrier done: %v\n%s", err, finalStack())
	}
	barrierDoneCollected = true
	retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
	res, err := acc.RunTrafficFinalSettlement(retryCtx, tracker, db, opts)
	retryCancel()
	if err != nil {
		t.Fatalf("retry final settlement: %v result=%+v", err, res)
	}
	if !res.Succeeded || !res.Sampled || res.Sample.Instance != oldInstance || len(res.Settlements) != 1 || !res.Drain.Sealed || res.Drain.InFlightTCP != 0 || res.Drain.CompletedTCP != 1 {
		t.Fatalf("retry final result = %+v drain=%+v", res, res.Drain)
	}
	if corePtr.GetInstance() != nil || corePtr.IsRunning() {
		t.Fatal("final settlement retry restarted or attached core unexpectedly")
	}
	cycleRequireSettled(t, res.Settlements, res.Sample.BatchID, res.Sample.Digest, false, "retry final tail")
	cycleRequireUsage(t, db, row.Id, 3, 4, "retry final tail")
	cycleRequireHistory(t, db, name, 3, 4, "retry final tail")
	cycleRequireCheckpoint(t, db, oldInstance, res.Sample.BatchID, res.Sample.Digest, "retry final tail")
	cycleRequireNoPending(t, acc, tracker, "retry final tail")
	finalRequireOnlineSentinel(t, "retry final tail must not overwrite online labels")
	if err := finalWaitFor(2*time.Second, "original onClose once", func() bool { return onCloseCalls.Load() == 1 }); err != nil {
		t.Fatalf("onClose count: %v", err)
	}
	if _, err := cycleAwait(onCloseCh, time.Second, "onClose delivered"); err != nil {
		t.Fatalf("onClose deliver: %v", err)
	}
	if err := cleanupAsync(); err != nil {
		finalIsolatedCleanupFailure("wait_retry final cleanup: %v", err)
	}
	cleanupDone = true
	restoreOnline()
	t.Logf("FINAL_WAIT_RETRY canceled_no_work=true timed_out_no_work=true locks_free_during_wait=true retry_batch=%d usage=3/4 history=3/4 completed_tcp=1 online_sentinel_preserved=true",
		res.Sample.BatchID)
}

func TestTrafficAccountingFinalSettlementWaitCancelRetryBothBackends(t *testing.T) {
	finalRunIsolatedSubprocessTest(t, "final_wait_cancel_retry", 30*time.Second, "FINAL_WAIT_RETRY ")
}

func finalTCPMetadata() adapter.InboundContext {
	return adapter.InboundContext{
		Inbound:       "final-in",
		InboundType:   "vless",
		User:          "alice",
		Source:        M.ParseSocksaddr("127.0.0.1:12345"),
		Destination:   M.ParseSocksaddr("127.0.0.1:443"),
		Network:       N.NetworkTCP,
		RouteOutbound: "direct",
	}
}

func finalUDPMetadata() adapter.InboundContext {
	return adapter.InboundContext{
		Inbound:       "final-udp",
		User:          "alice",
		Source:        M.ParseSocksaddr("127.0.0.1:12345"),
		Destination:   M.ParseSocksaddr("127.0.0.1:53"),
		Network:       N.NetworkUDP,
		RouteOutbound: "direct",
	}
}

func finalStandaloneCtx() context.Context {
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: 42, Name: "alice"})
	return core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, 42)
}

func finalRequireCheckpointMissing(t *testing.T, db *gorm.DB, tracker *core.SessionTracker, label string) {
	t.Helper()
	instance := tracker.UserRuntimeSnapshot(nil).Instance
	cp, err := database.LoadTrafficCheckpoint(db, instance, false)
	if err != nil {
		t.Fatalf("%s LoadTrafficCheckpoint: %v", label, err)
	}
	if cp.Exists {
		t.Fatalf("%s checkpoint unexpectedly exists: %+v", label, cp)
	}
}

func TestTrafficAccountingFinalSettlementRejectionsBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})
		db, _, _ := setupProductionApplyCore(t, nil)
		finalSetOnlineSentinel()
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}

		t.Run("nil_tracker", func(t *testing.T) {
			finalSetOnlineSentinel()
			acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
			if err != nil {
				t.Fatal(err)
			}
			res, err := acc.RunTrafficFinalSettlement(context.Background(), nil, db, opts)
			if err == nil || res.Succeeded || res.Sampled || len(res.Settlements) != 0 {
				t.Fatalf("nil tracker result=%+v err=%v", res, err)
			}
			finalRequireNoConsumption(t, acc, db, nil, "nil tracker")
		})

		t.Run("nil_context", func(t *testing.T) {
			finalSetOnlineSentinel()
			acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
			if err != nil {
				t.Fatal(err)
			}
			tracker := core.NewSessionTracker()
			res, err := acc.RunTrafficFinalSettlement(nil, tracker, db, opts)
			if err == nil || res.Succeeded || res.Sampled || len(res.Settlements) != 0 {
				t.Fatalf("nil context result=%+v err=%v", res, err)
			}
			finalRequireNoConsumption(t, acc, db, tracker, "nil context")
		})

		t.Run("nil_db", func(t *testing.T) {
			finalSetOnlineSentinel()
			acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
			if err != nil {
				t.Fatal(err)
			}
			tracker := core.NewSessionTracker()
			res, err := acc.RunTrafficFinalSettlement(context.Background(), tracker, nil, opts)
			if !errors.Is(err, ErrTrafficDatabaseUnavailable) || res.Succeeded || res.Sampled || len(res.Settlements) != 0 {
				t.Fatalf("nil db result=%+v err=%v, want ErrTrafficDatabaseUnavailable", res, err)
			}
			finalRequireNoConsumption(t, acc, db, tracker, "nil db")
		})

		t.Run("unsealed", func(t *testing.T) {
			finalSetOnlineSentinel()
			acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
			if err != nil {
				t.Fatal(err)
			}
			tracker := core.NewSessionTracker()
			res, err := acc.RunTrafficFinalSettlement(context.Background(), tracker, db, opts)
			if !errors.Is(err, core.ErrTrafficDrainNotSealed) || res.Succeeded || res.Sampled || len(res.Settlements) != 0 || res.Drain.Sealed {
				t.Fatalf("unsealed result=%+v err=%v, want ErrTrafficDrainNotSealed", res, err)
			}
			finalRequireNoConsumption(t, acc, db, tracker, "unsealed")
			finalRequireCheckpointMissing(t, db, tracker, "unsealed")
		})

		t.Run("unhanded_timeout", func(t *testing.T) {
			finalSetOnlineSentinel()
			acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
			if err != nil {
				t.Fatal(err)
			}
			tracker := core.NewSessionTracker()
			client, server := net.Pipe()
			t.Cleanup(func() {
				_ = client.Close()
				_ = server.Close()
			})
			tracked := tracker.RoutedConnection(finalStandaloneCtx(), server, finalTCPMetadata(), nil, nil)
			tracker.SealTrafficDrain()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			res, err := acc.RunTrafficFinalSettlement(ctx, tracker, db, opts)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || res.Succeeded || res.Sampled || len(res.Settlements) != 0 || res.Drain.Unhanded != 1 || res.Drain.InFlightTCP != 0 {
				t.Fatalf("unhanded result=%+v err=%v, want timeout with Unhanded=1", res, err)
			}
			finalRequireNoConsumption(t, acc, db, tracker, "unhanded")
			finalRequireCheckpointMissing(t, db, tracker, "unhanded")
			_ = tracked.Close()
		})

		t.Run("unprovable_closed", func(t *testing.T) {
			finalSetOnlineSentinel()
			acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
			if err != nil {
				t.Fatal(err)
			}
			tracker := core.NewSessionTracker()
			client, server := net.Pipe()
			t.Cleanup(func() {
				_ = client.Close()
				_ = server.Close()
			})
			tracked := tracker.RoutedConnection(finalStandaloneCtx(), server, finalTCPMetadata(), nil, nil)
			if err := tracked.Close(); err != nil {
				t.Fatalf("close unprovable tracked: %v", err)
			}
			tracker.SealTrafficDrain()
			res, err := acc.RunTrafficFinalSettlement(context.Background(), tracker, db, opts)
			if !errors.Is(err, core.ErrTrafficDrainUnprovable) || res.Succeeded || res.Sampled || len(res.Settlements) != 0 || res.Drain.UnprovableClosed != 1 {
				t.Fatalf("unprovable result=%+v err=%v, want ErrTrafficDrainUnprovable", res, err)
			}
			finalRequireNoConsumption(t, acc, db, tracker, "unprovable")
			finalRequireCheckpointMissing(t, db, tracker, "unprovable")
		})

		t.Run("packet_unsupported", func(t *testing.T) {
			finalSetOnlineSentinel()
			acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
			if err != nil {
				t.Fatal(err)
			}
			tracker := core.NewSessionTracker()
			raw, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen packet: %v", err)
			}
			t.Cleanup(func() { _ = raw.Close() })
			packetConn := singbufio.NewPacketConn(raw)
			tracked := tracker.RoutedPacketConnection(finalStandaloneCtx(), packetConn, finalUDPMetadata(), nil, nil)
			if err := tracked.Close(); err != nil {
				t.Fatalf("close packet tracked: %v", err)
			}
			tracker.SealTrafficDrain()
			res, err := acc.RunTrafficFinalSettlement(context.Background(), tracker, db, opts)
			if !errors.Is(err, core.ErrTrafficDrainPacketUnsupported) || res.Succeeded || res.Sampled || len(res.Settlements) != 0 || res.Drain.PacketUnsupported != 1 {
				t.Fatalf("packet result=%+v err=%v, want ErrTrafficDrainPacketUnsupported", res, err)
			}
			finalRequireNoConsumption(t, acc, db, tracker, "packet")
			finalRequireCheckpointMissing(t, db, tracker, "packet")
		})
	})
}

func finalRequireNoPendingAndLedger(t *testing.T, acc *TrafficAccounting, tracker *core.SessionTracker, label string) {
	t.Helper()
	cycleRequireNoPending(t, acc, tracker, label)
}

func TestTrafficAccountingFinalSettlementMemoryPendingBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c203"
		const name = "final-memory-pending"
		db, inbound, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		_ = inbound
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		tracker.SealTrafficDrain()
		finalStopCore(t)
		finalWaitSessions(t, tracker, 0)
		finalSetOnlineSentinel()

		sentinel := errors.New("injected final spool write failure")
		prevWrite := trafficAccountingSpoolWriteHook
		t.Cleanup(func() { trafficAccountingSpoolWriteHook = prevWrite })
		trafficAccountingSpoolWriteHook = func() error { return sentinel }
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		failed, failErr := acc.RunTrafficFinalSettlement(ctx, tracker, db, opts)
		cancel()
		trafficAccountingSpoolWriteHook = prevWrite
		if !errors.Is(failErr, sentinel) {
			t.Fatalf("memory pending final settlement err = %v, want injected sentinel", failErr)
		}
		if failed.Succeeded || failed.Sampled || len(failed.Settlements) != 0 {
			t.Fatalf("memory pending failed result = %+v", failed)
		}
		pendingA, ok := tracker.PendingTrafficBatch()
		if !ok {
			t.Fatal("memory pending batch A was lost after spool write failure")
		}
		if up, down := iv306aBatchSum(pendingA, uint64(row.Id)); up != 3 || down != 4 {
			t.Fatalf("memory pending A bytes = %d/%d, want 3/4", up, down)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatalf("memory pending failed write left %d spool entries, want 0", spoolEntryCount(t, acc))
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "memory pending failed")
		cycleRequireHistory(t, db, name, 0, 0, "memory pending failed")
		failedCP, cpErr := database.LoadTrafficCheckpoint(db, oldInstance, false)
		if cpErr != nil {
			t.Fatalf("memory pending failed LoadTrafficCheckpoint: %v", cpErr)
		}
		if failedCP.Exists && (failedCP.LastBatchID != 0 || failedCP.LastDigest != "" || failedCP.Status != model.TrafficCheckpointActive) {
			t.Fatalf("memory pending failed checkpoint advanced/retired: %+v", failedCP)
		}
		ledger := finalLedger(t, acc)
		if ledger.LastBatchID != 0 || len(ledger.Instances) != 0 || ledger.BlockedReason != "" {
			t.Fatalf("memory pending failure mutated durable progress: %+v", ledger)
		}
		finalRequireOnlineSentinel(t, "memory pending failure")

		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		retried, err := acc.RunTrafficFinalSettlement(retryCtx, tracker, db, opts)
		retryCancel()
		if err != nil {
			t.Fatalf("memory pending retry final settlement: %v result=%+v", err, retried)
		}
		if !retried.Succeeded || !retried.Sampled || len(retried.Settlements) != 2 || retried.Sample.Instance != oldInstance {
			t.Fatalf("memory pending retry result = %+v", retried)
		}
		cycleRequireSettled(t, retried.Settlements, pendingA.ID, trafficBatchDigest(pendingA), false, "memory pending A recovery")
		cycleRequireSettled(t, retried.Settlements, retried.Sample.BatchID, retried.Sample.Digest, false, "memory pending empty tail")
		if retried.Sample.BatchID <= pendingA.ID {
			t.Fatalf("retry tail batch %d did not advance beyond pending A %d", retried.Sample.BatchID, pendingA.ID)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "memory pending recovery")
		cycleRequireHistory(t, db, name, 3, 4, "memory pending recovery")
		cycleRequireCheckpoint(t, db, oldInstance, retried.Sample.BatchID, retried.Sample.Digest, "memory pending recovery")
		finalRequireNoPendingAndLedger(t, acc, tracker, "memory pending recovery")
		finalRequireOnlineSentinel(t, "memory pending recovery")
		ledger = finalLedger(t, acc)
		if ledger.LastBatchID != retried.Sample.BatchID || ledger.LastDigest != retried.Sample.Digest || ledger.LastInstance != oldInstance {
			t.Fatalf("memory pending recovery ledger = %+v", ledger)
		}
		if tracker.AckTrafficBatch(pendingA.ID) || tracker.AckTrafficBatch(retried.Sample.BatchID) {
			t.Fatal("memory pending recovery duplicate ACK succeeded")
		}
		t.Logf("FINAL_MEMORY_PENDING write_failed_preserved=true memory_batch=%d tail_batch=%d usage=3/4 history=3/4 online_sentinel_preserved=true no_retire=true",
			pendingA.ID, retried.Sample.BatchID)
	})
}

func TestTrafficAccountingFinalSettlementPostCommitACKLossBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c204"
		const name = "final-ack-loss"
		db, inbound, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		_ = inbound
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		sampleA, err := acc.Sample(tracker, db, opts)
		if err != nil || !sampleA.Persisted {
			t.Fatalf("final ack-loss existing sample A = %+v err=%v", sampleA, err)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatalf("existing pending spool entries = %d, want 1", spoolEntryCount(t, acc))
		}
		conn.exchange(t, "b1")
		cycleWaitTrackerUserBytes(t, tracker, name, 6, 8)
		tracker.SealTrafficDrain()
		finalStopCore(t)
		finalWaitSessions(t, tracker, 0)
		finalSetOnlineSentinel()

		sentinel := errors.New("injected final post-commit report loss")
		prevHook := trafficAccountingAfterCommitHook
		t.Cleanup(func() { trafficAccountingAfterCommitHook = prevHook })
		trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error { return sentinel }
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		failed, failErr := acc.RunTrafficFinalSettlement(ctx, tracker, db, opts)
		cancel()
		trafficAccountingAfterCommitHook = prevHook
		if !errors.Is(failErr, sentinel) || failed.Succeeded || failed.Sampled || len(failed.Settlements) != 0 {
			t.Fatalf("post-commit loss result = %+v err=%v, want sentinel with observable no-complete result", failed, failErr)
		}
		// The transaction actually committed A even though the callback failed.
		cycleRequireUsage(t, db, row.Id, 3, 4, "post-commit loss committed A")
		cycleRequireHistory(t, db, name, 3, 4, "post-commit loss committed A")
		cycleRequireCheckpoint(t, db, oldInstance, sampleA.BatchID, sampleA.Digest, "post-commit loss committed A")
		if spoolEntryCount(t, acc) != 1 {
			t.Fatalf("post-commit loss spool entries = %d, want 1", spoolEntryCount(t, acc))
		}
		if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.ID != sampleA.BatchID {
			t.Fatalf("post-commit loss pending = %+v ok=%v, want A %d", pending, ok, sampleA.BatchID)
		}
		finalRequireOnlineSentinel(t, "post-commit loss failure")

		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		retried, err := acc.RunTrafficFinalSettlement(retryCtx, tracker, db, opts)
		retryCancel()
		if err != nil {
			t.Fatalf("post-commit loss retry: %v result=%+v", err, retried)
		}
		if !retried.Succeeded || !retried.Sampled || len(retried.Settlements) != 2 || retried.Sample.Instance != oldInstance {
			t.Fatalf("post-commit loss retry result = %+v", retried)
		}
		committedA := cycleRequireSettled(t, retried.Settlements, sampleA.BatchID, sampleA.Digest, true, "post-commit loss A replay")
		if committedA.Usage.ChangedClients != 0 || committedA.HistoryRows != 0 {
			t.Fatalf("post-commit A replay re-applied accounting: %+v", committedA)
		}
		cycleRequireSettled(t, retried.Settlements, retried.Sample.BatchID, retried.Sample.Digest, false, "post-commit loss tail B")
		if retried.Sample.BatchID <= sampleA.BatchID {
			t.Fatalf("retry tail B batch %d did not advance beyond A %d", retried.Sample.BatchID, sampleA.BatchID)
		}
		cycleRequireUsage(t, db, row.Id, 6, 8, "post-commit loss recovery")
		cycleRequireHistory(t, db, name, 6, 8, "post-commit loss recovery")
		cycleRequireCheckpoint(t, db, oldInstance, retried.Sample.BatchID, retried.Sample.Digest, "post-commit loss recovery")
		finalRequireNoPendingAndLedger(t, acc, tracker, "post-commit loss recovery")
		finalRequireOnlineSentinel(t, "post-commit loss recovery")
		ledger := finalLedger(t, acc)
		if ledger.LastBatchID != retried.Sample.BatchID || ledger.LastDigest != retried.Sample.Digest {
			t.Fatalf("post-commit loss ledger = %+v", ledger)
		}
		if tracker.AckTrafficBatch(sampleA.BatchID) || tracker.AckTrafficBatch(retried.Sample.BatchID) {
			t.Fatal("post-commit loss duplicate ACK succeeded")
		}
		t.Logf("FINAL_ACK_LOSS committed_before_error=true ack_replayed_without_recount=true tail=%d usage=6/8 history=6/8 online_sentinel_preserved=true no_retire=true",
			retried.Sample.BatchID)
	})
}

func TestTrafficAccountingFinalSettlementPartialProgressBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c205"
		const name = "final-partial-progress"
		db, inbound, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		_ = inbound
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		sampleA, err := acc.Sample(tracker, db, opts)
		if err != nil || !sampleA.Persisted {
			t.Fatalf("partial progress existing sample A = %+v err=%v", sampleA, err)
		}
		conn.exchange(t, "b1")
		cycleWaitTrackerUserBytes(t, tracker, name, 6, 8)
		tracker.SealTrafficDrain()
		finalStopCore(t)
		finalWaitSessions(t, tracker, 0)
		finalSetOnlineSentinel()

		sentinel := errors.New("injected final tail B apply failure")
		prevHook := trafficAccountingAfterApplyHook
		t.Cleanup(func() { trafficAccountingAfterApplyHook = prevHook })
		trafficAccountingAfterApplyHook = func(entry *trafficSpoolEntry) error {
			if entry.BatchID != sampleA.BatchID {
				return sentinel
			}
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		partial, partialErr := acc.RunTrafficFinalSettlement(ctx, tracker, db, opts)
		cancel()
		trafficAccountingAfterApplyHook = prevHook
		if !errors.Is(partialErr, sentinel) || partial.Succeeded {
			t.Fatalf("partial progress result = %+v err=%v, want sentinel failure", partial, partialErr)
		}
		if !partial.Sampled || partial.Sample.Instance != oldInstance || partial.Sample.BatchID <= sampleA.BatchID || len(partial.Settlements) != 1 {
			t.Fatalf("partial progress result = %+v, want A settlement progress and B sample", partial)
		}
		cycleRequireSettled(t, partial.Settlements, sampleA.BatchID, sampleA.Digest, false, "partial progress settled A")
		cycleRequireUsage(t, db, row.Id, 3, 4, "partial progress A")
		cycleRequireHistory(t, db, name, 3, 4, "partial progress A")
		cycleRequireCheckpoint(t, db, oldInstance, sampleA.BatchID, sampleA.Digest, "partial progress A")
		if spoolEntryCount(t, acc) != 1 {
			t.Fatalf("partial progress spool entries = %d, want 1 (B)", spoolEntryCount(t, acc))
		}
		pendingB, ok := tracker.PendingTrafficBatch()
		if !ok || pendingB.ID != partial.Sample.BatchID {
			t.Fatalf("partial progress pending B = %+v ok=%v, want sample %d", pendingB, ok, partial.Sample.BatchID)
		}
		ledger := finalLedger(t, acc)
		if ledger.LastBatchID != sampleA.BatchID || ledger.LastDigest != sampleA.Digest || ledger.BlockedReason != "" {
			t.Fatalf("partial progress ledger = %+v, want anchor A %d", ledger, sampleA.BatchID)
		}
		finalRequireOnlineSentinel(t, "partial progress failure")

		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		retried, err := acc.RunTrafficFinalSettlement(retryCtx, tracker, db, opts)
		retryCancel()
		if err != nil {
			t.Fatalf("partial progress retry: %v result=%+v", err, retried)
		}
		if !retried.Succeeded || !retried.Sampled || retried.Sample.Instance != oldInstance || len(retried.Settlements) != 2 {
			t.Fatalf("partial progress retry result = %+v", retried)
		}
		cycleRequireSettled(t, retried.Settlements, pendingB.ID, trafficBatchDigest(pendingB), false, "partial progress retry B")
		cycleRequireSettled(t, retried.Settlements, retried.Sample.BatchID, retried.Sample.Digest, false, "partial progress retry empty tail")
		if retried.Sample.BatchID <= pendingB.ID {
			t.Fatalf("partial retry tail %d did not advance beyond B %d", retried.Sample.BatchID, pendingB.ID)
		}
		cycleRequireUsage(t, db, row.Id, 6, 8, "partial progress retry")
		cycleRequireHistory(t, db, name, 6, 8, "partial progress retry")
		cycleRequireCheckpoint(t, db, oldInstance, retried.Sample.BatchID, retried.Sample.Digest, "partial progress retry")
		finalRequireNoPendingAndLedger(t, acc, tracker, "partial progress retry")
		finalRequireOnlineSentinel(t, "partial progress retry")
		if tracker.AckTrafficBatch(sampleA.BatchID) || tracker.AckTrafficBatch(pendingB.ID) || tracker.AckTrafficBatch(retried.Sample.BatchID) {
			t.Fatal("partial progress duplicate ACK succeeded")
		}
		t.Logf("FINAL_PARTIAL_PROGRESS settled_A=%d failed_B=%d pending_B_preserved=true retry_tail=%d usage=6/8 history=6/8 online_sentinel_preserved=true no_retire=true",
			sampleA.BatchID, partial.Sample.BatchID, retried.Sample.BatchID)
	})
}

func TestTrafficAccountingFinalSettlementTargetMismatchBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c206"
		const name = "final-target-mismatch"
		db, inbound, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		_ = inbound
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		sampleA, err := acc.Sample(tracker, db, opts)
		if err != nil || !sampleA.Persisted {
			t.Fatalf("target mismatch sample A = %+v err=%v", sampleA, err)
		}
		settledA, err := acc.Settle(tracker, db)
		if err != nil || len(settledA) != 1 || !settledA[0].ACKed {
			t.Fatalf("target mismatch settle A = %+v err=%v", settledA, err)
		}
		conn.exchange(t, "b1")
		cycleWaitTrackerUserBytes(t, tracker, name, 6, 8)
		tracker.SealTrafficDrain()
		finalStopCore(t)
		finalWaitSessions(t, tracker, 0)
		finalSetOnlineSentinel()

		otherDB := cycleOpenOtherDatabase(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		res, err := acc.RunTrafficFinalSettlement(ctx, tracker, otherDB, opts)
		cancel()
		if !errors.Is(err, ErrTrafficTargetMismatch) || res.Succeeded || res.Sampled || len(res.Settlements) != 0 {
			t.Fatalf("target mismatch result = %+v err=%v, want ErrTrafficTargetMismatch with no sample", res, err)
		}
		// The tail cut was read into tracker pending before target refusal, but
		// nothing was persisted, applied, ACKed or retired on either database.
		if spoolEntryCount(t, acc) != 0 {
			t.Fatalf("target mismatch spool entries = %d, want 0", spoolEntryCount(t, acc))
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "target mismatch original DB")
		cycleRequireHistory(t, db, name, 3, 4, "target mismatch original DB")
		cycleRequireCheckpoint(t, db, oldInstance, sampleA.BatchID, sampleA.Digest, "target mismatch original DB")
		ledger := finalLedger(t, acc)
		if ledger.LastBatchID != sampleA.BatchID || ledger.LastDigest != sampleA.Digest || ledger.BlockedReason != "" {
			t.Fatalf("target mismatch ledger = %+v, want unchanged anchor A %d", ledger, sampleA.BatchID)
		}
		var otherStats, otherUsage, otherCP int64
		if err := otherDB.Model(&model.Stats{}).Count(&otherStats).Error; err != nil {
			t.Fatal(err)
		}
		if err := otherDB.Raw(`SELECT COALESCE(SUM(total_up),0)+COALESCE(SUM(total_down),0) FROM client_usage`).Scan(&otherUsage).Error; err != nil {
			t.Fatal(err)
		}
		if err := otherDB.Model(&model.TrafficCheckpoint{}).Count(&otherCP).Error; err != nil {
			t.Fatal(err)
		}
		if otherStats != 0 || otherUsage != 0 || otherCP != 0 {
			t.Fatalf("target mismatch wrote other DB: stats=%d usage=%d checkpoints=%d", otherStats, otherUsage, otherCP)
		}
		finalRequireOnlineSentinel(t, "target mismatch")

		// Retrying against the owning original DB preserves and settles pending B
		// plus an empty tail without recounting A.
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		retried, err := acc.RunTrafficFinalSettlement(retryCtx, tracker, db, opts)
		retryCancel()
		if err != nil {
			t.Fatalf("target mismatch retry on original DB: %v result=%+v", err, retried)
		}
		if !retried.Succeeded || !retried.Sampled || retried.Sample.Instance != oldInstance || len(retried.Settlements) != 2 {
			t.Fatalf("target mismatch retry result = %+v", retried)
		}
		cycleRequireUsage(t, db, row.Id, 6, 8, "target mismatch retry")
		cycleRequireHistory(t, db, name, 6, 8, "target mismatch retry")
		cycleRequireCheckpoint(t, db, oldInstance, retried.Sample.BatchID, retried.Sample.Digest, "target mismatch retry")
		finalRequireNoPendingAndLedger(t, acc, tracker, "target mismatch retry")
		finalRequireOnlineSentinel(t, "target mismatch retry")
		t.Logf("FINAL_TARGET_MISMATCH rejected_no_sample_no_ack=true other_db_empty=true retry_tail=%d usage=6/8 history=6/8 online_sentinel_preserved=true",
			retried.Sample.BatchID)
	})
}

func TestTrafficAccountingFinalSettlementHistoryDisabledBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c207"
		const name = "final-history-off"
		db, inbound, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		_ = inbound
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		tracker.SealTrafficDrain()
		finalStopCore(t)
		finalWaitSessions(t, tracker, 0)
		finalSetOnlineSentinel()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		res, err := acc.RunTrafficFinalSettlement(ctx, tracker, db, opts)
		cancel()
		if err != nil {
			t.Fatalf("history-disabled final settlement: %v result=%+v", err, res)
		}
		if !res.Succeeded || !res.Sampled || res.Sample.Instance != oldInstance || len(res.Settlements) != 1 {
			t.Fatalf("history-disabled result = %+v", res)
		}
		settled := cycleRequireSettled(t, res.Settlements, res.Sample.BatchID, res.Sample.Digest, false, "history disabled tail")
		if settled.EnableTraffic || settled.HistoryRows != 0 {
			t.Fatalf("history-disabled settlement = %+v, want no history rows", settled)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "history disabled")
		cycleRequireHistory(t, db, name, 0, 0, "history disabled")
		cycleRequireCheckpoint(t, db, oldInstance, res.Sample.BatchID, res.Sample.Digest, "history disabled")
		finalRequireNoPendingAndLedger(t, acc, tracker, "history disabled")
		finalRequireOnlineSentinel(t, "history disabled")
		var statsCount int64
		if err := db.Model(&model.Stats{}).Count(&statsCount).Error; err != nil || statsCount != 0 {
			t.Fatalf("history-disabled stats count = %d err=%v, want 0", statsCount, err)
		}
		if tracker.AckTrafficBatch(res.Sample.BatchID) {
			t.Fatal("history-disabled duplicate ACK succeeded")
		}
		t.Logf("FINAL_HISTORY_DISABLED usage=3/4 history=0 stats_rows=0 batch=%d online_sentinel_preserved=true no_retire=true", res.Sample.BatchID)
	})
}

func TestTrafficAccountingFinalSettlementRestoredSnapshotBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c208"
		const name = "final-restored-snapshot"
		db, inbound, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		_ = inbound
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		sampleA, err := acc.Sample(tracker, db, opts)
		if err != nil || !sampleA.Persisted {
			t.Fatalf("restore sample A = %+v err=%v", sampleA, err)
		}
		settledA, err := acc.Settle(tracker, db)
		if err != nil || len(settledA) != 1 || !settledA[0].ACKed {
			t.Fatalf("restore settle A = %+v err=%v", settledA, err)
		}
		backupPath := filepath.Join(t.TempDir(), "final-backup.suibak")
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
		if manifest.SchemaLayout != "s-ui-23" {
			t.Fatalf("backup layout = %q, want s-ui-23", manifest.SchemaLayout)
		}
		inspected, err := database.InspectBackup(backupPath)
		if err != nil || inspected.SchemaLayout != "s-ui-23" {
			t.Fatalf("InspectBackup layout=%q err=%v", inspected.SchemaLayout, err)
		}

		conn.exchange(t, "a2")
		cycleWaitTrackerUserBytes(t, tracker, name, 6, 8)
		sampleB, err := acc.Sample(tracker, db, opts)
		if err != nil || !sampleB.Persisted {
			t.Fatalf("restore sample B = %+v err=%v", sampleB, err)
		}
		settledB, err := acc.Settle(tracker, db)
		if err != nil || len(settledB) != 1 || !settledB[0].ACKed {
			t.Fatalf("restore settle B = %+v err=%v", settledB, err)
		}
		cycleRequireUsage(t, db, row.Id, 6, 8, "restore pre-backup B")
		cycleRequireHistory(t, db, name, 6, 8, "restore pre-backup B")

		conn.exchange(t, "a3")
		cycleWaitTrackerUserBytes(t, tracker, name, 9, 12)
		sampleC, err := acc.Sample(tracker, db, opts)
		if err != nil || !sampleC.Persisted {
			t.Fatalf("restore sample C = %+v err=%v", sampleC, err)
		}
		tracker.SealTrafficDrain()
		finalStopCore(t)
		finalWaitSessions(t, tracker, 0)
		finalSetOnlineSentinel()
		if _, err := database.RestoreBackupConfirmed(backupPath, inspected); err != nil {
			t.Fatalf("RestoreBackupConfirmed: %v", err)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "restored backup A")
		cycleRequireHistory(t, db, name, 3, 4, "restored backup A")
		cycleRequireCheckpoint(t, db, oldInstance, sampleA.BatchID, sampleA.Digest, "restored backup A")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		res, err := acc.RunTrafficFinalSettlement(ctx, tracker, db, opts)
		cancel()
		if err == nil || res.Succeeded || res.Sampled || len(res.Settlements) != 0 {
			t.Fatalf("restored snapshot result = %+v err=%v, want refusal", res, err)
		}
		if !errors.Is(err, ErrTrafficRestoredSnapshot) {
			t.Fatalf("restored snapshot err = %v, want ErrTrafficRestoredSnapshot", err)
		}
		var qerr *TrafficQuarantineError
		if !errors.As(err, &qerr) || qerr.Reason != "restored_snapshot" {
			t.Fatalf("restored snapshot err = %v, want restored_snapshot quarantine", err)
		}
		if spoolEntryCount(t, acc) != 0 || quarantineCount(t, acc.spool.quarantineDir) != 1 {
			t.Fatalf("restored snapshot spool=%d quarantine=%d, want 0/1", spoolEntryCount(t, acc), quarantineCount(t, acc.spool.quarantineDir))
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "restored snapshot unchanged")
		cycleRequireHistory(t, db, name, 3, 4, "restored snapshot unchanged")
		cycleRequireCheckpoint(t, db, oldInstance, sampleA.BatchID, sampleA.Digest, "restored snapshot unchanged")
		ledger := finalLedger(t, acc)
		if ledger.LastBatchID != sampleB.BatchID || ledger.LastDigest != sampleB.Digest || ledger.BlockedReason != "restored_snapshot" {
			t.Fatalf("restored snapshot ledger = %+v, want anchor B %d and restored_snapshot block", ledger, sampleB.BatchID)
		}
		if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.ID != sampleC.BatchID {
			t.Fatalf("restored snapshot pending C = %+v ok=%v, want %d", pending, ok, sampleC.BatchID)
		}
		state, statusErr := acc.ReconciliationStatus()
		if statusErr != nil || !state.Blocked || state.Reason != "restored_snapshot" {
			t.Fatalf("restored snapshot reconciliation = %+v err=%v", state, statusErr)
		}
		finalRequireOnlineSentinel(t, "restored snapshot refusal")
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 3*time.Second)
		blocked, blockedErr := acc.RunTrafficFinalSettlement(retryCtx, tracker, db, opts)
		retryCancel()
		if !errors.Is(blockedErr, ErrTrafficNeedsReconciliation) || blocked.Succeeded || blocked.Sampled || len(blocked.Settlements) != 0 {
			t.Fatalf("blocked retry result = %+v err=%v, want ErrTrafficNeedsReconciliation", blocked, blockedErr)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "restored snapshot blocked retry")
		cycleRequireHistory(t, db, name, 3, 4, "restored snapshot blocked retry")
		finalRequireOnlineSentinel(t, "restored snapshot blocked retry")
		t.Logf("FINAL_RESTORED_SNAPSHOT refusal=restored_snapshot quarantine=true blocked=true db_restored_at_A=true pending_C_preserved=true online_sentinel_preserved=true retry_blocked=true")
	})
}

func TestTrafficAccountingFinalSettlementDBCancelRetryBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c209"
		const name = "final-db-cancel"
		db, inbound, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		_ = inbound
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		tracker.SealTrafficDrain()
		finalStopCore(t)
		finalWaitSessions(t, tracker, 0)
		finalSetOnlineSentinel()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		prevHook := trafficAccountingBeforeCommitHook
		t.Cleanup(func() { trafficAccountingBeforeCommitHook = prevHook })
		hookCalls := 0
		trafficAccountingBeforeCommitHook = func(tx *gorm.DB) error {
			hookCalls++
			cancel()
			return nil
		}
		canceled, cancelErr := acc.RunTrafficFinalSettlement(ctx, tracker, db, opts)
		trafficAccountingBeforeCommitHook = prevHook
		if hookCalls != 1 || cancelErr == nil || canceled.Succeeded || !canceled.Sampled || len(canceled.Settlements) != 0 {
			t.Fatalf("DB-canceled final settlement = result:%+v err:%v hookCalls=%d, want uncertain failure with tail sample", canceled, cancelErr, hookCalls)
		}
		if !errors.Is(cancelErr, ErrTrafficCommitUncertain) || !errors.Is(cancelErr, context.Canceled) {
			t.Fatalf("DB-canceled error = %v, want ErrTrafficCommitUncertain + context.Canceled", cancelErr)
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "DB canceled before commit")
		cycleRequireHistory(t, db, name, 0, 0, "DB canceled before commit")
		if spoolEntryCount(t, acc) != 1 {
			t.Fatalf("DB-canceled spool entries = %d, want 1", spoolEntryCount(t, acc))
		}
		pending, ok := tracker.PendingTrafficBatch()
		if !ok || pending.ID != canceled.Sample.BatchID {
			t.Fatalf("DB-canceled pending = %+v ok=%v, want tail %d", pending, ok, canceled.Sample.BatchID)
		}
		if cp, cpErr := database.LoadTrafficCheckpoint(db, oldInstance, false); cpErr != nil || (cp.Exists && cp.LastBatchID != 0) {
			t.Fatalf("DB-canceled checkpoint advanced: %+v err=%v", cp, cpErr)
		}
		finalRequireOnlineSentinel(t, "DB canceled failure")

		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		retried, retryErr := acc.RunTrafficFinalSettlement(retryCtx, tracker, db, opts)
		retryCancel()
		if retryErr != nil {
			t.Fatalf("DB-canceled retry: %v result=%+v", retryErr, retried)
		}
		if !retried.Succeeded || !retried.Sampled || retried.Sample.Instance != oldInstance || len(retried.Settlements) != 2 {
			t.Fatalf("DB-canceled retry result = %+v", retried)
		}
		cycleRequireSettled(t, retried.Settlements, pending.ID, trafficBatchDigest(pending), false, "DB-canceled retry A")
		cycleRequireSettled(t, retried.Settlements, retried.Sample.BatchID, retried.Sample.Digest, false, "DB-canceled retry empty tail")
		cycleRequireUsage(t, db, row.Id, 3, 4, "DB-canceled retry")
		cycleRequireHistory(t, db, name, 3, 4, "DB-canceled retry")
		cycleRequireCheckpoint(t, db, oldInstance, retried.Sample.BatchID, retried.Sample.Digest, "DB-canceled retry")
		finalRequireNoPendingAndLedger(t, acc, tracker, "DB-canceled retry")
		finalRequireOnlineSentinel(t, "DB-canceled retry")
		if tracker.AckTrafficBatch(pending.ID) || tracker.AckTrafficBatch(retried.Sample.BatchID) {
			t.Fatal("DB-canceled retry duplicate ACK succeeded")
		}
		t.Logf("FINAL_DB_CANCEL before_commit_uncertain=true pending_preserved=true retry_batch=%d usage=3/4 history=3/4 online_sentinel_preserved=true no_retire=true",
			retried.Sample.BatchID)
	})
}

func finalRequireUntouchedTrackerRejection(t *testing.T, acc *TrafficAccounting, db *gorm.DB, tracker *core.SessionTracker, oldInstance string, label string) {
	t.Helper()
	if tracker.TrafficBatchMode() {
		t.Fatalf("%s switched tracker into batch mode", label)
	}
	if pending, ok := tracker.PendingTrafficBatch(); ok {
		t.Fatalf("%s created pending batch %+v", label, pending)
	}
	if entries := spoolEntryCount(t, acc); entries != 0 {
		t.Fatalf("%s wrote spool entries = %d", label, entries)
	}
	if quarantined := quarantineCount(t, acc.spool.quarantineDir); quarantined != 0 {
		t.Fatalf("%s wrote quarantine entries = %d", label, quarantined)
	}
	ledger := finalLedger(t, acc)
	if ledger.Target != "" || ledger.LastBatchID != 0 || len(ledger.Instances) != 0 || ledger.BlockedReason != "" || ledger.BlockedFile != "" {
		t.Fatalf("%s mutated ledger: %+v", label, ledger)
	}
	if cp, err := database.LoadTrafficCheckpoint(db, oldInstance, false); err != nil || cp.Exists {
		t.Fatalf("%s created/advanced checkpoint: %+v err=%v", label, cp, err)
	}
	finalRequireDBEmpty(t, db, label)
	finalRequireOnlineSentinel(t, label)
}

func TestTrafficAccountingFinalSettlementContextBoundaryBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c20a"
		const name = "final-context-boundary"
		db, inbound, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		_ = inbound
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		if tracker.TrafficBatchMode() {
			t.Fatal("fresh production tracker already in batch mode before final settlement")
		}
		tracker.SealTrafficDrain()
		finalStopCore(t)
		finalWaitSessions(t, tracker, 0)
		finalSetOnlineSentinel()
		if status := tracker.TrafficDrainStatus(); !status.Sealed || status.InFlightTCP != 0 || status.Unhanded != 0 {
			t.Fatalf("fully drained status = %+v", status)
		}

		// Pre-canceled ctx with a fully drained sealed old tracker: WaitTrafficDrain
		// returns nil from state without checking ctx.Err, so the service entry
		// must check actual cancellation before any mutable work.
		cancelCtx, cancel := context.WithCancel(context.Background())
		cancel()
		canceled, cancelErr := acc.RunTrafficFinalSettlement(cancelCtx, tracker, db, opts)
		if !errors.Is(cancelErr, context.Canceled) || canceled.Succeeded || canceled.Sampled || len(canceled.Settlements) != 0 || cancelErr == nil {
			t.Fatalf("pre-canceled drained entry = result:%+v err:%v, want context.Canceled rejection", canceled, cancelErr)
		}
		finalRequireUntouchedTrackerRejection(t, acc, db, tracker, oldInstance, "pre-canceled drained")
		if canceled.Sample.BatchID != 0 || canceled.Sample.Digest != "" {
			t.Fatalf("pre-canceled return sample = %+v, want zero", canceled.Sample)
		}

		// Already-expired deadline with the same fully drained tracker.
		deadlineCtx, deadlineCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		expired, expiredErr := acc.RunTrafficFinalSettlement(deadlineCtx, tracker, db, opts)
		deadlineCancel()
		if !errors.Is(expiredErr, context.DeadlineExceeded) || expired.Succeeded || expired.Sampled || len(expired.Settlements) != 0 {
			t.Fatalf("already-expired drained entry = result:%+v err:%v, want DeadlineExceeded rejection", expired, expiredErr)
		}
		finalRequireUntouchedTrackerRejection(t, acc, db, tracker, oldInstance, "already-expired drained")
		if expired.Sample.BatchID != 0 || expired.Sample.Digest != "" {
			t.Fatalf("expired return sample = %+v, want zero", expired.Sample)
		}

		// First valid retry settles normally with real asymmetric 3/4 bytes.
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		retried, retryErr := acc.RunTrafficFinalSettlement(retryCtx, tracker, db, opts)
		retryCancel()
		if retryErr != nil {
			t.Fatalf("valid retry after canceled/deadline rejects: %v result=%+v", retryErr, retried)
		}
		if !retried.Succeeded || !retried.Sampled || retried.Sample.Instance != oldInstance || len(retried.Settlements) != 1 {
			t.Fatalf("valid retry result = %+v", retried)
		}
		cycleRequireSettled(t, retried.Settlements, retried.Sample.BatchID, retried.Sample.Digest, false, "valid retry tail")
		cycleRequireUsage(t, db, row.Id, 3, 4, "valid retry after boundary reject")
		cycleRequireHistory(t, db, name, 3, 4, "valid retry after boundary reject")
		cycleRequireCheckpoint(t, db, oldInstance, retried.Sample.BatchID, retried.Sample.Digest, "valid retry after boundary reject")
		finalRequireNoPendingAndLedger(t, acc, tracker, "valid retry after boundary reject")
		finalRequireOnlineSentinel(t, "valid retry after boundary reject")
		if !tracker.TrafficBatchMode() {
			t.Fatal("valid retry did not switch tracker into batch mode")
		}
		t.Logf("FINAL_CONTEXT_BOUNDARY precanceled_no_work=true deadline_no_work=true batch_mode_untouched=true spool_pending_untouched=true retry_batch=%d usage=3/4 history=3/4 online_sentinel_preserved=true",
			retried.Sample.BatchID)
	})
}

func runFinalCancelWhileResetLockWaitScenario(t *testing.T) {
	restoreOnline := cyclePreserveOnlineProjection(t)
	publishOnlineResources(&onlines{})

	const uuid = "f6c2f6c2-06c2-406c-806c-06060606c20b"
	const name = "final-reset-lock-cancel"
	db, inbound, _, tracker, conn, row := finalFixture(t, false, name, uuid)
	_ = inbound
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
	oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
	conn.exchange(t, "a1")
	cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
	tracker.SealTrafficDrain()
	finalStopCore(t)
	finalWaitSessions(t, tracker, 0)
	finalSetOnlineSentinel()

	baseCtx, cancel := context.WithCancel(context.Background())
	gate := newFinalGateContext(baseCtx, 1)
	entryDone := make(chan finalEntryOutcome, 1)
	entryCollected := false
	resetLocked := false
	cleanup := func() error {
		cancel()
		gate.releaseBarrier()
		if resetLocked {
			trafficAccountingResetMu.Unlock()
			resetLocked = false
		}
		if !entryCollected {
			timer := time.NewTimer(3 * time.Second)
			select {
			case <-entryDone:
				entryCollected = true
			case <-timer.C:
				timer.Stop()
				return errors.New("reset-boundary entry goroutine did not join within 3s")
			}
			timer.Stop()
		}
		return nil
	}
	cleanupDone := false
	defer func() {
		if cleanupDone {
			return
		}
		if err := cleanup(); err != nil {
			finalIsolatedCleanupFailure("reset_lock_cancel cleanup: %v\n%s", err, finalStack())
		}
		restoreOnline()
	}()

	trafficAccountingResetMu.Lock()
	resetLocked = true
	go func() {
		res, err := acc.RunTrafficFinalSettlement(gate, tracker, db, opts)
		entryDone <- finalEntryOutcome{result: res, err: err}
	}()
	if _, err := cycleAwait(gate.observed, 3*time.Second, "reset-boundary pre-lock Err barrier"); err != nil {
		t.Fatalf("entry did not reach pre-lock Err barrier: %v\n%s", err, finalStack())
	}
	snap := gate.snapshot()
	if !snap.capturedNil {
		t.Fatalf("pre-lock Err did not capture real nil: %+v", snap)
	}
	if len(snap.returns) != 0 {
		t.Fatalf("pre-lock Err returned before barrier release: %+v", snap)
	}
	// Cancel while reset boundary is held; the barrier Err call returns the
	// previously captured nil, then the post-reset-lock Err sees cancellation.
	cancel()
	gate.releaseBarrier()
	trafficAccountingResetMu.Unlock()
	resetLocked = false
	out, err := cycleAwait(entryDone, 3*time.Second, "reset-boundary canceled entry")
	if err != nil {
		t.Fatalf("reset-boundary canceled entry return: %v\n%s", err, finalStack())
	}
	entryCollected = true
	if !errors.Is(out.err, context.Canceled) || out.result.Succeeded || out.result.Sampled || len(out.result.Settlements) != 0 {
		t.Fatalf("reset-boundary canceled entry = result:%+v err:%v, want Canceled without work", out.result, out.err)
	}
	snap = gate.snapshot()
	if snap.calls < 2 || len(snap.returns) < 2 || snap.returns[0] != nil || !errors.Is(snap.returns[1], context.Canceled) {
		t.Fatalf("reset-boundary context trace = %+v, want pre-lock captured nil then post-lock Canceled", snap)
	}
	finalRequireUntouchedTrackerRejection(t, acc, db, tracker, oldInstance, "reset-boundary canceled")

	retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
	retried, err := acc.RunTrafficFinalSettlement(retryCtx, tracker, db, opts)
	retryCancel()
	if err != nil || !retried.Succeeded || !retried.Sampled || retried.Sample.Instance != oldInstance || len(retried.Settlements) != 1 {
		t.Fatalf("reset-boundary retry result=%+v err=%v", retried, err)
	}
	cycleRequireSettled(t, retried.Settlements, retried.Sample.BatchID, retried.Sample.Digest, false, "reset-boundary retry tail")
	cycleRequireUsage(t, db, row.Id, 3, 4, "reset-boundary retry")
	cycleRequireHistory(t, db, name, 3, 4, "reset-boundary retry")
	cycleRequireCheckpoint(t, db, oldInstance, retried.Sample.BatchID, retried.Sample.Digest, "reset-boundary retry")
	finalRequireNoPendingAndLedger(t, acc, tracker, "reset-boundary retry")
	finalRequireOnlineSentinel(t, "reset-boundary retry")
	if err := cleanup(); err != nil {
		finalIsolatedCleanupFailure("reset_lock_cancel final cleanup: %v", err)
	}
	cleanupDone = true
	restoreOnline()
	t.Logf("FINAL_RESET_LOCK_CANCEL reset_mu_held_during_cancel=true pre_lock_err_captured_nil=true pre_lock_err_returned_after_cancel=true post_lock_err_canceled=true canceled_no_work=true batch_mode_untouched=true retry_batch=%d usage=3/4 history=3/4 online_sentinel_preserved=true",
		retried.Sample.BatchID)
}

func runFinalCancelWhileOpMuWaitScenario(t *testing.T) {
	restoreOnline := cyclePreserveOnlineProjection(t)
	publishOnlineResources(&onlines{})

	const uuid = "f6c2f6c2-06c2-406c-806c-06060606c20c"
	const name = "final-opmu-lock-cancel"
	db, inbound, _, tracker, conn, row := finalFixture(t, false, name, uuid)
	_ = inbound
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
	oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
	conn.exchange(t, "a1")
	cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
	tracker.SealTrafficDrain()
	finalStopCore(t)
	finalWaitSessions(t, tracker, 0)
	finalSetOnlineSentinel()

	baseCtx, cancel := context.WithCancel(context.Background())
	gate := newFinalGateContext(baseCtx, 2)
	entryDone := make(chan finalEntryOutcome, 1)
	entryCollected := false
	opLocked := false
	cleanup := func() error {
		cancel()
		gate.releaseBarrier()
		if opLocked {
			acc.opMu.Unlock()
			opLocked = false
		}
		if !entryCollected {
			timer := time.NewTimer(3 * time.Second)
			select {
			case <-entryDone:
				entryCollected = true
			case <-timer.C:
				timer.Stop()
				return errors.New("opMu-boundary entry goroutine did not join within 3s")
			}
			timer.Stop()
		}
		return nil
	}
	cleanupDone := false
	defer func() {
		if cleanupDone {
			return
		}
		if err := cleanup(); err != nil {
			finalIsolatedCleanupFailure("opmu_wait_cancel cleanup: %v\n%s", err, finalStack())
		}
		restoreOnline()
	}()

	acc.opMu.Lock()
	opLocked = true
	go func() {
		res, err := acc.RunTrafficFinalSettlement(gate, tracker, db, opts)
		entryDone <- finalEntryOutcome{result: res, err: err}
	}()
	if _, err := cycleAwait(gate.observed, 3*time.Second, "pre-opMu Err barrier after reset lock"); err != nil {
		t.Fatalf("entry did not reach pre-opMu Err barrier: %v\n%s", err, finalStack())
	}
	snap := gate.snapshot()
	if !snap.capturedNil || snap.calls != 2 || len(snap.returns) != 1 || snap.returns[0] != nil {
		t.Fatalf("pre-opMu boundary trace = %+v, want post-Wait nil then blocked pre-opMu nil capture", snap)
	}
	if trafficAccountingResetMu.TryLock() {
		trafficAccountingResetMu.Unlock()
		t.Fatalf("entry did not hold trafficAccountingResetMu at pre-opMu boundary\n%s", finalStack())
	}
	// opMu is held by the test through cancellation and barrier release.
	cancel()
	gate.releaseBarrier()
	acc.opMu.Unlock()
	opLocked = false
	out, err := cycleAwait(entryDone, 3*time.Second, "opMu-boundary canceled entry")
	if err != nil {
		t.Fatalf("opMu-boundary canceled entry return: %v\n%s", err, finalStack())
	}
	entryCollected = true
	if !errors.Is(out.err, context.Canceled) || out.result.Succeeded || out.result.Sampled || len(out.result.Settlements) != 0 {
		t.Fatalf("opMu-boundary canceled entry = result:%+v err=%v, want Canceled without work", out.result, out.err)
	}
	snap = gate.snapshot()
	if len(snap.returns) < 3 || snap.returns[0] != nil || snap.returns[1] != nil || !errors.Is(snap.returns[2], context.Canceled) {
		t.Fatalf("opMu-boundary context trace = %+v, want [nil, captured nil, post-lockOp Canceled]", snap)
	}
	finalRequireUntouchedTrackerRejection(t, acc, db, tracker, oldInstance, "opMu-boundary canceled")

	retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
	retried, err := acc.RunTrafficFinalSettlement(retryCtx, tracker, db, opts)
	retryCancel()
	if err != nil || !retried.Succeeded || !retried.Sampled || retried.Sample.Instance != oldInstance || len(retried.Settlements) != 1 {
		t.Fatalf("opMu-boundary retry result=%+v err=%v", retried, err)
	}
	cycleRequireSettled(t, retried.Settlements, retried.Sample.BatchID, retried.Sample.Digest, false, "opMu-boundary retry tail")
	cycleRequireUsage(t, db, row.Id, 3, 4, "opMu-boundary retry")
	cycleRequireHistory(t, db, name, 3, 4, "opMu-boundary retry")
	cycleRequireCheckpoint(t, db, oldInstance, retried.Sample.BatchID, retried.Sample.Digest, "opMu-boundary retry")
	finalRequireNoPendingAndLedger(t, acc, tracker, "opMu-boundary retry")
	finalRequireOnlineSentinel(t, "opMu-boundary retry")
	if err := cleanup(); err != nil {
		finalIsolatedCleanupFailure("opmu_wait_cancel final cleanup: %v", err)
	}
	cleanupDone = true
	restoreOnline()
	t.Logf("FINAL_OPMU_WAIT_CANCEL reset_mu_held_at_pre_opmu_boundary=true pre_boundary_err_captured_nil=true pre_boundary_err_returned_after_cancel=true op_mu_held_until_after_cancel=true post_lockop_err_canceled=true canceled_no_work=true batch_mode_untouched=true retry_batch=%d usage=3/4 history=3/4 online_sentinel_preserved=true",
		retried.Sample.BatchID)
}

func TestTrafficAccountingFinalSettlementCancelWhileResetLockWaitBothBackends(t *testing.T) {
	finalRunIsolatedSubprocessTest(t, "final_reset_lock_cancel", 30*time.Second, "FINAL_RESET_LOCK_CANCEL ")
}

func TestTrafficAccountingFinalSettlementCancelWhileOpMuWaitBothBackends(t *testing.T) {
	finalRunIsolatedSubprocessTest(t, "final_opmu_wait_cancel", 30*time.Second, "FINAL_OPMU_WAIT_CANCEL ")
}
