package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func drainWaitFor(timeout time.Duration, what string, condition func() bool) error {
	deadline := time.Now().Add(timeout)
	for {
		if condition() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not become true within %s", what, timeout)
		}
		runtime.Gosched()
	}
}

func drainAwait[T any](ch <-chan T, timeout time.Duration, what string) (T, error) {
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

func drainStack() string {
	buffer := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buffer, true)
		if n < len(buffer) {
			return string(buffer[:n])
		}
		buffer = make([]byte, len(buffer)*2)
	}
}

func drainStopCoreBounded(server *Core, timeout time.Duration) (time.Duration, error) {
	started := time.Now()
	stopCh := make(chan error, 1)
	go func() { stopCh <- server.Stop() }()
	err, waitErr := drainAwait(stopCh, timeout, "Core.Stop")
	if waitErr != nil {
		return time.Since(started), fmt.Errorf("%w\n%s", waitErr, drainStack())
	}
	return time.Since(started), err
}

func drainRuntime(tracker *SessionTracker, clientID uint64, wantUp, wantDown int64) (ClientRuntimeSnapshot, error) {
	snapshot := tracker.ClientRuntimeSummarySnapshot([]uint64{clientID})
	if !snapshot.Running || len(snapshot.Clients) != 1 || snapshot.Clients[0].Up != wantUp || snapshot.Clients[0].Down != wantDown {
		return snapshot, fmt.Errorf("runtime for id=%d = %+v, want %d/%d", clientID, snapshot, wantUp, wantDown)
	}
	return snapshot, nil
}

func drainWaitRuntime(tracker *SessionTracker, clientID uint64, wantUp, wantDown int64, timeout time.Duration) (ClientRuntimeSnapshot, error) {
	var snapshot ClientRuntimeSnapshot
	err := drainWaitFor(timeout, fmt.Sprintf("runtime id=%d %d/%d", clientID, wantUp, wantDown), func() bool {
		var checkErr error
		snapshot, checkErr = drainRuntime(tracker, clientID, wantUp, wantDown)
		return checkErr == nil
	})
	return snapshot, err
}

func drainTakeBatch(t *testing.T, tracker *SessionTracker, inboundTag string, wantUserUp, wantUserDown int64) TrafficBatch {
	t.Helper()
	batch := tracker.ReadTrafficBatch()
	acked := tracker.AckTrafficBatch(batch.ID)
	_, pending := tracker.PendingTrafficBatch()
	if !acked || pending {
		t.Fatalf("batch ack=%v pending=%v, want true/false: %+v", acked, pending, batch)
	}
	if len(batch.Unmanaged) != 0 {
		t.Fatalf("batch unmanaged = %+v, want none", batch.Unmanaged)
	}
	if len(batch.Users) != 1 || batch.Users[0].ClientID != 42 || batch.Users[0].Name != "alice" ||
		batch.Users[0].Up != wantUserUp || batch.Users[0].Down != wantUserDown {
		t.Fatalf("batch users = %+v, want 42/alice %d/%d", batch.Users, wantUserUp, wantUserDown)
	}
	if len(batch.Inbound) != 1 || batch.Inbound[0].Tag != inboundTag || batch.Inbound[0].Up != wantUserUp || batch.Inbound[0].Down != wantUserDown {
		t.Fatalf("batch inbound = %+v, want %s %d/%d", batch.Inbound, inboundTag, wantUserUp, wantUserDown)
	}
	if len(batch.Outbound) != 1 || batch.Outbound[0].Tag != "direct" || batch.Outbound[0].Up != wantUserUp || batch.Outbound[0].Down != wantUserDown {
		t.Fatalf("batch outbound = %+v, want direct %d/%d", batch.Outbound, wantUserUp, wantUserDown)
	}
	if tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("duplicate ACK unexpectedly accepted")
	}
	return batch
}

func drainTakeEmptyBatch(t *testing.T, tracker *SessionTracker) TrafficBatch {
	t.Helper()
	batch := tracker.ReadTrafficBatch()
	acked := tracker.AckTrafficBatch(batch.ID)
	_, pending := tracker.PendingTrafficBatch()
	if !acked || pending || len(batch.Inbound) != 0 || len(batch.Outbound) != 0 || len(batch.Users) != 0 || len(batch.Unmanaged) != 0 {
		t.Fatalf("expected empty tail batch: ack=%v pending=%v batch=%+v", acked, pending, batch)
	}
	if tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("tail duplicate ACK unexpectedly accepted")
	}
	return batch
}

func drainLoopbackPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen loopback pair: %v", err)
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
		t.Fatalf("dial loopback pair: %v", err)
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
		t.Fatalf("accept loopback pair: %v", err)
	case <-time.After(3 * time.Second):
		_ = client.Close()
		t.Fatalf("loopback accept timeout\n%s", drainStack())
		return nil, nil
	}
	return nil, nil
}

type drainBarrierConn struct {
	N.ExtendedConn
	enabled   bool
	hit       chan struct{}
	releaseCh chan struct{}
	done      chan struct{}
	hitOnce   sync.Once
	relOnce   sync.Once
	doneOnce  sync.Once
}

func newDrainBarrierConn(base N.ExtendedConn, enabled bool) *drainBarrierConn {
	return &drainBarrierConn{
		ExtendedConn: base,
		enabled:      enabled,
		hit:          make(chan struct{}),
		releaseCh:    make(chan struct{}),
		done:         make(chan struct{}),
	}
}

func (c *drainBarrierConn) release() {
	c.relOnce.Do(func() { close(c.releaseCh) })
}

func (c *drainBarrierConn) afterDelivery() {
	if !c.enabled {
		return
	}
	c.hitOnce.Do(func() {
		close(c.hit)
		<-c.releaseCh
		c.doneOnce.Do(func() { close(c.done) })
	})
}

func (c *drainBarrierConn) Write(p []byte) (int, error) {
	n, err := c.ExtendedConn.Write(p)
	if err == nil {
		c.afterDelivery()
	}
	return n, err
}

func (c *drainBarrierConn) WriteBuffer(buffer *buf.Buffer) error {
	err := c.ExtendedConn.WriteBuffer(buffer)
	if err == nil {
		c.afterDelivery()
	}
	return err
}

func (c *drainBarrierConn) FrontHeadroom() int {
	return N.CalculateFrontHeadroom(c.ExtendedConn)
}

func (c *drainBarrierConn) RearHeadroom() int {
	return N.CalculateRearHeadroom(c.ExtendedConn)
}

func (c *drainBarrierConn) ReaderOverhead() int {
	return N.CalculateReaderOverhead(c.ExtendedConn)
}

func (c *drainBarrierConn) HandshakeSuccess() error {
	return N.ReportHandshakeSuccess(c.ExtendedConn)
}

