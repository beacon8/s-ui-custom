package service

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	NodeRingCapacity    = 360 // 360 * 10s = 60 minutes
	NodeRingMinInterval = 10  // seconds between ring buffer points

	HandshakeMaxSkewSeconds = 120
	HandshakeNonceTTL       = 5 * time.Minute
	HandshakeMaxNonces      = 50000
)

var (
	ErrNodeOffline     = errors.New("node offline")
	ErrNodeNoTunnel    = errors.New("node has no active tunnel")
	ErrHandshakeSkew   = errors.New("handshake timestamp expired")
	ErrHandshakeReplay = errors.New("handshake nonce replayed")
	ErrHandshakeSig    = errors.New("invalid handshake signature")
)

// NodeControlMessage is exchanged over yamux control stream (Stream 1) as NDJSON.
type NodeControlMessage struct {
	Type     string               `json:"type"`
	Snapshot *NodeMetricsSnapshot `json:"snapshot,omitempty"`
	Mode     string               `json:"mode,omitempty"`
}

// NodeRuntimeState is the in-memory view of a node held by NodeRegistry.
type NodeRuntimeState struct {
	Online      bool                 `json:"online"`
	ConnectedAt int64                `json:"connectedAt"`
	LastSeenAt  int64                `json:"lastSeenAt"`
	Capability  string               `json:"capability"`
	Snapshot    *NodeMetricsSnapshot `json:"snapshot,omitempty"`
}

type nodeEntry struct {
	online      bool
	connectedAt int64
	lastSeenAt  int64
	capability  string
	snapshot    *NodeMetricsSnapshot
	ring        []NodeMetricPoint
	ringHead    int // next write position
	ringLen     int
	session     *yamux.Session
	controlConn net.Conn
	sendMu      sync.Mutex
	prevSent    uint64
	prevRecv    uint64
	prevNetAt   time.Time
	hasPrevNet  bool
}

func (e *nodeEntry) pushPoint(snap NodeMetricsSnapshot) {
	if e.ring == nil {
		e.ring = make([]NodeMetricPoint, NodeRingCapacity)
	}
	ts := snap.Timestamp
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	if e.ringLen > 0 {
		lastIdx := (e.ringHead - 1 + NodeRingCapacity) % NodeRingCapacity
		if ts-e.ring[lastIdx].Timestamp < NodeRingMinInterval {
			return
		}
	}
	var memPct float64
	if snap.MemTotal > 0 {
		memPct = float64(snap.MemUsed) * 100 / float64(snap.MemTotal)
	}
	pt := NodeMetricPoint{
		Timestamp:  ts,
		CpuPercent: snap.CpuPercent,
		MemPercent: memPct,
		NetUpBps:   snap.NetUpBps,
		NetDownBps: snap.NetDownBps,
	}
	e.ring[e.ringHead] = pt
	e.ringHead = (e.ringHead + 1) % NodeRingCapacity
	if e.ringLen < NodeRingCapacity {
		e.ringLen++
	}
}

func (e *nodeEntry) history() []NodeMetricPoint {
	if e.ringLen == 0 {
		return []NodeMetricPoint{}
	}
	out := make([]NodeMetricPoint, e.ringLen)
	start := (e.ringHead - e.ringLen + NodeRingCapacity) % NodeRingCapacity
	for i := 0; i < e.ringLen; i++ {
		out[i] = e.ring[(start+i)%NodeRingCapacity]
	}
	return out
}

// DeriveAgentKey derives the HMAC key stored in the database (`secret_hash`).
// Storing only SHA-256(rawSecret) prevents raw secret disclosure if the DB leaks
// while still supporting replay-resistant HMAC handshake verification.
func DeriveAgentKey(rawSecret string) string {
	sum := sha256.Sum256([]byte(rawSecret))
	return hex.EncodeToString(sum[:])
}

// SignAgentHandshake computes HMAC-SHA256(derivedKey, nodeKey\nts\nnonce\nmode).
func SignAgentHandshake(derivedKey, nodeKey, ts, nonce, mode string) string {
	mac := hmac.New(sha256.New, []byte(derivedKey))
	mac.Write([]byte(nodeKey))
	mac.Write([]byte("\n"))
	mac.Write([]byte(ts))
	mac.Write([]byte("\n"))
	mac.Write([]byte(nonce))
	mac.Write([]byte("\n"))
	mac.Write([]byte(mode))
	return hex.EncodeToString(mac.Sum(nil))
}

