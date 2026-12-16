package sharding

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Node is one sample shard node. It holds only its own per-client Grants and
// one control-channel secret; it has no database handle, DSN, or admin
// credential. Entry requests are authenticated by client credential hash and
// forwarded only to that client's bound egress.
type Node struct {
	id             NodeID
	secret         []byte
	now            func() time.Time
	proxy          *http.Client
	egressDial     func(ctx context.Context, network, addr string) (net.Conn, error)
	wireAccounting bool

	mu      sync.Mutex
	clients map[ClientID]*nodeClient
	tokens  map[string]ClientID

	authMu sync.Mutex
	nonces map[string]int64

	entryAddr     string
	controlURL    string
	entryServer   *http.Server
	controlServer *http.Server
	entryLn       net.Listener
	controlLn     net.Listener
}

type nodeClient struct {
	grant               Grant
	isolated            bool
	settled             bool
	ambiguous           string
	quotaBlocked        bool
	quotaInitial        int64
	inflight            int
	usage               Usage
	finalUsage          Usage
	finalRemainingQuota int64
	lastSeq             uint64
	lastCmdID           string
}

func (st *nodeClient) finalizeIfDrainedLocked() {
	if st.isolated && !st.settled && st.inflight == 0 && st.ambiguous == "" {
		st.settled = true
		st.finalUsage = st.usage
		st.finalRemainingQuota = st.grant.RemainingQuota
	}
}

// NewNode creates a stopped node. Start listens on random 127.0.0.1 ports.
func NewNode(id NodeID, secret string, now func() time.Time) *Node {
	if now == nil {
		now = time.Now
	}
	return &Node{
		id:      id,
		secret:  []byte(secret),
		now:     now,
		proxy:   newHTTPClient(3 * time.Second),
		clients: make(map[ClientID]*nodeClient),
		tokens:  make(map[string]ClientID),
		nonces:  make(map[string]int64),
	}
}

func newHTTPClient(timeout time.Duration) *http.Client {
	tr := &http.Transport{
		Proxy: nil, // loopback sample: never use environment proxies
		DialContext: (&net.Dialer{
			Timeout:   2 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:    16,
		IdleConnTimeout: 30 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			// Loopback proxy/egress/control calls must never follow a 3xx to
			// another target automatically.
			return http.ErrUseLastResponse
		},
	}
}

// Start binds the entry and control listeners on random loopback ports.
func (n *Node) Start() error {
	if strings.TrimSpace(string(n.id)) == "" {
		return ErrInvalidNode
	}
	if len(n.secret) == 0 {
		return errCmd(CodeUnauthorized, "node control secret is required")
	}
	entryLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	controlLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = entryLn.Close()
		return err
	}
	entryMux := http.NewServeMux()
	entryMux.HandleFunc("/", n.serveEntry)
	controlMux := http.NewServeMux()
	controlMux.HandleFunc("/v1/command", n.handleCommandHTTP)
	controlMux.HandleFunc("/v1/status", n.handleStatusHTTP)

	n.entryLn = entryLn
	n.controlLn = controlLn
	n.entryAddr = entryLn.Addr().String()
	n.controlURL = "http://" + controlLn.Addr().String()
	n.entryServer = &http.Server{Handler: entryMux}
	n.controlServer = &http.Server{Handler: controlMux}
	go func() { _ = n.entryServer.Serve(entryLn) }()
	go func() { _ = n.controlServer.Serve(controlLn) }()
	return nil
}

// SetEgressDialer installs an optional connection hook for egress forwarding.
// When set, the sample uses one connection per request (keep-alives disabled),
// accounts the exact wire bytes read and written on that connection (matching
// a tracker wrapping the same bytes), and waits for the connection lifecycle
// to close before freezing usage. It must be called before serving requests.
func (n *Node) SetEgressDialer(dial func(ctx context.Context, network, addr string) (net.Conn, error)) {
	n.mu.Lock()
	n.egressDial = dial
	n.wireAccounting = dial != nil
	tr := &http.Transport{
		Proxy:             nil,
		DialContext:       n.dialEgress,
		DisableKeepAlives: true,
		MaxIdleConns:      0,
	}
	oldTransport, _ := n.proxy.Transport.(*http.Transport)
	n.proxy = &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	n.mu.Unlock()
	if oldTransport != nil {
		oldTransport.CloseIdleConnections()
	}
}