func (c *drainBarrierConn) HandshakeFailure(err error) error {
	return N.ReportHandshakeFailure(c.ExtendedConn, err)
}

func (c *drainBarrierConn) ConnHandshakeSuccess(conn net.Conn) error {
	return N.ReportConnHandshakeSuccess(c.ExtendedConn, conn)
}

type drainCountingEcho struct {
	listener net.Listener
	accepts  atomic.Int64
	stop     chan struct{}
	stopOnce sync.Once
}

func newDrainCountingEcho(t *testing.T) *drainCountingEcho {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen counting echo: %v", err)
	}
	echo := &drainCountingEcho{listener: listener, stop: make(chan struct{})}
	t.Cleanup(func() {
		echo.stopOnce.Do(func() { close(echo.stop) })
		_ = listener.Close()
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			echo.accepts.Add(1)
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return echo
}

func drainTestConfig() string {
	return `{"log":{"level":"error"},"outbounds":[{"type":"direct","tag":"direct"}]}`
}

func drainStartCoreServer(t *testing.T, config string) (*Core, *SessionTracker) {
	t.Helper()
	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"alice": 42})
	if err := server.Start([]byte(config)); err != nil {
		t.Fatalf("start drain server: %v", err)
	}
	t.Cleanup(func() {
		if server.GetInstance() != nil {
			if _, err := drainStopCoreBounded(server, 3*time.Second); err != nil {
				t.Errorf("cleanup Stop failed: %v", err)
			}
		}
	})
	box := server.GetInstance()
	if box == nil || box.SessionTracker() == nil {
		t.Fatal("started server has no SessionTracker")
	}
	return server, box.SessionTracker()
}

func drainTCPMetadata(destination net.Addr) adapter.InboundContext {
	return adapter.InboundContext{
		Inbound:     "drain-in",
		InboundType: "vless",
		User:        "alice",
		Source:      M.ParseSocksaddr("127.0.0.1:12345"),
		Destination: M.SocksaddrFromNet(destination).Unwrap(),
		Network:     N.NetworkTCP,
	}
}

// TestTrafficDrainTCPBarrierAndControl drives a test-internal N.ExtendedConn
// wrapper below CounterConn through the real Box Router, SessionTracker,
// public ConnectionManager wrapper and direct outbound. It proves the
// post-delivery/pre-counter window, Stop returning while the lease is held,
// bounded cancel/timeout retry, and one 1/1 batch with empty ACK tail after
// release. No production test hook is used.
func TestTrafficDrainTCPBarrierAndControl(t *testing.T) {
	const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
	cases := []struct {
		name    string
		smux    bool
		barrier bool
	}{
		{name: "plain_barrier", smux: false, barrier: true},
		{name: "smux_barrier", smux: true, barrier: true},
		{name: "plain_control", smux: false, barrier: false},
		{name: "smux_control", smux: true, barrier: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			echo := startEchoServer(t)
			echoAddr := echo.Addr().(*net.TCPAddr)
			port := freeTCPPort(t)
			var config, inboundTag string
			if tc.smux {
				config = vlessMultiplexServerConfig(port, "alice", uuid)
				inboundTag = "vless-mux"
			} else {
				config = vlessIdentityServerConfig(port, "alice", uuid)
				inboundTag = "vless-id"
			}
			server, tracker := drainStartCoreServer(t, config)
			box := server.GetInstance()
			client, serverRaw := drainLoopbackPair(t)
			base := bufio.NewExtendedConn(serverRaw)
			barrier := newDrainBarrierConn(base, tc.barrier)
			t.Cleanup(func() {
				barrier.release()
				_ = client.Close()
			})

			var onCloseCalls atomic.Int64
			onCloseCh := make(chan error, 1)
			var onCloseOnce sync.Once
			ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: 42, Name: "alice"})
			metadata := drainTCPMetadata(echoAddr)
			metadata.Inbound = inboundTag
			box.Router().RouteConnectionEx(ctx, barrier, metadata, func(err error) {
				onCloseOnce.Do(func() {
					onCloseCalls.Add(1)
					select {
					case onCloseCh <- err:
					default:
					}
				})
			})
			if _, err := client.Write([]byte("a")); err != nil {
				t.Fatalf("client write: %v", err)
			}
			if tc.barrier {
				if _, err := drainAwait(barrier.hit, 3*time.Second, "write barrier hit"); err != nil {
					t.Fatalf("barrier hit: %v", err)
				}
			}
			_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
			reply := make([]byte, 1)
			if _, err := io.ReadFull(client, reply); err != nil || string(reply) != "a" {
				t.Fatalf("client echo = %q err=%v, want a", reply, err)
			}
			_ = client.SetReadDeadline(time.Time{})

			if tc.barrier {
				if _, err := drainWaitRuntime(tracker, 42, 1, 0, 3*time.Second); err != nil {
					t.Fatalf("barrier runtime should be 1/0: %v", err)
				}
			} else {
				if _, err := drainWaitRuntime(tracker, 42, 1, 1, 3*time.Second); err != nil {
					t.Fatalf("control runtime not 1/1: %v", err)
				}
			}
			status := tracker.TrafficDrainStatus()
			if status.Sealed || status.Unhanded != 0 || status.InFlightTCP != 1 {
				t.Fatalf("pre-seal status = %+v, want sealed=false unhanded=0 inflight=1", status)
			}
			if _, err := tracker.WaitTrafficDrain(context.Background()); !errors.Is(err, ErrTrafficDrainNotSealed) {
				t.Fatalf("Wait before seal error = %v, want ErrTrafficDrainNotSealed", err)
			}

			tracker.SealTrafficDrain()
			stopDuration, stopErr := drainStopCoreBounded(server, 3*time.Second)
			if stopErr != nil {
				t.Fatalf("Stop error: %v", stopErr)
			}
			if server.GetInstance() != nil || server.IsRunning() {
				t.Fatalf("stopped Core still attached/running")
			}
			if _, pending := tracker.PendingTrafficBatch(); pending {
				t.Fatal("pending batch was created before drain completion")
			}
			status = tracker.TrafficDrainStatus()
			if tc.barrier {
				if !status.Sealed || status.InFlightTCP != 1 || status.CompletedTCP != 0 {
					t.Fatalf("barrier Stop must retain in-flight lease, status=%+v", status)
				}
				// Close inbound peer while the write callback is still held; this ends
				// the upload direction and removes the session, but must not release
				// the manager lease.
				_ = client.Close()
				if err := drainWaitFor(3*time.Second, "session unlink", func() bool {
					return len(tracker.Sessions()) == 0
				}); err != nil {
					t.Fatalf("session unlink after peer close: %v", err)
				}
				status = tracker.TrafficDrainStatus()
				if status.InFlightTCP != 1 || status.CompletedTCP != 0 || status.UnprovableClosed != 0 {
					t.Fatalf("close/session unlink released lease or became unprovable: %+v", status)
				}
				cancelCtx, cancel := context.WithCancel(context.Background())
				cancel()
				timedStatus, err := tracker.WaitTrafficDrain(cancelCtx)
				if !errors.Is(err, context.Canceled) || timedStatus.InFlightTCP != 1 || timedStatus.CompletedTCP != 0 {
					t.Fatalf("cancel wait err=%v status=%+v, want canceled with lease retained", err, timedStatus)
				}
				timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
				timedStatus, err = tracker.WaitTrafficDrain(timeoutCtx)
				timeoutCancel()
				if !errors.Is(err, context.DeadlineExceeded) || timedStatus.InFlightTCP != 1 || timedStatus.CompletedTCP != 0 {
					t.Fatalf("timeout wait err=%v status=%+v, want deadline with lease retained", err, timedStatus)
				}
				if _, err := drainWaitRuntime(tracker, 42, 1, 0, time.Second); err != nil {
					t.Fatalf("state lost across retry waits: %v", err)
				}
				if onCloseCalls.Load() != 0 {
					t.Fatalf("original onClose fired before completion: %d", onCloseCalls.Load())
				}
				barrier.release()
				if _, err := drainAwait(barrier.done, 3*time.Second, "barrier release"); err != nil {
					t.Fatalf("barrier release: %v", err)
				}
			} else {
				_ = client.Close()
				if err := drainWaitFor(3*time.Second, "control session unlink", func() bool {
					return len(tracker.Sessions()) == 0
				}); err != nil {
					t.Fatalf("control session unlink: %v", err)
				}
			}

			waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
			status, err := tracker.WaitTrafficDrain(waitCtx)
			waitCancel()
			if err != nil {
				t.Fatalf("WaitTrafficDrain after completion: %v status=%+v", err, status)
			}
			if !status.Sealed || status.Unhanded != 0 || status.InFlightTCP != 0 || status.CompletedTCP != 1 || status.Rejected != 0 {
				t.Fatalf("final drain status = %+v", status)
			}
			if _, err := drainWaitRuntime(tracker, 42, 1, 1, 3*time.Second); err != nil {
				t.Fatalf("post-release runtime = %v, want 1/1", err)
			}
			if err := drainWaitFor(2*time.Second, "original onClose once", func() bool {
				return onCloseCalls.Load() == 1
			}); err != nil {
				t.Fatalf("onClose count: %v", err)
			}
			if _, err := drainAwait(onCloseCh, time.Second, "onClose delivered"); err != nil {
				t.Fatalf("onClose callback: %v", err)
			}
			// Repeat wait is idempotent and does not require another release.
			retryCtx, retryCancel := context.WithTimeout(context.Background(), time.Second)
			if _, err := tracker.WaitTrafficDrain(retryCtx); err != nil {
				t.Fatalf("retry WaitTrafficDrain: %v", err)
			}
			retryCancel()

			batch := drainTakeBatch(t, tracker, inboundTag, 1, 1)
			tail := drainTakeEmptyBatch(t, tracker)
			if tail.ID == batch.ID || tail.Instance != batch.Instance {
				t.Fatalf("tail batch changed instance/id: first=%+v tail=%+v", batch, tail)
			}
			if status.Sealed != tracker.TrafficDrainStatus().Sealed || tracker.TrafficDrainStatus().CompletedTCP != 1 {
				t.Fatalf("gate changed after batch: %+v", tracker.TrafficDrainStatus())
			}
			t.Logf("TRAFFIC_DRAIN_TCP case=%s barrier=%v stop_us=%d status=%+v user=1/1 ack_once=true tail_empty=true onclose_once=true",
				tc.name, tc.barrier, stopDuration.Microseconds(), tracker.TrafficDrainStatus())
		})
	}
}

