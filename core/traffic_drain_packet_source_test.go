package core

import (
	"bytes"
	"context"
	"errors"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

// udpFinalPacketClient drives the real direct outbound copy loop over a local
// loopback UDP peer. Upload and reply payload sizes are chosen by the test so
// the existing session/source counters advance by exact known bytes.
type udpFinalPacketClient struct {
	drainPacketConn
	destination M.Socksaddr
	uploads     chan []byte
	writes      chan []byte
	readEnd     chan struct{}
	stop        chan struct{}
	endOnce     sync.Once
	closeOnce   sync.Once
}

func (c *udpFinalPacketClient) ReadPacket(packet *buf.Buffer) (M.Socksaddr, error) {
	select {
	case payload := <-c.uploads:
		_, err := packet.Write(payload)
		return c.destination, err
	case <-c.readEnd:
		return M.Socksaddr{}, net.ErrClosed
	case <-c.stop:
		return M.Socksaddr{}, net.ErrClosed
	}
}

func (c *udpFinalPacketClient) WritePacket(packet *buf.Buffer, _ M.Socksaddr) error {
	data := append([]byte(nil), packet.Bytes()...)
	packet.Release()
	select {
	case c.writes <- data:
		return nil
	case <-c.stop:
		return net.ErrClosed
	}
}

func (c *udpFinalPacketClient) endInput() {
	c.endOnce.Do(func() { close(c.readEnd) })
}

func (c *udpFinalPacketClient) Close() error {
	c.endInput()
	c.closeOnce.Do(func() { close(c.stop) })
	return c.drainPacketConn.Close()
}

func udpFinalRound(t *testing.T, client *udpFinalPacketClient, peer *net.UDPConn, upload, reply []byte) {
	t.Helper()
	select {
	case client.uploads <- upload:
	case <-time.After(time.Second):
		t.Fatal("enqueue packet upload timed out")
	}
	received := make([]byte, 64)
	_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, addr, err := peer.ReadFromUDP(received)
	if err != nil || !bytes.Equal(received[:n], upload) {
		t.Fatalf("loopback upload = %q err=%v, want %q", received[:n], err, upload)
	}
	if _, err := peer.WriteToUDP(reply, addr); err != nil {
		t.Fatalf("loopback reply: %v", err)
	}
	select {
	case got := <-client.writes:
		if !bytes.Equal(got, reply) {
			t.Fatalf("loopback download = %q, want %q", got, reply)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("loopback reply was not delivered to the session")
	}
}

func TestTrafficDrainUnmanagedPacketFinalSample(t *testing.T) {
	for _, mode := range []string{"default", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			server, tracker := drainStartCoreServer(t, drainTestConfig())
			box := server.GetInstance()
			manager := service.FromContext[adapter.ConnectionManager](server.GetCtx()).(*trafficDrainConnectionManager)
			manager.localPacketDrain = true
			outbound, ok := box.Outbound().Outbound("direct")
			if !ok {
				t.Fatal("local direct not available")
			}
			peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			meta := adapter.InboundContext{
				Inbound: "in-a", User: "shared", RouteOutbound: "direct", Network: N.NetworkUDP,
				Source:      M.ParseSocksaddr("127.0.0.1:12345"),
				Destination: M.SocksaddrFromNet(peer.LocalAddr()).Unwrap(),
			}
			client := &udpFinalPacketClient{
				destination: meta.Destination,
				uploads:     make(chan []byte),
				writes:      make(chan []byte, 4),
				readEnd:     make(chan struct{}),
				stop:        make(chan struct{}),
			}
			trackedRaw := tracker.RoutedPacketConnection(context.Background(), client, meta, nil, nil)
			tracked, ok := trackedRaw.(*sessionPacketConn)
			if !ok {
				t.Fatalf("tracked packet connection = %T", trackedRaw)
			}
			session := tracked.session
			key := unmanagedSourceKey{inbound: "in-a", origin: TrafficOriginUnknown}
			tracker.access.Lock()
			entry := tracker.unmanagedSources["shared"][key]
			tracker.access.Unlock()
			if entry == nil {
				t.Fatal("unmanaged packet source was not registered")
			}
			var callbacks atomic.Int32
			manager.NewPacketConnection(context.Background(), outbound, tracked, meta, func(error) {
				callbacks.Add(1)
			})

			udpFinalRound(t, client, peer, []byte("up"), []byte("dwn"))
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 2, 3)

			tracker.access.Lock()
			removed := tracker.removeSessionLocked(session)
			tracker.access.Unlock()
			if !removed {
				t.Fatal("could not unlink the in-flight packet session")
			}
			udpFinalRound(t, client, peer, []byte("later"), []byte("sevens!"))
			if got := tracker.UserSpeedSnapshot([]string{"shared"}).Users["shared"]; got != (UserTraffic{Up: 7, Down: 10}) {
				t.Fatalf("cumulative traffic = %+v, want 7/10", got)
			}
			release := parkTrafficSourceFinalizers(t)
			udpFinalRound(t, client, peer, []byte("elevenbytes"), []byte("thirteenbytes"))
			tracker.SealTrafficDrain()
			timedCtx, cancel := context.WithDeadline(context.Background(), time.Now())
			status, err := tracker.WaitTrafficDrain(timedCtx)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || status.InFlightPacket != 1 || status.CompletedPacket != 0 {
				t.Fatalf("before completion: status=%+v err=%v", status, err)
			}
			if entry.acked != (userTrafficTotal{up: 2, down: 3}) {
				t.Fatalf("timeout advanced the watermark: %+v", entry.acked)
			}
			if _, pending := tracker.PendingTrafficBatch(); pending {
				t.Fatal("timeout created a pending batch")
			}
			timedCtx, cancel = context.WithDeadline(context.Background(), time.Now())
			status, err = tracker.WaitTrafficDrain(timedCtx)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || status.InFlightPacket != 1 || status.CompletedPacket != 0 {
				t.Fatalf("timeout retry changed target state: status=%+v err=%v", status, err)
			}
			client.endInput()
			waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			status, err = tracker.WaitTrafficDrain(waitCtx)
			cancel()
			if err != nil || status.InFlightPacket != 0 || status.CompletedPacket != 1 || status.PacketUnsupported != 0 || callbacks.Load() != 1 {
				t.Fatalf("after completion: status=%+v callbacks=%d err=%v", status, callbacks.Load(), err)
			}
			trackedRaw, tracked, session, client = nil, nil, nil, nil
			deadline := time.Now().Add(2 * time.Second)
			for entry.current.Value() != nil || entry.holders != 1 {
				if time.Now().After(deadline) {
					t.Fatalf("did not reach weak clearing with finalizer parked: weak=%t holders=%d", entry.current.Value() == nil, entry.holders)
				}
				runtime.GC()
				runtime.Gosched()
				time.Sleep(time.Millisecond)
			}
			t.Log("drain succeeded with weak reference cleared and finalizer still parked")
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 16, 20)
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 0, 0)
			release()
			waitUnmanagedFinalizers(t, tracker)
			retryCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			retry, retryErr := tracker.WaitTrafficDrain(retryCtx)
			cancel()
			if retryErr != nil || retry != status {
				t.Fatalf("drain retry: status=%+v err=%v", retry, retryErr)
			}
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 0, 0)
			if got := totalUnmanagedSourceEntries(tracker); got != 0 {
				t.Fatalf("acked sources retained: %d", got)
			}
			for _, names := range [][]string{{"shared"}, nil} {
				if got := tracker.UserSpeedSnapshot(names).Users["shared"]; got != (UserTraffic{Up: 18, Down: 23}) {
					t.Errorf("cumulative traffic, filter %v = %+v, want 18/23", names, got)
				}
			}
		})
	}
}