func (n *Node) dialEgress(ctx context.Context, network, addr string) (net.Conn, error) {
	n.mu.Lock()
	dial := n.egressDial
	n.mu.Unlock()
	var (
		conn net.Conn
		err  error
	)
	if dial != nil {
		conn, err = dial(ctx, network, addr)
	} else {
		conn, err = (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, network, addr)
	}
	if err != nil {
		return nil, err
	}
	if meter, ok := ctx.Value(wireMeterContextKey{}).(*wireMeter); ok && meter != nil {
		wc := &countingConn{Conn: conn, meter: meter}
		meter.attach(wc)
		return wc, nil
	}
	return conn, nil
}

// EntryAddr is the node's client-facing loopback entry after Start.
func (n *Node) EntryAddr() string { return n.entryAddr }

// ControlURL is the node's authenticated control endpoint after Start.
func (n *Node) ControlURL() string { return n.controlURL }

// Close releases only this node's listeners and idle client connections.
func (n *Node) Close() error {
	var first error
	if n.entryServer != nil {
		if err := n.entryServer.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) && first == nil {
			first = err
		}
	}
	if n.controlServer != nil {
		if err := n.controlServer.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) && first == nil {
			first = err
		}
	}
	if n.proxy != nil {
		n.proxy.CloseIdleConnections()
	}
	return first
}