// TestTrafficDrainRealVLESSTCPAndSmux drives a real VLESS client/server
// (ordinary TCP and smux) through echo, seals, stops, drains, settles one
// 1/1 batch and verifies a freshly started tracker is independent of the old
// gate state.
func TestTrafficDrainRealVLESSTCPAndSmux(t *testing.T) {
	const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
	type realInstance struct {
		server     *Core
		tracker    *SessionTracker
		conn       net.Conn
		inboundTag string
	}
	startOne := func(t *testing.T, smux bool) *realInstance {
		t.Helper()
		echo := startEchoServer(t)
		echoAddr := echo.Addr().(*net.TCPAddr)
		port := freeTCPPort(t)
		var config, inboundTag string
		if smux {
			config = vlessMultiplexServerConfig(port, "alice", uuid)
			inboundTag = "vless-mux"
		} else {
			config = vlessIdentityServerConfig(port, "alice", uuid)
			inboundTag = "vless-id"
		}
		server := NewCore()
		server.SetClientIdentities(map[string]uint64{"alice": 42})
		// The fixture stands in for managed clients and carries no provenance.
		if err := server.StartWithInboundOrigins([]byte(config), nil, nil); err != nil {
			t.Fatalf("start real vless server: %v", err)
		}
		tracker := server.GetInstance().SessionTracker()
		var clientPort int
		if smux {
			clientPort = startVlessMultiplexClient(t, port, uuid)
		} else {
			clientPort = startVlessIdentityClient(t, port, uuid)
		}
		conn := openSocksEcho(t, clientPort, echoAddr)
		instance := &realInstance{server: server, tracker: tracker, conn: conn, inboundTag: inboundTag}
		t.Cleanup(func() {
			_ = conn.Close()
			if server.GetInstance() != nil {
				if _, err := drainStopCoreBounded(server, 3*time.Second); err != nil {
					t.Errorf("real vless cleanup Stop: %v", err)
				}
			}
		})
		return instance
	}

	for _, smux := range []bool{false, true} {
		name := "tcp"
		if smux {
			name = "smux"
		}
		t.Run(name, func(t *testing.T) {
			first := startOne(t, smux)
			echoPayload(t, first.conn, "a")
			if _, err := drainWaitRuntime(first.tracker, 42, 1, 1, 3*time.Second); err != nil {
				t.Fatalf("first real vless runtime: %v", err)
			}
			status := first.tracker.TrafficDrainStatus()
			if status.Sealed || status.Unhanded != 0 || status.InFlightTCP != 1 {
				t.Fatalf("real vless pre-seal status = %+v, want inflight=1", status)
			}
			first.tracker.SealTrafficDrain()
			if _, err := drainStopCoreBounded(first.server, 3*time.Second); err != nil {
				t.Fatalf("real vless Stop: %v", err)
			}
			if first.server.GetInstance() != nil || first.server.IsRunning() {
				t.Fatal("real vless Stop left instance attached")
			}
			waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
			status, err := first.tracker.WaitTrafficDrain(waitCtx)
			waitCancel()
			if err != nil {
				t.Fatalf("real vless drain after Stop: %v status=%+v", err, status)
			}
			if !status.Sealed || status.InFlightTCP != 0 || status.CompletedTCP != 1 || status.Unhanded != 0 || status.UnprovableClosed != 0 || status.PacketUnsupported != 0 {
				t.Fatalf("real vless final status = %+v", status)
			}
			batch := drainTakeBatch(t, first.tracker, first.inboundTag, 1, 1)
			tail := drainTakeEmptyBatch(t, first.tracker)
			if tail.ID == batch.ID || tail.Instance != batch.Instance {
				t.Fatalf("real vless tail changed batch: first=%+v tail=%+v", batch, tail)
			}
			_ = first.conn.Close()

			second := startOne(t, smux)
			echoPayload(t, second.conn, "b")
			if _, err := drainWaitRuntime(second.tracker, 42, 1, 1, 3*time.Second); err != nil {
				t.Fatalf("second real vless runtime: %v", err)
			}
			secondStatus := second.tracker.TrafficDrainStatus()
			if secondStatus.Sealed || secondStatus.InFlightTCP != 1 {
				t.Fatalf("new tracker status = %+v, want independent unsealed inflight=1", secondStatus)
			}
			if old := first.tracker.TrafficDrainStatus(); !old.Sealed || old.CompletedTCP != 1 {
				t.Fatalf("old tracker changed by new instance: %+v", old)
			}
			second.tracker.SealTrafficDrain()
			if _, err := drainStopCoreBounded(second.server, 3*time.Second); err != nil {
				t.Fatalf("second real vless Stop: %v", err)
			}
			waitCtx, waitCancel = context.WithTimeout(context.Background(), 5*time.Second)
			secondStatus, err = second.tracker.WaitTrafficDrain(waitCtx)
			waitCancel()
			if err != nil {
				t.Fatalf("second drain: %v status=%+v", err, secondStatus)
			}
			if secondStatus.CompletedTCP != 1 || secondStatus.InFlightTCP != 0 {
				t.Fatalf("second final status = %+v", secondStatus)
			}
			drainTakeBatch(t, second.tracker, second.inboundTag, 1, 1)
			drainTakeEmptyBatch(t, second.tracker)
			if old := first.tracker.TrafficDrainStatus(); old.CompletedTCP != 1 || old.Sealed != true {
				t.Fatalf("old tracker modified after second instance: %+v", old)
			}
			t.Logf("TRAFFIC_DRAIN_REAL_VLESS transport=%s first_status=%+v second_status=%+v ack_once=true tail_empty=true old_isolated=true",
				name, status, secondStatus)
		})
	}
}