type udpSyntheticPacketClient struct {
	drainPacketConn
	end       chan struct{}
	stop      chan struct{}
	endOnce   sync.Once
	closeOnce sync.Once
}

func (c *udpSyntheticPacketClient) ReadPacket(*buf.Buffer) (M.Socksaddr, error) {
	select {
	case <-c.end:
		return M.Socksaddr{}, net.ErrClosed
	case <-c.stop:
		return M.Socksaddr{}, net.ErrClosed
	}
}

func (c *udpSyntheticPacketClient) WritePacket(packet *buf.Buffer, _ M.Socksaddr) error {
	packet.Release()
	return nil
}

func (c *udpSyntheticPacketClient) endInput() {
	c.endOnce.Do(func() { close(c.end) })
}

func (c *udpSyntheticPacketClient) Close() error {
	c.endInput()
	c.closeOnce.Do(func() { close(c.stop) })
	return c.drainPacketConn.Close()
}

type managedPacketTestSession struct {
	session *Session
	write   func(int64, int64)
	tracked *sessionPacketConn
	client  *udpSyntheticPacketClient
	meta    adapter.InboundContext
}

func newManagedPacketTestSession(t *testing.T, tracker *SessionTracker, name, inbound string, destination M.Socksaddr) *managedPacketTestSession {
	t.Helper()
	meta := testSessionMetadata(name, "")
	meta.Inbound = inbound
	meta.RouteOutbound = "direct"
	meta.Network = N.NetworkUDP
	meta.Destination = destination
	session, reads, writes := tracker.newSessionWithContext(context.Background(), meta, nil, nil, N.NetworkUDP)
	if session == nil {
		t.Fatal("synthetic packet admission failed")
	}
	write := func(up, down int64) {
		for _, counter := range reads {
			counter.Add(up)
		}
		for _, counter := range writes {
			counter.Add(down)
		}
	}
	client := &udpSyntheticPacketClient{end: make(chan struct{}), stop: make(chan struct{})}
	tracked := &sessionPacketConn{
		PacketConn: bufio.NewInt64CounterPacketConn(client, reads, nil, writes, nil),
		tracker:    tracker,
		session:    session,
	}
	if !tracker.attachSessionCloser(session, tracked) {
		t.Fatal("could not publish packet session closer")
	}
	return &managedPacketTestSession{session: session, write: write, tracked: tracked, client: client, meta: meta}
}