// ApplyCommand is the node's authenticated command state machine. The
// transport authenticates the coordinator first; this function enforces
// ownership, generation, sequence, replay, lease, and egress validity.
func (n *Node) ApplyCommand(cmd Command) (Ack, error) {
	if strings.TrimSpace(cmd.ID) == "" || cmd.Seq == 0 || cmd.ClientID == 0 {
		return Ack{}, errCmd(CodeInvalidCommand, "command identity is required")
	}
	if cmd.NodeID != n.id {
		return Ack{}, errCmd(CodeWrongOwner, "command targets another node")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.clients == nil {
		n.clients = make(map[ClientID]*nodeClient)
	}
	if n.tokens == nil {
		n.tokens = make(map[string]ClientID)
	}
	known := n.clients[cmd.ClientID]
	if known != nil {
		if cmd.Seq < known.lastSeq {
			return Ack{}, errCmd(CodeStaleCommand, "command sequence %d is older than %d", cmd.Seq, known.lastSeq)
		}
		if cmd.Seq == known.lastSeq {
			if cmd.ID == known.lastCmdID {
				return Ack{}, errCmd(CodeReplay, "command %s was already applied", cmd.ID)
			}
			return Ack{}, errCmd(CodeStaleCommand, "command sequence %d was already used", cmd.Seq)
		}
	}

	switch cmd.Op {
	case OpActivate:
		if known != nil && cmd.Generation <= known.grant.Generation {
			return Ack{}, errCmd(CodeStaleGeneration, "generation %d is not newer than %d", cmd.Generation, known.grant.Generation)
		}
		if known != nil && cmd.Generation > known.grant.Generation {
			if !known.isolated || !known.settled || known.inflight > 0 || known.ambiguous != "" {
				return Ack{}, errCmd(CodeOldUsageUnsettled, "previous generation on this node is not isolated and settled")
			}
		}
		egress, err := ValidateEgress(cmd.Egress)
		if err != nil {
			return Ack{}, err
		}
		if strings.TrimSpace(cmd.TokenHash) == "" {
			return Ack{}, errCmd(CodeInvalidGrant, "token hash is required")
		}
		if cmd.LeaseUntil <= n.now().UnixNano() {
			return Ack{}, errCmd(CodeExpiredLease, "lease is already expired")
		}
		if cmd.RemainingQuota < -1 {
			return Ack{}, errCmd(CodeInvalidQuota, "quota must be -1 or greater")
		}
		if other, ok := n.tokens[cmd.TokenHash]; ok && other != cmd.ClientID {
			return Ack{}, errCmd(CodeCredentialCollision, "credential hash already belongs to another client")
		}
		for otherID, other := range n.clients {
			if otherID == cmd.ClientID || other.isolated {
				continue
			}
			if other.grant.Egress == egress {
				return Ack{}, errCmd(CodeEgressInUse, "egress %s is already active for another client", egress)
			}
		}
		if known != nil && known.grant.TokenHash != cmd.TokenHash {
			if owner, ok := n.tokens[known.grant.TokenHash]; ok && owner == cmd.ClientID {
				delete(n.tokens, known.grant.TokenHash)
			}
		}
		next := &nodeClient{
			grant: Grant{
				ClientID:       cmd.ClientID,
				Generation:     cmd.Generation,
				TokenHash:      cmd.TokenHash,
				Egress:         egress,
				LeaseUntil:     cmd.LeaseUntil,
				RemainingQuota: cmd.RemainingQuota,
			},
			lastSeq:      cmd.Seq,
			lastCmdID:    cmd.ID,
			quotaInitial: cmd.RemainingQuota,
		}
		n.clients[cmd.ClientID] = next
		n.tokens[cmd.TokenHash] = cmd.ClientID
		return ackForState(cmd, next), nil

	case OpIsolate:
		if known == nil {
			return Ack{}, errCmd(CodeUnknownClient, "client has no grant on this node")
		}
		if cmd.Generation != known.grant.Generation {
			if cmd.Generation < known.grant.Generation {
				return Ack{}, errCmd(CodeStaleGeneration, "isolation targets stale generation")
			}
			return Ack{}, errCmd(CodeGenerationMismatch, "isolation generation does not match current grant")
		}
		known.isolated = true
		known.lastSeq = cmd.Seq
		known.lastCmdID = cmd.ID
		known.finalizeIfDrainedLocked()
		return ackForState(cmd, known), nil

	case OpRenew:
		if known == nil {
			return Ack{}, errCmd(CodeUnknownClient, "client has no grant on this node")
		}
		if cmd.Generation != known.grant.Generation {
			if cmd.Generation < known.grant.Generation {
				return Ack{}, errCmd(CodeStaleGeneration, "renew targets stale generation")
			}
			return Ack{}, errCmd(CodeGenerationMismatch, "renew generation does not match current grant")
		}
		if known.isolated {
			return Ack{}, errCmd(CodeClientIsolated, "isolated grant cannot be renewed")
		}
		if cmd.LeaseUntil <= n.now().UnixNano() {
			return Ack{}, errCmd(CodeExpiredLease, "renewed lease is already expired")
		}
		known.grant.LeaseUntil = cmd.LeaseUntil
		known.lastSeq = cmd.Seq
		known.lastCmdID = cmd.ID
		return ackForState(cmd, known), nil

	default:
		return Ack{}, errCmd(CodeInvalidOp, "unknown command operation")
	}
}

func ackForState(cmd Command, st *nodeClient) Ack {
	usage := st.usage
	remaining := st.grant.RemainingQuota
	if st.settled {
		usage = st.finalUsage
		remaining = st.finalRemainingQuota
	}
	return Ack{
		CommandID:      cmd.ID,
		NodeID:         cmd.NodeID,
		ClientID:       cmd.ClientID,
		Generation:     cmd.Generation,
		Seq:            cmd.Seq,
		Op:             cmd.Op,
		Isolated:       st.isolated,
		Draining:       st.isolated && !st.settled && st.ambiguous == "",
		Settled:        st.settled,
		Inflight:       st.inflight,
		Ambiguous:      st.ambiguous,
		LeaseUntil:     st.grant.LeaseUntil,
		RemainingQuota: remaining,
		Usage:          usage,
	}
}

// Status exposes only this node's local minimal grant state.
func (n *Node) Status(clientID ClientID) NodeStatus {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.statusLocked(clientID)
}

func (n *Node) statusLocked(clientID ClientID) NodeStatus {
	st := n.clients[clientID]
	if st == nil {
		return NodeStatus{NodeID: n.id, ClientID: clientID}
	}
	usage := st.usage
	remaining := st.grant.RemainingQuota
	if st.settled {
		usage = st.finalUsage
		remaining = st.finalRemainingQuota
	}
	return NodeStatus{
		NodeID:         n.id,
		ClientID:       clientID,
		Present:        true,
		Generation:     st.grant.Generation,
		Isolated:       st.isolated,
		Draining:       st.isolated && !st.settled && st.ambiguous == "",
		Settled:        st.settled,
		Inflight:       st.inflight,
		Ambiguous:      st.ambiguous,
		Egress:         st.grant.Egress,
		LeaseUntil:     st.grant.LeaseUntil,
		RemainingQuota: remaining,
		Usage:          usage,
	}
}

// VerifyControlRequest authenticates one signed control HTTP request and
// rejects reused nonces.
func (n *Node) verifyControlRequest(r *http.Request, body []byte) error {
	nodeID := r.Header.Get(controlNodeHeader)
	if nodeID == "" {
		return errCmd(CodeUnauthorized, "missing control node header")
	}
	if nodeID != string(n.id) {
		return errCmd(CodeWrongOwner, "control request targets another node")
	}
	tsText := r.Header.Get(controlTimestampHeader)
	ts, err := strconv.ParseInt(tsText, 10, 64)
	if err != nil {
		return errCmd(CodeUnauthorized, "invalid control timestamp")
	}
	now := time.Now().UnixNano()
	if now-ts > int64(controlMaxSkew) || ts-now > int64(controlMaxSkew) {
		return errCmd(CodeUnauthorized, "control timestamp outside allowed skew")
	}
	nonce := r.Header.Get(controlNonceHeader)
	if nonce == "" {
		return errCmd(CodeUnauthorized, "missing control nonce")
	}
	got := r.Header.Get(controlSignatureHeader)
	want := signControlRequest(n.secret, r.Method, r.URL.Path, nodeID, tsText, nonce, body)
	if !hmac.Equal([]byte(got), []byte(want)) {
		return errCmd(CodeUnauthorized, "invalid control signature")
	}
	n.authMu.Lock()
	defer n.authMu.Unlock()
	if n.nonces == nil {
		n.nonces = make(map[string]int64)
	}
	cutoff := time.Now().Add(-2 * controlMaxSkew).UnixNano()
	for k, seen := range n.nonces {
		if seen < cutoff {
			delete(n.nonces, k)
		}
	}
	if _, seen := n.nonces[nonce]; seen {
		return errCmd(CodeAuthReplay, "control request nonce was already used")
	}
	n.nonces[nonce] = time.Now().UnixNano()
	return nil
}

func controlHTTPStatus(err error) int {
	var cmdErr *CommandError
	if !errors.As(err, &cmdErr) {
		return http.StatusInternalServerError
	}
	switch cmdErr.Code {
	case CodeUnauthorized, CodeAuthReplay:
		return http.StatusUnauthorized
	case CodeInvalidCommand, CodeInvalidGrant, CodeInvalidEgress, CodeInvalidQuota, CodeInvalidOp:
		return http.StatusBadRequest
	case CodeWrongOwner:
		return http.StatusForbidden
	default:
		return http.StatusConflict
	}
}

func writeControlJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeControlError(w http.ResponseWriter, err error) {
	var cmdErr *CommandError
	if !errors.As(err, &cmdErr) {
		cmdErr = errCmd(CodeControlRejected, "%v", err)
	}
	writeControlJSON(w, controlHTTPStatus(err), cmdErr)
}

func readControlBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.Method != http.MethodPost {
		writeControlJSON(w, http.StatusMethodNotAllowed, errCmd(CodeInvalidCommand, "POST required"))
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeControlError(w, errCmd(CodeInvalidCommand, "read body: %v", err))
		return nil, false
	}
	return body, true
}