type drainStubManager struct {
	adapter.ConnectionManager
	mu              sync.Mutex
	newConnCalls    int
	newPacketCalls  int
	syncCallCount   int
	syncPacketCalls int
	callbackErr     error
	callbacks       []N.CloseHandlerFunc
	packetCallbacks []N.CloseHandlerFunc
}

func (m *drainStubManager) NewConnection(ctx context.Context, this N.Dialer, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	m.mu.Lock()
	m.newConnCalls++
	m.callbacks = append(m.callbacks, onClose)
	callCount := m.syncCallCount
	callbackErr := m.callbackErr
	m.mu.Unlock()
	for i := 0; i < callCount; i++ {
		if onClose != nil {
			onClose(callbackErr)
		}
	}
}

func (m *drainStubManager) NewPacketConnection(ctx context.Context, this N.Dialer, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	m.mu.Lock()
	m.newPacketCalls++
	m.packetCallbacks = append(m.packetCallbacks, onClose)
	callCount := m.syncPacketCalls
	callbackErr := m.callbackErr
	m.mu.Unlock()
	for i := 0; i < callCount; i++ {
		if onClose != nil {
			onClose(callbackErr)
		}
	}
}

func (m *drainStubManager) completeAll(err error) {
	m.mu.Lock()
	callbacks := append([]N.CloseHandlerFunc(nil), m.callbacks...)
	m.mu.Unlock()
	for _, callback := range callbacks {
		if callback != nil {
			callback(err)
		}
	}
}

func (m *drainStubManager) counts() (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.newConnCalls, m.newPacketCalls
}

type drainTransparentConn struct {
	net.Conn
}

func (c *drainTransparentConn) Upstream() any { return c.Conn }

type drainOpaqueConn struct {
	net.Conn
}

type drainPacketConn struct {
	closed atomic.Bool
}

func (c *drainPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	return M.Socksaddr{}, io.EOF
}
func (c *drainPacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	buffer.Release()
	return nil
}
func (c *drainPacketConn) Close() error {
	c.closed.Store(true)
	return nil
}
func (c *drainPacketConn) LocalAddr() net.Addr                { return M.ParseSocksaddr("127.0.0.1:0").UDPAddr() }
func (c *drainPacketConn) SetDeadline(t time.Time) error      { return nil }
func (c *drainPacketConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *drainPacketConn) SetWriteDeadline(t time.Time) error { return nil }