// NodeRegistry stores online agent tunnels, latest snapshots, 1-hour ring buffers,
// and the bounded handshake nonce replay cache.
type NodeRegistry struct {
	mu     sync.RWMutex
	nodes  map[string]*nodeEntry
	nonces map[string]time.Time
}

func NewNodeRegistry() *NodeRegistry {
	return &NodeRegistry{
		nodes:  make(map[string]*nodeEntry),
		nonces: make(map[string]time.Time),
	}
}

var DefaultNodeRegistry = NewNodeRegistry()

func (r *NodeRegistry) entryLocked(nodeKey string) *nodeEntry {
	e, ok := r.nodes[nodeKey]
	if !ok {
		e = &nodeEntry{}
		r.nodes[nodeKey] = e
	}
	return e
}

// VerifyAgentHandshake validates timestamp skew, HMAC signature, and nonce uniqueness.
func (r *NodeRegistry) VerifyAgentHandshake(secretHash, nodeKey, tsStr, nonce, mode, sigHex string, now time.Time) error {
	if secretHash == "" || nodeKey == "" || tsStr == "" || nonce == "" || mode == "" || sigHex == "" {
		return ErrHandshakeSig
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return ErrHandshakeSkew
	}
	diff := now.Unix() - ts
	if diff < 0 {
		diff = -diff
	}
	if diff > HandshakeMaxSkewSeconds {
		return ErrHandshakeSkew
	}
	expected := SignAgentHandshake(secretHash, nodeKey, tsStr, nonce, mode)
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(expected)), []byte(strings.ToLower(sigHex))) != 1 {
		return ErrHandshakeSig
	}
	return r.recordNonce(nodeKey+":"+nonce, now)
}

func (r *NodeRegistry) recordNonce(key string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if exp, exists := r.nonces[key]; exists && now.Before(exp) {
		return ErrHandshakeReplay
	}
	if len(r.nonces) >= HandshakeMaxNonces {
		for k, exp := range r.nonces {
			if !now.Before(exp) {
				delete(r.nonces, k)
			}
		}
		if len(r.nonces) >= HandshakeMaxNonces {
			// Evict oldest arbitrary entry to stay strictly bounded.
			for k := range r.nonces {
				delete(r.nonces, k)
				break
			}
		}
	}
	r.nonces[key] = now.Add(HandshakeNonceTTL)
	return nil
}

// RegisterAgentSession installs a live yamux session for nodeKey, smoothly closing
// any previous session. The returned cleanup only marks offline if this exact
// session is still current.
func (r *NodeRegistry) RegisterAgentSession(nodeKey, capability string, session *yamux.Session, controlConn net.Conn) func() {
	now := time.Now().Unix()
	var oldSession *yamux.Session
	var oldControl net.Conn

	r.mu.Lock()
	e := r.entryLocked(nodeKey)
	oldSession = e.session
	oldControl = e.controlConn
	e.session = session
	e.controlConn = controlConn
	e.online = true
	e.connectedAt = now
	e.lastSeenAt = now
	if capability != "" {
		e.capability = capability
	}
	r.mu.Unlock()

	if oldControl != nil && oldControl != controlConn {
		_ = oldControl.Close()
	}
	if oldSession != nil && oldSession != session {
		_ = oldSession.Close()
	}

	return func() {
		r.MarkOffline(nodeKey, session)
	}
}

// RecordSnapshot updates a node's latest snapshot and appends to its ring buffer.
func (r *NodeRegistry) RecordSnapshot(nodeKey string, snap NodeMetricsSnapshot, markOnline bool) {
	now := time.Now().Unix()
	if snap.Timestamp <= 0 {
		snap.Timestamp = now
	}
	snapCopy := snap
	if snap.LocalIpv4 != nil {
		snapCopy.LocalIpv4 = append([]string(nil), snap.LocalIpv4...)
	}
	if snap.LocalIpv6 != nil {
		snapCopy.LocalIpv6 = append([]string(nil), snap.LocalIpv6...)
	}

	r.mu.Lock()
	e := r.entryLocked(nodeKey)
	if markOnline {
		e.online = true
		if e.connectedAt == 0 {
			e.connectedAt = now
		}
	}
	e.lastSeenAt = now
	e.snapshot = &snapCopy
	e.pushPoint(snapCopy)
	r.mu.Unlock()
}