func (n *Node) handleCommandHTTP(w http.ResponseWriter, r *http.Request) {
	body, ok := readControlBody(w, r)
	if !ok {
		return
	}
	if err := n.verifyControlRequest(r, body); err != nil {
		writeControlError(w, err)
		return
	}
	var cmd Command
	if err := json.Unmarshal(body, &cmd); err != nil {
		writeControlError(w, errCmd(CodeInvalidCommand, "decode command: %v", err))
		return
	}
	ack, err := n.ApplyCommand(cmd)
	if err != nil {
		writeControlError(w, err)
		return
	}
	writeControlJSON(w, http.StatusOK, ack)
}

func (n *Node) handleStatusHTTP(w http.ResponseWriter, r *http.Request) {
	body, ok := readControlBody(w, r)
	if !ok {
		return
	}
	if err := n.verifyControlRequest(r, body); err != nil {
		writeControlError(w, err)
		return
	}
	var req StatusRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeControlError(w, errCmd(CodeInvalidCommand, "decode status request: %v", err))
		return
	}
	if req.NodeID != n.id {
		writeControlError(w, errCmd(CodeWrongOwner, "status request targets another node"))
		return
	}
	writeControlJSON(w, http.StatusOK, n.Status(req.ClientID))
}

// NodeEndpoint is one control-channel target and its per-node shared secret.
type NodeEndpoint struct {
	URL    string
	Secret string
}

// ControlClient implements NodeTransport over authenticated HTTP. Each node
// has a separate secret; it never shares a database credential.
type ControlClient struct {
	endpoints map[NodeID]NodeEndpoint
	client    *http.Client
}

// NewControlClient builds a control transport. A nil httpClient uses the
// loopback-friendly standard transport.
func NewControlClient(endpoints map[NodeID]NodeEndpoint, httpClient *http.Client) *ControlClient {
	copied := make(map[NodeID]NodeEndpoint, len(endpoints))
	for id, ep := range endpoints {
		copied[id] = ep
	}
	if httpClient == nil {
		httpClient = newHTTPClient(3 * time.Second)
	}
	return &ControlClient{endpoints: copied, client: httpClient}
}

// CloseIdleConnections releases pooled control connections.
func (c *ControlClient) CloseIdleConnections() {
	if c.client != nil {
		c.client.CloseIdleConnections()
	}
}

func randomNonce() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err == nil {
		return hex.EncodeToString(buf)
	}
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), fallbackNonce.Add(1))
}