func TestTrafficDrainEarlyFailureLateRejectionAndBypass(t *testing.T) {
	const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: 42, Name: "alice"})

	t.Run("early_dial_failure", func(t *testing.T) {
		port := freeTCPPort(t)
		server, tracker := drainStartCoreServer(t, vlessIdentityServerConfig(port, "alice", uuid))
		closedPort := freeTCPPort(t)
		metadata := drainTCPMetadata(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: closedPort})
		metadata.Inbound = "vless-id"
		client, serverRaw := drainLoopbackPair(t)
		t.Cleanup(func() { _ = client.Close() })
		var closeCount atomic.Int64
		closeCh := make(chan error, 1)
		server.GetInstance().Router().RouteConnectionEx(ctx, bufio.NewExtendedConn(serverRaw), metadata, func(err error) {
			closeCount.Add(1)
			select {
			case closeCh <- err:
			default:
			}
		})
		if err := drainWaitFor(3*time.Second, "early failure completed", func() bool {
			status := tracker.TrafficDrainStatus()
			return status.CompletedTCP == 1 && status.InFlightTCP == 0 && status.Unhanded == 0
		}); err != nil {
			t.Fatalf("early dial failure: %v status=%+v", err, tracker.TrafficDrainStatus())
		}
		if _, err := drainAwait(closeCh, time.Second, "early failure onClose"); err != nil {
			t.Fatalf("early failure onClose: %v", err)
		}
		status := tracker.TrafficDrainStatus()
		if status.Rejected != 0 || status.CompletedTCP != 1 || status.UnprovableClosed != 0 || status.PacketUnsupported != 0 {
			t.Fatalf("early failure status = %+v", status)
		}
		if closeCount.Load() != 1 {
			t.Fatalf("early failure onClose calls = %d, want 1", closeCount.Load())
		}
		if len(tracker.Sessions()) != 0 {
			t.Fatalf("early failure left sessions: %+v", tracker.Sessions())
		}
		tracker.SealTrafficDrain()
		waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if _, err := tracker.WaitTrafficDrain(waitCtx); err != nil {
			cancel()
			t.Fatalf("early failure drain wait: %v", err)
		}
		cancel()
		drainTakeEmptyBatch(t, tracker)
		t.Logf("TRAFFIC_DRAIN_EARLY_DIAL status=%+v onclose_once=true empty_batch=true", tracker.TrafficDrainStatus())
	})

	t.Run("late_admission_rejected", func(t *testing.T) {
		port := freeTCPPort(t)
		server, tracker := drainStartCoreServer(t, vlessIdentityServerConfig(port, "alice", uuid))
		echo := newDrainCountingEcho(t)
		echoAddr := echo.listener.Addr().(*net.TCPAddr)
		client, serverRaw := drainLoopbackPair(t)
		t.Cleanup(func() { _ = client.Close() })
		tracker.SealTrafficDrain()
		metadata := drainTCPMetadata(echoAddr)
		metadata.Inbound = "vless-id"
		var closeCount atomic.Int64
		closeCh := make(chan error, 1)
		server.GetInstance().Router().RouteConnectionEx(ctx, bufio.NewExtendedConn(serverRaw), metadata, func(err error) {
			closeCount.Add(1)
			select {
			case closeCh <- err:
			default:
			}
		})
		if _, err := drainAwait(closeCh, 2*time.Second, "late rejection onClose"); err != nil {
			t.Fatalf("late rejection did not close: %v", err)
		}
		if err := drainWaitFor(2*time.Second, "late rejection accounted", func() bool {
			status := tracker.TrafficDrainStatus()
			return status.Rejected == 1 && status.Unhanded == 0 && status.InFlightTCP == 0
		}); err != nil {
			t.Fatalf("late rejection status: %v %+v", err, tracker.TrafficDrainStatus())
		}
		if echo.accepts.Load() != 0 {
			t.Fatalf("sealed route dialed echo %d times, base manager should not be called", echo.accepts.Load())
		}
		if closeCount.Load() != 1 || len(tracker.Sessions()) != 0 {
			t.Fatalf("late rejection close=%d sessions=%+v", closeCount.Load(), tracker.Sessions())
		}
		waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		status, err := tracker.WaitTrafficDrain(waitCtx)
		cancel()
		if err != nil || status.Rejected != 1 || status.Unhanded != 0 || status.InFlightTCP != 0 {
			t.Fatalf("late rejection wait err=%v status=%+v", err, status)
		}
		_ = drainTakeEmptyBatch(t, tracker)
		_ = client.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if _, err := io.ReadFull(client, make([]byte, 1)); err == nil {
			t.Fatal("sealed route client unexpectedly read data")
		}
		t.Logf("TRAFFIC_DRAIN_LATE_REJECT status=%+v echo_accepts=0 onclose_once=true empty_batch=true", status)
	})

	t.Run("never_counted_user_limit", func(t *testing.T) {
		tcpMetadata := adapter.InboundContext{
			Inbound:     "drain-in",
			InboundType: "vless",
			User:        "alice",
			Source:      M.ParseSocksaddr("127.0.0.1:12345"),
			Destination: M.ParseSocksaddr("127.0.0.1:443"),
			Network:     N.NetworkTCP,
		}
		tracker := NewSessionTracker()
		tracker.SetUserLimits(map[string]int{"alice": 1})
		client1, server1 := net.Pipe()
		client2, server2 := net.Pipe()
		t.Cleanup(func() {
			_ = client1.Close()
			_ = server1.Close()
			_ = client2.Close()
			_ = server2.Close()
		})
		tracked1 := tracker.RoutedConnection(ctx, server1, tcpMetadata, nil, nil)
		stub := &drainStubManager{syncCallCount: 1}
		wrapper := newTrafficDrainConnectionManager(stub, tracker)
		wrapper.NewConnection(context.Background(), nil, tracked1, tcpMetadata, func(error) {})
		// Second route is refused by the existing per-user connection limit
		// before counters/session creation; it must not create a gate candidate.
		denied := tracker.RoutedConnection(ctx, server2, tcpMetadata, nil, nil)
		if _, ok := denied.(*sessionConn); ok {
			t.Fatalf("over-limit route unexpectedly got sessionConn: %T", denied)
		}
		if _, err := denied.Write([]byte("x")); err == nil {
			t.Fatal("over-limit connection unexpectedly writable")
		}
		status := tracker.TrafficDrainStatus()
		if status.Unhanded != 0 || status.InFlightTCP != 0 || status.CompletedTCP != 1 || status.UnprovableClosed != 0 || status.PacketUnsupported != 0 {
			t.Fatalf("never-counted branch changed gate: %+v", status)
		}
		tracker.SealTrafficDrain()
		if _, err := tracker.WaitTrafficDrain(context.Background()); err != nil {
			t.Fatalf("drain after never-counted branch: %v", err)
		}
		_ = tracked1.Close()
		t.Logf("TRAFFIC_DRAIN_USER_LIMIT status=%+v never_counted_no_candidate=true", status)
	})

	t.Run("never_counted_retired_auth", func(t *testing.T) {
		tracker := NewSessionTracker()
		gen := identity.NewAuthGeneration("vless-id")
		gen.Retire()
		retiredCtx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(gen))
		metadata := drainTCPMetadata(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443})
		client, server := net.Pipe()
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		tracked := tracker.RoutedConnection(retiredCtx, server, metadata, nil, nil)
		if _, ok := tracked.(*sessionConn); ok {
			t.Fatalf("retired auth unexpectedly got counting wrapper: %T", tracked)
		}
		status := tracker.TrafficDrainStatus()
		if status.Unhanded != 0 || status.InFlightTCP != 0 || status.Rejected != 0 || status.CompletedTCP != 0 || status.UnprovableClosed != 0 || status.PacketUnsupported != 0 {
			t.Fatalf("retired auth branch changed gate: %+v", status)
		}
		tracker.SealTrafficDrain()
		if _, err := tracker.WaitTrafficDrain(context.Background()); err != nil {
			t.Fatalf("retired auth never-counted drain: %v", err)
		}
		t.Logf("TRAFFIC_DRAIN_RETIRED_AUTH status=%+v never_counted_no_candidate=true", status)
	})

	t.Run("unhanded_non_manager_bypass_close", func(t *testing.T) {
		tracker := NewSessionTracker()
		client, serverRaw := net.Pipe()
		t.Cleanup(func() {
			_ = client.Close()
			_ = serverRaw.Close()
		})
		metadata := drainTCPMetadata(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53})
		metadata.Inbound = "vless-id"
		// Simulate a route that gets a tracker-wrapped connection and is taken
		// over by a non-ConnectionManager handler (or opaque/unrecognized path):
		// the candidate is never admitted by the manager wrapper.
		tracked := tracker.RoutedConnection(ctx, serverRaw, metadata, nil, nil)
		status := tracker.TrafficDrainStatus()
		if status.Unhanded != 1 || status.InFlightTCP != 0 || status.CompletedTCP != 0 {
			t.Fatalf("non-manager bypass should leave candidate unhanded, status=%+v", status)
		}
		_ = tracked.Close()
		if err := drainWaitFor(2*time.Second, "non-manager bypass close", func() bool {
			status = tracker.TrafficDrainStatus()
			return status.Unhanded == 0 && status.UnprovableClosed == 1
		}); err != nil {
			t.Fatalf("non-manager bypass close not observed: %v status=%+v", err, status)
		}
		tracker.SealTrafficDrain()
		waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		status, err := tracker.WaitTrafficDrain(waitCtx)
		cancel()
		if !errors.Is(err, ErrTrafficDrainUnprovable) || status.UnprovableClosed != 1 {
			t.Fatalf("non-manager bypass must fail closed: err=%v status=%+v", err, status)
		}
		_ = drainTakeEmptyBatch(t, tracker)
		t.Logf("TRAFFIC_DRAIN_BYPASS status=%+v fail_closed=true", status)
	})
}

