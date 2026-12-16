package core

import (
	"net"
	"sync/atomic"

	"github.com/sagernet/sing-box/route"
	N "github.com/sagernet/sing/common/network"
)

func (m *trafficDrainConnectionManager) canDrainLocalPacket(conn N.PacketConn) bool {
	_, fixedManager := m.ConnectionManager.(*route.ConnectionManager)
	_, directSession := conn.(*sessionPacketConn)
	return m.localPacketDrain && fixedManager && directSession
}

func (t *SessionTracker) completeLocalPacketDrain(session *Session) {
	t.access.Lock()
	defer t.access.Unlock()
	candidate := &session.trafficDrain
	if candidate.network != trafficDrainNetworkPacket || candidate.state != trafficDrainCandidateManagedPacket {
		return
	}
	// Unlink may precede the last write. If this drops the final source
	// reference, fold the atomics before making the completion visible.
	if t.sessions[session.ID] != session {
		session.releaseUsageSourceLocked()
	}
	candidate.state = trafficDrainCandidateCompletedPacket
	t.trafficDrain.inFlightPacket--
	t.trafficDrain.completedPacket++
	t.notifyTrafficDrainLocked()
}

// trafficDrainPacketConn belongs exclusively to the fixed route manager call.
// Router interrupts and SessionTracker retain the original connection, so their
// Close calls never count here. The pinned manager closes its inbound argument
// once in each packetConnectionCopy, after CopyPacket returns and all of its
// counter callbacks have run. Its optional timeouts cancel the copy context
// or return a read error; neither closes this private wrapper independently.
// Keep the original packet unwrap and counting paths available to CopyPacket.
// Recheck these contracts before enabling this with another dependency version.
type trafficDrainPacketConn struct {
	N.PacketConn
	tracker     *SessionTracker
	session     *Session
	copyStarted atomic.Bool
	copyCloses  atomic.Int32
}

func (c *trafficDrainPacketConn) Upstream() any           { return c.PacketConn }
func (c *trafficDrainPacketConn) ReaderReplaceable() bool { return true }
func (c *trafficDrainPacketConn) WriterReplaceable() bool { return true }

func (c *trafficDrainPacketConn) PacketConnHandshakeSuccess(remote net.PacketConn) error {
	// The original manager launches no copies until this callback succeeds.
	if err := N.ReportPacketConnHandshakeSuccess(c.PacketConn, remote); err != nil {
		return err
	}
	c.copyStarted.Store(true)
	return nil
}

func (c *trafficDrainPacketConn) Close() error {
	err := c.PacketConn.Close()
	if c.copyStarted.Load() && c.copyCloses.Add(1) == 2 {
		c.tracker.completeLocalPacketDrain(c.session)
	}
	return err
}