var fallbackNonce atomic.Uint64

func (c *ControlClient) post(ctx context.Context, nodeID NodeID, path string, body []byte, out any) error {
	ep, ok := c.endpoints[nodeID]
	if !ok {
		return fmt.Errorf("sharding: no control endpoint for node %q", nodeID)
	}
	url := strings.TrimRight(ep.URL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	timestamp := strconv.FormatInt(time.Now().UnixNano(), 10)
	nonce := randomNonce()
	signature := signControlRequest([]byte(ep.Secret), http.MethodPost, path, string(nodeID), timestamp, nonce, body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(controlNodeHeader, string(nodeID))
	req.Header.Set(controlTimestampHeader, timestamp)
	req.Header.Set(controlNonceHeader, nonce)
	req.Header.Set(controlSignatureHeader, signature)

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var remote CommandError
		if json.Unmarshal(respBody, &remote) == nil && remote.Code != "" {
			return &remote
		}
		return errCmd(CodeControlRejected, "control HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("sharding: decode control response: %w", err)
	}
	return nil
}

// Apply sends one signed command and returns the node acknowledgement.
func (c *ControlClient) Apply(ctx context.Context, nodeID NodeID, cmd Command) (Ack, error) {
	body, err := json.Marshal(cmd)
	if err != nil {
		return Ack{}, err
	}
	var ack Ack
	if err := c.post(ctx, nodeID, "/v1/command", body, &ack); err != nil {
		return Ack{}, err
	}
	return ack, nil
}

// Status sends one signed status query for a single client.
func (c *ControlClient) Status(ctx context.Context, nodeID NodeID, clientID ClientID) (NodeStatus, error) {
	body, err := json.Marshal(StatusRequest{NodeID: nodeID, ClientID: clientID})
	if err != nil {
		return NodeStatus{}, err
	}
	var status NodeStatus
	if err := c.post(ctx, nodeID, "/v1/status", body, &status); err != nil {
		return NodeStatus{}, err
	}
	return status, nil
}

func bearerToken(r *http.Request) (string, bool) {
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return "", false
	}
	token := strings.TrimSpace(strings.TrimPrefix(auth, prefix))
	if token == "" {
		return "", false
	}
	return token, true
}

type entryError struct {
	Error string `json:"error"`
}

func denyEntry(w http.ResponseWriter, status int, code string) {
	writeControlJSON(w, status, entryError{Error: code})
}

func (n *Node) reserveQuota(clientID ClientID, generation uint64, want int64) int64 {
	if want <= 0 {
		return 0
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.clients[clientID]
	if st == nil || st.grant.Generation != generation {
		return 0
	}
	remaining := st.grant.RemainingQuota
	if remaining < 0 {
		return want
	}
	if remaining == 0 {
		return 0
	}
	if want > remaining {
		want = remaining
	}
	st.grant.RemainingQuota = remaining - want
	return want
}

func (n *Node) quotaUnlimited(clientID ClientID, generation uint64) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.clients[clientID]
	if st == nil || st.grant.Generation != generation {
		return false
	}
	return st.grant.RemainingQuota < 0
}

// reserveQuotaBounded reserves up to want bytes (capped per operation) before
// an underlying read/write. For finite balances it never reserves the last
// remaining bytes in one blocking operation when more than one byte is
// available: a blocked read leaves at least half for the same connection's
// write, and vice versa. It reports quotaLimited only when the final available
// byte was reserved (the caller then knows a concurrent overrun is possible
// if more bytes arrive).
func (n *Node) reserveQuotaBounded(clientID ClientID, generation uint64, want, capBytes int64) (int64, bool) {
	if want <= 0 {
		return 0, false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.clients[clientID]
	if st == nil || st.grant.Generation != generation {
		return 0, true
	}
	remaining := st.grant.RemainingQuota
	if remaining < 0 {
		return want, false
	}
	if remaining == 0 {
		return 0, true
	}
	limit := want
	if limit > capBytes {
		limit = capBytes
	}
	if remaining > 1 {
		// Fair-share the finite balance so a blocked operation cannot
		// monopolize the entire budget for the other direction, even when the
		// requested slice is smaller than all remaining bytes (e.g. 31 of 32).
		fair := remaining / 2
		if fair < 1 {
			fair = 1
		}
		if limit > fair {
			limit = fair
		}
		st.grant.RemainingQuota = remaining - limit
		return limit, false
	}
	// One byte left: reserve it; the caller cannot know EOF before reading.
	st.grant.RemainingQuota = 0
	return 1, true
}

func (n *Node) refundQuota(clientID ClientID, generation uint64, amount int64) {
	if amount <= 0 {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.clients[clientID]
	if st == nil || st.grant.Generation != generation {
		return
	}
	if st.grant.RemainingQuota < 0 {
		return
	}
	st.grant.RemainingQuota += amount
	if st.quotaInitial >= 0 && st.grant.RemainingQuota > st.quotaInitial {
		st.grant.RemainingQuota = st.quotaInitial
	}
}

const maxSampleBody = 1 << 20

// serveEntry authenticates a client credential and forwards only through that
// client's bound egress. There is no default or shared fallback egress.
//
// An in-flight request is counted for its exact (client, generation) before
// any body read or egress dial. OpIsolate stops new requests immediately but
// does not publish a final usage snapshot until every in-flight request has
// completed and no request accounting is ambiguous.
func (n *Node) serveEntry(w http.ResponseWriter, r *http.Request) {
	token, ok := bearerToken(r)
	if !ok {
		denyEntry(w, http.StatusUnauthorized, CodeUnknownClient)
		return
	}
	hash := CredentialHash(token)

	n.mu.Lock()
	clientID, ok := n.tokens[hash]
	if !ok {
		n.mu.Unlock()
		denyEntry(w, http.StatusUnauthorized, CodeUnknownClient)
		return
	}
	st := n.clients[clientID]
	if st == nil || st.grant.TokenHash != hash {
		n.mu.Unlock()
		denyEntry(w, http.StatusUnauthorized, CodeUnknownClient)
		return
	}
	if st.isolated {
		n.mu.Unlock()
		denyEntry(w, http.StatusForbidden, CodeClientIsolated)
		return
	}
	if n.now().UnixNano() >= st.grant.LeaseUntil {
		n.mu.Unlock()
		denyEntry(w, http.StatusServiceUnavailable, CodeExpiredLease)
		return
	}
	egress := strings.TrimSpace(st.grant.Egress)
	if egress == "" {
		n.mu.Unlock()
		denyEntry(w, http.StatusServiceUnavailable, CodeMissingEgress)
		return
	}
	if _, _, err := net.SplitHostPort(egress); err != nil {
		n.mu.Unlock()
		denyEntry(w, http.StatusBadGateway, CodeInvalidEgress)
		return
	}
	if st.grant.RemainingQuota == 0 || st.quotaBlocked {
		n.mu.Unlock()
		denyEntry(w, http.StatusTooManyRequests, "quota_exhausted")
		return
	}
	gen := st.grant.Generation
	wireAccounting := n.wireAccounting
	st.inflight++
	n.mu.Unlock()

	var (
		outcomeOK    bool
		exactFailure bool
		ambiguity    string
		upBytes      int64
		downBytes    int64
	)
	defer func() {
		n.finishEntry(clientID, gen, outcomeOK, exactFailure, upBytes, downBytes, ambiguity)
	}()

	// Read the inbound request body once before dialing the egress. This
	// avoids an async copy of the client body into the transport: a read
	// failure/cancel is explicitly ambiguous (fail closed) and no partial
	// body is ever sent to an egress after the handler returns.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxSampleBody+1))
	if err != nil {
		ambiguity = "request_body_read_failed"
		denyEntry(w, http.StatusBadGateway, "request_body_failed")
		return
	}
	if len(body) > maxSampleBody {
		ambiguity = "request_body_too_large"
		denyEntry(w, http.StatusRequestEntityTooLarge, "request_body_too_large")
		return
	}
	upBytes = int64(len(body))
	if !wireAccounting {
		reserved := n.reserveQuota(clientID, gen, int64(len(body)))
		if reserved < int64(len(body)) {
			if reserved > 0 {
				n.refundQuota(clientID, gen, reserved)
			}
			exactFailure = true
			denyEntry(w, http.StatusTooManyRequests, "quota_exhausted")
			return
		}
	}
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	target := "http://" + egress + r.URL.RequestURI()
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, target, bodyReader)
	if err != nil {
		ambiguity = "invalid_request"
		denyEntry(w, http.StatusBadGateway, "egress_unavailable")
		return
	}
	var meter *wireMeter
	if wireAccounting {
		meter = &wireMeter{node: n, clientID: clientID, generation: gen, closed: make(chan struct{})}
		outReq = outReq.WithContext(context.WithValue(outReq.Context(), wireMeterContextKey{}, meter))
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		outReq.Header.Set("Content-Type", ct)
	}
	// The client Authorization header is deliberately not forwarded to the
	// egress: each tenant only reaches its own bound loopback endpoint.
	resp, err := n.proxy.Do(outReq)
	if err != nil {
		ambiguity = "egress_forward_failed"
		if meter != nil {
			meter.cleanupOnError()
		}
		denyEntry(w, http.StatusBadGateway, "egress_unavailable")
		return
	}
	for k, values := range resp.Header {
		if strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Keep-Alive") || strings.EqualFold(k, "Transfer-Encoding") {
			continue
		}
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher := flusherOf(w)
	buf := make([]byte, 32*1024)
	var down int64
	var copyErr error
	quotaCut := false
	for {
		nRead, readErr := resp.Body.Read(buf)
		if nRead > 0 {
			writeSlice := buf[:nRead]
			if !wireAccounting {
				allowed := n.reserveQuota(clientID, gen, int64(nRead))
				if allowed < int64(nRead) {
					if allowed > 0 {
						written, _ := w.Write(buf[:allowed])
						if flusher != nil {
							flusher.Flush()
						}
						down += int64(written)
						if int64(written) < allowed {
							n.refundQuota(clientID, gen, allowed-int64(written))
						}
					}
					quotaCut = true
					break
				}
			}
			written, writeErr := w.Write(writeSlice)
			if flusher != nil {
				flusher.Flush()
			}
			if !wireAccounting && written < nRead {
				n.refundQuota(clientID, gen, int64(nRead-written))
			}
			down += int64(written)
			if writeErr != nil {
				copyErr = writeErr
				break
			}
			if written != nRead {
				copyErr = io.ErrShortWrite
				break
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			copyErr = readErr
			break
		}
	}
	if quotaCut {
		ambiguity = "quota_exceeded_mid_response"
		if meter != nil {
			meter.cleanupOnError()
		}
		abortHTTPResponse(w)
		return
	}
	if closeErr := resp.Body.Close(); closeErr != nil && copyErr == nil {
		copyErr = closeErr
		ambiguity = "response_close_failed"
	}
	if copyErr != nil {
		if ambiguity == "" {
			ambiguity = "response_copy_failed"
		}
		if meter != nil {
			meter.cleanupOnError()
		}
		return
	}
	if r.Context().Err() != nil {
		ambiguity = "request_canceled"
		if meter != nil {
			meter.cleanupOnError()
		}
		return
	}
	if meter != nil {
		if !meter.waitClosed(3 * time.Second) {
			meter.forceClose()
			ambiguity = "wire_lifecycle_unsettled"
			return
		}
		if closeErr := meter.closeResult(); closeErr != nil {
			ambiguity = "wire_close_failed"
			return
		}
		upBytes = meter.writeBytes.Load()
		downBytes = meter.readBytes.Load()
	} else {
		downBytes = down
	}
	outcomeOK = true
}

type wireMeterContextKey struct{}

var errWireQuotaExceeded = errors.New("sharding: quota exceeded")

type wireMeter struct {
	node       *Node
	clientID   ClientID
	generation uint64
	mu         sync.Mutex
	conn       *countingConn
	closed     chan struct{}
	closeOnce  sync.Once
	closeErr   error
	readBytes  atomic.Int64
	writeBytes atomic.Int64
}

func newWireMeter() *wireMeter {
	return &wireMeter{closed: make(chan struct{})}
}

func (m *wireMeter) attach(conn *countingConn) {
	m.mu.Lock()
	m.conn = conn
	m.mu.Unlock()
}

func (m *wireMeter) markClosed(err error) {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closeErr = err
		m.mu.Unlock()
		close(m.closed)
	})
}

func (m *wireMeter) closeResult() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closeErr
}