func TestTrafficDrainWrapperCoverage(t *testing.T) {
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: 42, Name: "alice"})
	metadata := adapter.InboundContext{
		Inbound:     "drain-in",
		InboundType: "vless",
		User:        "alice",
		Source:      M.ParseSocksaddr("127.0.0.1:12345"),
		Destination: M.ParseSocksaddr("127.0.0.1:443"),
		Network:     N.NetworkTCP,
	}
	t.Run("transparent_wrapper_completes", func(t *testing.T) {
		tracker := NewSessionTracker()
		client, server := net.Pipe()
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		tracked := tracker.RoutedConnection(ctx, server, metadata, nil, nil)
		outer := &drainTransparentConn{Conn: tracked}
		stub := &drainStubManager{syncCallCount: 1}
		wrapper := newTrafficDrainConnectionManager(stub, tracker)
		var originalCalls atomic.Int64
		wrapper.NewConnection(context.Background(), nil, outer, metadata, func(error) { originalCalls.Add(1) })
		status := tracker.TrafficDrainStatus()
		if calls, _ := stub.counts(); calls != 1 || status.CompletedTCP != 1 || status.InFlightTCP != 0 || status.Unhanded != 0 || originalCalls.Load() != 1 {
			t.Fatalf("transparent wrapper calls=%d status=%+v originalCalls=%d", calls, status, originalCalls.Load())
		}
		tracker.SealTrafficDrain()
		if _, err := tracker.WaitTrafficDrain(context.Background()); err != nil {
			t.Fatalf("transparent wrapper drain: %v", err)
		}
		t.Logf("TRAFFIC_DRAIN_WRAPPER mode=transparent status=%+v base_calls=1 onclose_once=true", status)
	})

	t.Run("opaque_wrapper_not_silent", func(t *testing.T) {
		tracker := NewSessionTracker()
		client, server := net.Pipe()
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		tracked := tracker.RoutedConnection(ctx, server, metadata, nil, nil)
		outer := &drainOpaqueConn{Conn: tracked}
		stub := &drainStubManager{}
		wrapper := newTrafficDrainConnectionManager(stub, tracker)
		wrapper.NewConnection(context.Background(), nil, outer, metadata, func(error) {})
		status := tracker.TrafficDrainStatus()
		if calls, _ := stub.counts(); calls != 1 || status.Unhanded != 1 || status.InFlightTCP != 0 || status.CompletedTCP != 0 {
			t.Fatalf("opaque wrapper calls=%d status=%+v, want unhanded candidate", calls, status)
		}
		tracker.SealTrafficDrain()
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		status, err := tracker.WaitTrafficDrain(timeoutCtx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || status.Unhanded != 1 {
			t.Fatalf("opaque wrapper wait err=%v status=%+v, want timeout with unhanded retained", err, status)
		}
		_ = outer.Close()
		if err := drainWaitFor(2*time.Second, "opaque close records unprovable", func() bool {
			return tracker.TrafficDrainStatus().UnprovableClosed == 1
		}); err != nil {
			t.Fatalf("opaque close not classified unprovable: %v status=%+v", err, tracker.TrafficDrainStatus())
		}
		_, err = tracker.WaitTrafficDrain(context.Background())
		if !errors.Is(err, ErrTrafficDrainUnprovable) {
			t.Fatalf("opaque wrapper must fail closed, got %v status=%+v", err, tracker.TrafficDrainStatus())
		}
		t.Logf("TRAFFIC_DRAIN_WRAPPER mode=opaque status=%+v unhandled_timeout=true fail_closed_unprovable=true", tracker.TrafficDrainStatus())
	})

	t.Run("unprotected_raw_connection_delegates", func(t *testing.T) {
		tracker := NewSessionTracker()
		client, server := net.Pipe()
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		stub := &drainStubManager{syncCallCount: 1}
		wrapper := newTrafficDrainConnectionManager(stub, tracker)
		var originalCalls atomic.Int64
		wrapper.NewConnection(context.Background(), nil, server, metadata, func(error) { originalCalls.Add(1) })
		status := tracker.TrafficDrainStatus()
		if calls, _ := stub.counts(); calls != 1 || status.Unhanded != 0 || status.InFlightTCP != 0 || status.UnprovableClosed != 0 || originalCalls.Load() != 1 {
			t.Fatalf("unprotected raw calls=%d status=%+v originalCalls=%d", calls, status, originalCalls.Load())
		}
		tracker.SealTrafficDrain()
		if _, err := tracker.WaitTrafficDrain(context.Background()); err != nil {
			t.Fatalf("unprotected raw drain: %v", err)
		}
	})

	t.Run("duplicate_onclose_once", func(t *testing.T) {
		tracker := NewSessionTracker()
		client, server := net.Pipe()
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		tracked := tracker.RoutedConnection(ctx, server, metadata, nil, nil)
		stub := &drainStubManager{syncCallCount: 2}
		wrapper := newTrafficDrainConnectionManager(stub, tracker)
		var originalCalls atomic.Int64
		wrapper.NewConnection(context.Background(), nil, tracked, metadata, func(error) { originalCalls.Add(1) })
		status := tracker.TrafficDrainStatus()
		if originalCalls.Load() != 1 || status.CompletedTCP != 1 || status.InFlightTCP != 0 {
			t.Fatalf("duplicate callback original=%d status=%+v", originalCalls.Load(), status)
		}
		tracker.SealTrafficDrain()
		if _, err := tracker.WaitTrafficDrain(context.Background()); err != nil {
			t.Fatalf("duplicate callback drain: %v", err)
		}
		t.Logf("TRAFFIC_DRAIN_WRAPPER mode=duplicate_onclose original_once=true status=%+v", status)
	})
}