func TestTrafficDrainUnmanagedPacketReusedSource(t *testing.T) {
	for _, mode := range []string{"default", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			server, tracker := drainStartCoreServer(t, drainTestConfig())
			box := server.GetInstance()
			manager := service.FromContext[adapter.ConnectionManager](server.GetCtx()).(*trafficDrainConnectionManager)
			manager.localPacketDrain = true
			outbound, ok := box.Outbound().Outbound("direct")
			if !ok {
				t.Fatal("local direct not available")
			}
			peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			destination := M.SocksaddrFromNet(peer.LocalAddr()).Unwrap()
			release := parkTrafficSourceFinalizers(t)
			key := unmanagedSourceKey{inbound: "in-a", origin: TrafficOriginUnknown}

			first := newManagedPacketTestSession(t, tracker, "shared", "in-a", destination)
			tracker.access.Lock()
			entry := tracker.unmanagedSources["shared"][key]
			tracker.access.Unlock()
			if entry == nil {
				t.Fatal("first unmanaged packet source was not registered")
			}
			first.write(2, 3)
			var firstCallbacks atomic.Int32
			manager.NewPacketConnection(context.Background(), outbound, first.tracked, first.meta, func(error) {
				firstCallbacks.Add(1)
			})
			first.client.endInput()
			if err := drainWaitFor(2*time.Second, "first packet completion", func() bool {
				status := tracker.TrafficDrainStatus()
				return status.CompletedPacket == 1 && status.InFlightPacket == 0
			}); err != nil {
				t.Fatalf("first completion: %v status=%+v", err, tracker.TrafficDrainStatus())
			}
			if firstCallbacks.Load() != 1 {
				t.Fatalf("first packet callbacks = %d, want 1", firstCallbacks.Load())
			}
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 2, 3)
			first = nil
			deadline := time.Now().Add(2 * time.Second)
			for entry.current.Value() != nil || entry.holders != 1 {
				if time.Now().After(deadline) {
					t.Fatalf("first holder did not clear with finalizer parked: weak=%t holders=%d", entry.current.Value() == nil, entry.holders)
				}
				runtime.GC()
				runtime.Gosched()
				time.Sleep(time.Millisecond)
			}

			second := newManagedPacketTestSession(t, tracker, "shared", "in-a", destination)
			third := newManagedPacketTestSession(t, tracker, "shared", "in-a", destination)
			if second.session.usageSource != entry || third.session.usageSource != entry || entry.holders != 2 || entry.refs != 2 {
				t.Fatalf("reused packet source state: second=%p third=%p entry=%p holders=%d refs=%d",
					second.session.usageSource, third.session.usageSource, entry, entry.holders, entry.refs)
			}
			var secondCallbacks, thirdCallbacks atomic.Int32
			manager.NewPacketConnection(context.Background(), outbound, second.tracked, second.meta, func(error) {
				secondCallbacks.Add(1)
			})
			manager.NewPacketConnection(context.Background(), outbound, third.tracked, third.meta, func(error) {
				thirdCallbacks.Add(1)
			})
			if status := tracker.TrafficDrainStatus(); status.InFlightPacket != 2 || status.Unhanded != 0 {
				t.Fatalf("two reused packet leases = %+v", status)
			}
			tracker.access.Lock()
			removedSecond := tracker.removeSessionLocked(second.session)
			removedThird := tracker.removeSessionLocked(third.session)
			tracker.access.Unlock()
			if !removedSecond || !removedThird {
				t.Fatalf("unlink reused packet sessions: second=%t third=%t", removedSecond, removedThird)
			}
			second.write(5, 7)
			third.write(11, 13)
			tracker.SealTrafficDrain()

			timedCtx, cancel := context.WithDeadline(context.Background(), time.Now())
			status, err := tracker.WaitTrafficDrain(timedCtx)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || status.InFlightPacket != 2 || status.CompletedPacket != 1 {
				t.Fatalf("before reused completion: status=%+v err=%v", status, err)
			}
			if entry.acked != (userTrafficTotal{up: 2, down: 3}) {
				t.Fatalf("reused timeout advanced the watermark: %+v", entry.acked)
			}
			if _, pending := tracker.PendingTrafficBatch(); pending {
				t.Fatal("reused timeout created a pending batch")
			}
			timedCtx, cancel = context.WithDeadline(context.Background(), time.Now())
			status, err = tracker.WaitTrafficDrain(timedCtx)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || status.InFlightPacket != 2 || status.CompletedPacket != 1 {
				t.Fatalf("reused timeout retry changed target state: status=%+v err=%v", status, err)
			}

			second.client.endInput()
			if err := drainWaitFor(2*time.Second, "second packet completion", func() bool {
				status := tracker.TrafficDrainStatus()
				return status.CompletedPacket == 2 && status.InFlightPacket == 1
			}); err != nil {
				t.Fatalf("second completion: %v status=%+v", err, tracker.TrafficDrainStatus())
			}
			if secondCallbacks.Load() != 1 || thirdCallbacks.Load() != 0 {
				t.Fatalf("callbacks after second: second=%d third=%d", secondCallbacks.Load(), thirdCallbacks.Load())
			}
			if entry.acked != (userTrafficTotal{up: 2, down: 3}) {
				t.Fatalf("partial completion advanced the watermark: %+v", entry.acked)
			}
			timedCtx, cancel = context.WithDeadline(context.Background(), time.Now())
			status, err = tracker.WaitTrafficDrain(timedCtx)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || status.InFlightPacket != 1 || status.CompletedPacket != 2 {
				t.Fatalf("partial retry status=%+v err=%v", status, err)
			}

			third.client.endInput()
			waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			status, err = tracker.WaitTrafficDrain(waitCtx)
			cancel()
			if err != nil || status.InFlightPacket != 0 || status.CompletedPacket != 3 || status.PacketUnsupported != 0 ||
				secondCallbacks.Load() != 1 || thirdCallbacks.Load() != 1 {
				t.Fatalf("reused final drain=%+v callbacks=%d/%d err=%v", status, secondCallbacks.Load(), thirdCallbacks.Load(), err)
			}

			second, third = nil, nil
			deadline = time.Now().Add(2 * time.Second)
			for entry.current.Value() != nil || entry.holders != 2 {
				if time.Now().After(deadline) {
					t.Fatalf("both reused holders should await finalization before sampling: weak=%t holders=%d", entry.current.Value() == nil, entry.holders)
				}
				runtime.GC()
				runtime.Gosched()
				time.Sleep(time.Millisecond)
			}
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 16, 20)
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 0, 0)
			release()
			waitUnmanagedFinalizers(t, tracker)
			retryCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			retry, retryErr := tracker.WaitTrafficDrain(retryCtx)
			cancel()
			if retryErr != nil || retry != status {
				t.Fatalf("reused drain retry: status=%+v err=%v", retry, retryErr)
			}
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 0, 0)
			if got := totalUnmanagedSourceEntries(tracker); got != 0 {
				t.Fatalf("reused packet source retained after ACK: %d", got)
			}
			if got := tracker.UserSpeedSnapshot(nil).Users["shared"]; got != (UserTraffic{Up: 18, Down: 23}) {
				t.Fatalf("reused packet cumulative traffic = %+v, want 18/23", got)
			}
		})
	}
}