func (m *wireMeter) waitClosed(timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-m.closed:
		return true
	case <-timer.C:
		return false
	}
}

func (m *wireMeter) forceClose() {
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	} else {
		m.markClosed(nil)
	}
}

func (m *wireMeter) cleanupOnError() {
	m.mu.Lock()
	attached := m.conn != nil
	m.mu.Unlock()
	if !attached {
		m.markClosed(nil)
		return
	}
	if !m.waitClosed(200 * time.Millisecond) {
		m.forceClose()
		_ = m.waitClosed(200 * time.Millisecond)
	}
}

type countingConn struct {
	net.Conn
	meter *wireMeter

	mu           sync.Mutex
	active       int
	closing      bool
	closeStarted bool
	closeDone    bool
	closeErr     error
}

func (c *countingConn) beginOp() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing || c.closeStarted {
		return false
	}
	c.active++
	return true
}

func (c *countingConn) finishOp(read bool, n int) {
	if n > 0 {
		if read {
			c.meter.readBytes.Add(int64(n))
		} else {
			c.meter.writeBytes.Add(int64(n))
		}
	}
	c.mu.Lock()
	c.active--
	notify := c.closing && c.closeDone && c.active == 0
	err := c.closeErr
	c.mu.Unlock()
	if notify {
		c.meter.markClosed(err)
	}
}