// RecordPullBandwidth computes real-time up/down Bps for pull-mode nodes from cumulative counters.
func (r *NodeRegistry) RecordPullBandwidth(nodeKey string, sent, recv uint64, at time.Time) (upBps, downBps uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.entryLocked(nodeKey)
	if e.hasPrevNet {
		dt := at.Sub(e.prevNetAt).Seconds()
		if dt > 0 {
			if sent >= e.prevSent {
				upBps = uint64(float64(sent-e.prevSent) / dt)
			}
			if recv >= e.prevRecv {
				downBps = uint64(float64(recv-e.prevRecv) / dt)
			}
		}
	}
	e.prevSent = sent
	e.prevRecv = recv
	e.prevNetAt = at
	e.hasPrevNet = true
	return upBps, downBps
}

// MarkOffline marks a node offline. If expectedSession is non-nil, only marks
// offline when the currently registered session pointer matches.
func (r *NodeRegistry) MarkOffline(nodeKey string, expectedSession *yamux.Session) {
	r.mu.Lock()
	e, ok := r.nodes[nodeKey]
	if !ok {
		r.mu.Unlock()
		return
	}
	if expectedSession != nil && e.session != expectedSession {
		r.mu.Unlock()
		return
	}
	sess := e.session
	ctrl := e.controlConn
	e.online = false
	e.session = nil
	e.controlConn = nil
	r.mu.Unlock()

	if ctrl != nil {
		_ = ctrl.Close()
	}
	if sess != nil {
		_ = sess.Close()
	}
}

// Disconnect closes any active tunnel for nodeKey without deleting history.
func (r *NodeRegistry) Disconnect(nodeKey string) {
	r.MarkOffline(nodeKey, nil)
}

// Delete removes all runtime state and closes any active tunnel for nodeKey.
func (r *NodeRegistry) Delete(nodeKey string) {
	r.mu.Lock()
	e, ok := r.nodes[nodeKey]
	if ok {
		delete(r.nodes, nodeKey)
	}
	r.mu.Unlock()
	if ok {
		if e.controlConn != nil {
			_ = e.controlConn.Close()
		}
		if e.session != nil {
			_ = e.session.Close()
		}
	}
}

// OpenStream opens a new yamux proxy stream to the connected agent node.
func (r *NodeRegistry) OpenStream(nodeKey string) (net.Conn, error) {
	r.mu.RLock()
	e, ok := r.nodes[nodeKey]
	if !ok || !e.online || e.session == nil {
		r.mu.RUnlock()
		return nil, ErrNodeOffline
	}
	sess := e.session
	r.mu.RUnlock()

	stream, err := sess.OpenStream()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNodeOffline, err)
	}
	return stream, nil
}

// SendControl writes a single NDJSON control command to the node's control stream.
func (r *NodeRegistry) SendControl(nodeKey string, msg NodeControlMessage) error {
	r.mu.RLock()
	e, ok := r.nodes[nodeKey]
	if !ok || !e.online || e.controlConn == nil {
		r.mu.RUnlock()
		return ErrNodeOffline
	}
	ctrl := e.controlConn
	r.mu.RUnlock()

	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	e.sendMu.Lock()
	defer e.sendMu.Unlock()
	_ = ctrl.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err = ctrl.Write(data)
	_ = ctrl.SetWriteDeadline(time.Time{})
	return err
}

// GetState returns a copy of the node's runtime state.
func (r *NodeRegistry) GetState(nodeKey string) NodeRuntimeState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.nodes[nodeKey]
	if !ok {
		return NodeRuntimeState{}
	}
	st := NodeRuntimeState{
		Online:      e.online,
		ConnectedAt: e.connectedAt,
		LastSeenAt:  e.lastSeenAt,
		Capability:  e.capability,
	}
	if e.snapshot != nil {
		cp := *e.snapshot
		if e.snapshot.LocalIpv4 != nil {
			cp.LocalIpv4 = append([]string(nil), e.snapshot.LocalIpv4...)
		}
		if e.snapshot.LocalIpv6 != nil {
			cp.LocalIpv6 = append([]string(nil), e.snapshot.LocalIpv6...)
		}
		st.Snapshot = &cp
	}
	return st
}

// History returns the ordered (oldest to newest) ring buffer points for nodeKey.
func (r *NodeRegistry) History(nodeKey string) []NodeMetricPoint {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.nodes[nodeKey]
	if !ok {
		return []NodeMetricPoint{}
	}
	return e.history()
}