func TestTrafficDrainConcurrentSealAndPacket(t *testing.T) {
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: 42, Name: "alice"})
	tcpMetadata := adapter.InboundContext{
		Inbound:     "drain-in",
		InboundType: "vless",
		User:        "alice",
		Source:      M.ParseSocksaddr("127.0.0.1:12345"),
		Destination: M.ParseSocksaddr("127.0.0.1:443"),
		Network:     N.NetworkTCP,
	}
	udpMetadata := adapter.InboundContext{
		Inbound:     "drain-udp",
		User:        "alice",
		Source:      M.ParseSocksaddr("127.0.0.1:12345"),
		Destination: M.ParseSocksaddr("127.0.0.1:53"),
		Network:     N.NetworkUDP,
	}

	t.Run("concurrent_seal_and_late_route", func(t *testing.T) {
		tracker := NewSessionTracker()
		stub := &drainStubManager{}
		wrapper := newTrafficDrainConnectionManager(stub, tracker)
		var pairs [][2]net.Conn
		defer func() {
			for _, p := range pairs {
				_ = p[0].Close()
				_ = p[1].Close()
			}
		}()
		for i := 0; i < 4; i++ {
			client, server := net.Pipe()
			pairs = append(pairs, [2]net.Conn{client, server})
			tracked := tracker.RoutedConnection(ctx, server, tcpMetadata, nil, nil)
			wrapper.NewConnection(context.Background(), nil, tracked, tcpMetadata, func(error) {})
		}
		status := tracker.TrafficDrainStatus()
		if status.InFlightTCP != 4 || status.Unhanded != 0 {
			t.Fatalf("setup status = %+v, want 4 inflight", status)
		}
		var sealWG sync.WaitGroup
		for i := 0; i < 8; i++ {
			sealWG.Add(1)
			go func() {
				defer sealWG.Done()
				tracker.SealTrafficDrain()
			}()
		}
		sealWG.Wait()
		status = tracker.TrafficDrainStatus()
		if !status.Sealed || status.InFlightTCP != 4 || status.CompletedTCP != 0 {
			t.Fatalf("after concurrent seal status = %+v", status)
		}
		// A new route after seal must be rejected before counters are handed out.
		lateClient, lateServer := net.Pipe()
		pairs = append(pairs, [2]net.Conn{lateClient, lateServer})
		late := tracker.RoutedConnection(ctx, lateServer, tcpMetadata, nil, nil)
		if _, ok := late.(*trafficDrainRejectedConn); !ok {
			t.Fatalf("post-seal RoutedConnection type = %T, want rejected marker", late)
		}
		if _, err := late.Write([]byte("x")); err == nil {
			t.Fatal("post-seal rejected connection is writable")
		}
		status = tracker.TrafficDrainStatus()
		if status.Rejected != 1 || status.Unhanded != 0 || status.InFlightTCP != 4 {
			t.Fatalf("post-seal rejected status = %+v", status)
		}
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		status, err := tracker.WaitTrafficDrain(timeoutCtx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || status.InFlightTCP != 4 {
			t.Fatalf("wait with pending inflight err=%v status=%+v", err, status)
		}
		stub.completeAll(nil)
		status, err = tracker.WaitTrafficDrain(context.Background())
		if err != nil || status.InFlightTCP != 0 || status.CompletedTCP != 4 {
			t.Fatalf("after callbacks err=%v status=%+v", err, status)
		}
		// Duplicate callback must not decrement counter twice or alter result.
		stub.completeAll(errors.New("duplicate"))
		status = tracker.TrafficDrainStatus()
		if status.InFlightTCP != 0 || status.CompletedTCP != 4 {
			t.Fatalf("duplicate callbacks mutated status = %+v", status)
		}
		t.Logf("TRAFFIC_DRAIN_SEAL status=%+v rejected_after_seal=true callbacks_once=true", status)
	})

	t.Run("concurrent_seal_route_no_false_success", func(t *testing.T) {
		tracker := NewSessionTracker()
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				if index%2 == 0 {
					tracker.SealTrafficDrain()
					return
				}
				client, server := net.Pipe()
				tracked := tracker.RoutedConnection(ctx, server, tcpMetadata, nil, nil)
				_ = client.Close()
				_ = tracked.Close()
				_ = server.Close()
			}(i)
		}
		wg.Wait()
		status := tracker.TrafficDrainStatus()
		if !status.Sealed {
			t.Fatalf("concurrent seal not set: %+v", status)
		}
		if status.Unhanded != 0 {
			t.Fatalf("concurrent route left unhanded candidates: %+v", status)
		}
		waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		status, err := tracker.WaitTrafficDrain(waitCtx)
		cancel()
		if err != nil && !errors.Is(err, ErrTrafficDrainUnprovable) {
			t.Fatalf("concurrent route unexpectedly failed with non-unprovable error: %v status=%+v", err, status)
		}
		if status.UnprovableClosed > 0 && err == nil {
			t.Fatalf("closed non-manager route silently treated as drained: %+v", status)
		}
		t.Logf("TRAFFIC_DRAIN_SEAL_RACE status=%+v fail_closed=%v", status, err != nil)
	})

	t.Run("seal_between_route_and_manager", func(t *testing.T) {
		tracker := NewSessionTracker()
		client, server := net.Pipe()
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		tracked := tracker.RoutedConnection(ctx, server, tcpMetadata, nil, nil)
		status := tracker.TrafficDrainStatus()
		if status.Unhanded != 1 || status.InFlightTCP != 0 {
			t.Fatalf("route-before-seal setup status=%+v", status)
		}
		tracker.SealTrafficDrain()
		stub := &drainStubManager{}
		wrapper := newTrafficDrainConnectionManager(stub, tracker)
		var originalCalls atomic.Int64
		wrapper.NewConnection(context.Background(), nil, tracked, tcpMetadata, func(error) { originalCalls.Add(1) })
		status = tracker.TrafficDrainStatus()
		calls, _ := stub.counts()
		if calls != 0 || status.Rejected != 1 || status.Unhanded != 0 || status.InFlightTCP != 0 || originalCalls.Load() != 1 {
			t.Fatalf("seal-before-manager calls=%d original=%d status=%+v", calls, originalCalls.Load(), status)
		}
		waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		status, err := tracker.WaitTrafficDrain(waitCtx)
		cancel()
		if err != nil || status.Rejected != 1 {
			t.Fatalf("seal-before-manager drain err=%v status=%+v", err, status)
		}
		t.Logf("TRAFFIC_DRAIN_SEAL_BETWEEN_ROUTE status=%+v base_called=false callback_once=true", status)
	})

	t.Run("revocation_keeps_managed_lease", func(t *testing.T) {
		tracker := NewSessionTracker()
		client, server := net.Pipe()
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		tracked := tracker.RoutedConnection(ctx, server, tcpMetadata, nil, nil)
		stub := &drainStubManager{}
		wrapper := newTrafficDrainConnectionManager(stub, tracker)
		wrapper.NewConnection(context.Background(), nil, tracked, tcpMetadata, func(error) {})
		if closed := tracker.CloseByUser("alice"); closed != 1 {
			t.Fatalf("CloseByUser = %d, want 1", closed)
		}
		status := tracker.TrafficDrainStatus()
		if len(tracker.Sessions()) != 0 || status.InFlightTCP != 1 || status.CompletedTCP != 0 || status.UnprovableClosed != 0 {
			t.Fatalf("revocation released managed lease: sessions=%d status=%+v", len(tracker.Sessions()), status)
		}
		tracker.SealTrafficDrain()
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		status, err := tracker.WaitTrafficDrain(timeoutCtx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || status.InFlightTCP != 1 {
			t.Fatalf("revocation wait err=%v status=%+v, want timeout retaining lease", err, status)
		}
		stub.completeAll(nil)
		status, err = tracker.WaitTrafficDrain(context.Background())
		if err != nil || status.CompletedTCP != 1 || status.InFlightTCP != 0 {
			t.Fatalf("managed completion after revocation err=%v status=%+v", err, status)
		}
		t.Logf("TRAFFIC_DRAIN_REVOCATION status=%+v session_close_did_not_release=true", status)
	})

	t.Run("packet_before_seal_unsupported", func(t *testing.T) {
		tracker := NewSessionTracker()
		packetConn := &drainPacketConn{}
		tracked := tracker.RoutedPacketConnection(context.Background(), packetConn, udpMetadata, nil, nil)
		stub := &drainStubManager{}
		wrapper := newTrafficDrainConnectionManager(stub, tracker)
		wrapper.NewPacketConnection(context.Background(), nil, tracked, udpMetadata, func(error) {})
		_, packetCalls := stub.counts()
		status := tracker.TrafficDrainStatus()
		if packetCalls != 1 || status.PacketUnsupported != 1 || status.Unhanded != 0 || status.InFlightTCP != 0 {
			t.Fatalf("packet before seal packetCalls=%d status=%+v", packetCalls, status)
		}
		tracker.SealTrafficDrain()
		waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		status, err := tracker.WaitTrafficDrain(waitCtx)
		cancel()
		if !errors.Is(err, ErrTrafficDrainPacketUnsupported) || status.PacketUnsupported != 1 {
			t.Fatalf("packet before seal must fail closed: err=%v status=%+v", err, status)
		}
		_ = tracked.Close()
		t.Logf("TRAFFIC_DRAIN_PACKET mode=before_seal status=%+v packet_calls=1 fail_closed=true", status)
	})

	t.Run("packet_after_seal_rejected", func(t *testing.T) {
		tracker := NewSessionTracker()
		tracker.SealTrafficDrain()
		packetConn := &drainPacketConn{}
		tracked := tracker.RoutedPacketConnection(context.Background(), packetConn, udpMetadata, nil, nil)
		if _, ok := tracked.(*trafficDrainRejectedPacketConn); !ok {
			t.Fatalf("post-seal packet type = %T, want rejected marker", tracked)
		}
		if !packetConn.closed.Load() {
			t.Fatal("post-seal packet underlying conn was not closed")
		}
		status := tracker.TrafficDrainStatus()
		if status.Rejected != 1 || status.Unhanded != 0 || status.PacketUnsupported != 0 {
			t.Fatalf("post-seal packet status = %+v", status)
		}
		stub := &drainStubManager{}
		wrapper := newTrafficDrainConnectionManager(stub, tracker)
		var callbackCalls atomic.Int64
		wrapper.NewPacketConnection(context.Background(), nil, tracked, udpMetadata, func(error) { callbackCalls.Add(1) })
		_, packetCalls := stub.counts()
		if packetCalls != 0 || callbackCalls.Load() != 1 {
			t.Fatalf("post-seal packet wrapper packetCalls=%d callback=%d, want 0/1", packetCalls, callbackCalls.Load())
		}
		waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		status, err := tracker.WaitTrafficDrain(waitCtx)
		cancel()
		if err != nil || status.Rejected != 1 || status.PacketUnsupported != 0 {
			t.Fatalf("post-seal packet rejected wait err=%v status=%+v", err, status)
		}
		t.Logf("TRAFFIC_DRAIN_PACKET mode=after_seal status=%+v base_called=false callback_once=true", status)
	})

	t.Run("packet_closed_bypass_and_old_tracker_isolation", func(t *testing.T) {
		oldTracker := NewSessionTracker()
		oldPacket := &drainPacketConn{}
		oldTracked := oldTracker.RoutedPacketConnection(context.Background(), oldPacket, udpMetadata, nil, nil)
		if err := oldTracked.Close(); err != nil {
			t.Fatalf("close old packet: %v", err)
		}
		oldStatus := oldTracker.TrafficDrainStatus()
		if oldStatus.PacketUnsupported != 1 || oldStatus.Unhanded != 0 {
			t.Fatalf("closed packet bypass status = %+v", oldStatus)
		}
		oldTracker.SealTrafficDrain()
		if _, err := oldTracker.WaitTrafficDrain(context.Background()); !errors.Is(err, ErrTrafficDrainPacketUnsupported) {
			t.Fatalf("closed packet bypass wait = %v, want packet unsupported", err)
		}
		// New tracker independent of old packet failure: normal TCP manager completion.
		newTracker := NewSessionTracker()
		client, server := net.Pipe()
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		tracked := newTracker.RoutedConnection(ctx, server, tcpMetadata, nil, nil)
		stub := &drainStubManager{syncCallCount: 1}
		wrapper := newTrafficDrainConnectionManager(stub, newTracker)
		wrapper.NewConnection(context.Background(), nil, tracked, tcpMetadata, func(error) {})
		newTracker.SealTrafficDrain()
		newStatus, err := newTracker.WaitTrafficDrain(context.Background())
		if err != nil || newStatus.CompletedTCP != 1 || newStatus.PacketUnsupported != 0 {
			t.Fatalf("new tracker affected by old packet gate: err=%v status=%+v", err, newStatus)
		}
		if oldTracker.TrafficDrainStatus().PacketUnsupported != 1 {
			t.Fatal("old tracker gate mutated by new tracker")
		}
		t.Logf("TRAFFIC_DRAIN_PACKET mode=closed_bypass old_status=%+v new_status=%+v isolated=true", oldStatus, newStatus)
	})
}