const maxWireQuotaChunk = 4096

func (c *countingConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !c.beginOp() {
		return 0, net.ErrClosed
	}
	allowed := int64(len(p))
	quotaLimited := false
	if c.meter != nil && c.meter.node != nil {
		allowed, quotaLimited = c.meter.node.reserveQuotaBounded(c.meter.clientID, c.meter.generation, int64(len(p)), maxWireQuotaChunk)
		if allowed == 0 {
			c.finishOp(true, 0)
			return 0, errWireQuotaExceeded
		}
	}
	n, err := c.Conn.Read(p[:allowed])
	if c.meter != nil && c.meter.node != nil && allowed > int64(n) {
		c.meter.node.refundQuota(c.meter.clientID, c.meter.generation, allowed-int64(n))
	}
	c.finishOp(true, n)
	if err == nil && quotaLimited && int64(n) == allowed {
		err = errWireQuotaExceeded
	}
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !c.beginOp() {
		return 0, net.ErrClosed
	}
	if c.meter == nil || c.meter.node == nil || c.meter.node.quotaUnlimited(c.meter.clientID, c.meter.generation) {
		n, err := c.Conn.Write(p)
		c.finishOp(false, n)
		return n, err
	}
	total := 0
	for total < len(p) {
		remain := p[total:]
		want := int64(len(remain))
		if want > maxWireQuotaChunk {
			want = maxWireQuotaChunk
		}
		allowed, _ := c.meter.node.reserveQuotaBounded(c.meter.clientID, c.meter.generation, want, maxWireQuotaChunk)
		if allowed == 0 {
			c.finishOp(false, total)
			return total, errWireQuotaExceeded
		}
		n, err := c.Conn.Write(remain[:allowed])
		if c.meter.node != nil && allowed > int64(n) {
			c.meter.node.refundQuota(c.meter.clientID, c.meter.generation, allowed-int64(n))
		}
		total += n
		if err != nil {
			c.finishOp(false, total)
			return total, err
		}
		if int64(n) < allowed {
			c.finishOp(false, total)
			return total, io.ErrShortWrite
		}
	}
	c.finishOp(false, total)
	return total, nil
}

func (c *countingConn) Close() error {
	c.mu.Lock()
	if c.closeStarted {
		err := c.closeErr
		c.mu.Unlock()
		return err
	}
	c.closeStarted = true
	c.closing = true
	c.mu.Unlock()

	err := c.Conn.Close()

	c.mu.Lock()
	c.closeErr = err
	c.closeDone = true
	notify := c.active == 0
	c.mu.Unlock()
	if notify {
		c.meter.markClosed(err)
	}
	return err
}

func abortHTTPResponse(w http.ResponseWriter) {
	if hijacker, ok := w.(http.Hijacker); ok {
		if conn, _, err := hijacker.Hijack(); err == nil {
			_ = conn.Close()
			return
		}
	}
	// Fallback: net/http closes the connection if a handler panics with this value.
	panic(http.ErrAbortHandler)
}

type flushWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
}

func flusherOf(w http.ResponseWriter) http.Flusher {
	if f, ok := w.(http.Flusher); ok {
		return f
	}
	return nil
}

func (fw flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if fw.flusher != nil {
		fw.flusher.Flush()
	}
	return n, err
}

// finishEntry records the outcome of one in-flight request and, once the
// generation is isolated with no remaining in-flight request and no ambiguous
// accounting, freezes the final snapshot used for settlement.
func (n *Node) finishEntry(clientID ClientID, generation uint64, ok, exactFailure bool, upBytes, downBytes int64, ambiguity string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.clients[clientID]
	if st == nil || st.grant.Generation != generation {
		return
	}
	if st.inflight > 0 {
		st.inflight--
	}
	if ok && ambiguity == "" {
		st.usage.Requests++
		st.usage.BytesUp += upBytes
		st.usage.BytesDown += downBytes
	} else if exactFailure && ambiguity == "" {
		// Deterministically rejected before any upstream forwarding; no usage
		// or ambiguity change.
	} else {
		if ambiguity == "" {
			ambiguity = "request_failed"
		}
		if st.ambiguous == "" {
			st.ambiguous = ambiguity
		}
		if st.grant.RemainingQuota >= 0 {
			// Uncertain usage on a finite quota cannot keep serving: fail closed.
			st.quotaBlocked = true
		}
	}
	st.finalizeIfDrainedLocked()
}
