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
	id     NodeID
	secret []byte
	now    func() time.Time
	proxy  *http.Client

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
	grant     Grant
	isolated  bool
	usage     Usage
	lastSeq   uint64
	lastCmdID string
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
	return &http.Client{Transport: tr, Timeout: timeout}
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
		if known != nil && known.grant.TokenHash != cmd.TokenHash {
			if owner, ok := n.tokens[known.grant.TokenHash]; ok && owner == cmd.ClientID {
				delete(n.tokens, known.grant.TokenHash)
			}
		}
		n.clients[cmd.ClientID] = &nodeClient{
			grant: Grant{
				ClientID:       cmd.ClientID,
				Generation:     cmd.Generation,
				TokenHash:      cmd.TokenHash,
				Egress:         egress,
				LeaseUntil:     cmd.LeaseUntil,
				RemainingQuota: cmd.RemainingQuota,
			},
			lastSeq:   cmd.Seq,
			lastCmdID: cmd.ID,
		}
		n.tokens[cmd.TokenHash] = cmd.ClientID
		return ackFor(cmd, false, Usage{}, cmd.LeaseUntil, cmd.RemainingQuota), nil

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
		return ackFor(cmd, true, known.usage, known.grant.LeaseUntil, known.grant.RemainingQuota), nil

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
		return ackFor(cmd, false, known.usage, known.grant.LeaseUntil, known.grant.RemainingQuota), nil

	default:
		return Ack{}, errCmd(CodeInvalidOp, "unknown command operation")
	}
}

func ackFor(cmd Command, isolated bool, usage Usage, leaseUntil, remainingQuota int64) Ack {
	return Ack{
		CommandID:      cmd.ID,
		NodeID:         cmd.NodeID,
		ClientID:       cmd.ClientID,
		Generation:     cmd.Generation,
		Seq:            cmd.Seq,
		Op:             cmd.Op,
		Isolated:       isolated,
		LeaseUntil:     leaseUntil,
		RemainingQuota: remainingQuota,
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
	return NodeStatus{
		NodeID:         n.id,
		ClientID:       clientID,
		Present:        true,
		Generation:     st.grant.Generation,
		Isolated:       st.isolated,
		Egress:         st.grant.Egress,
		LeaseUntil:     st.grant.LeaseUntil,
		RemainingQuota: st.grant.RemainingQuota,
		Usage:          st.usage,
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

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// serveEntry authenticates a client credential and forwards only through that
// client's bound egress. There is no default or shared fallback egress.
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
	if st.grant.RemainingQuota == 0 {
		n.mu.Unlock()
		denyEntry(w, http.StatusTooManyRequests, "quota_exhausted")
		return
	}
	gen := st.grant.Generation
	n.mu.Unlock()

	var bodyReader io.Reader
	up := &countingReader{r: http.NoBody}
	if r.Body != nil {
		up.r = r.Body
	}
	bodyReader = up
	target := "http://" + egress + r.URL.RequestURI()
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, target, bodyReader)
	if err != nil {
		denyEntry(w, http.StatusBadGateway, "egress_unavailable")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		outReq.Header.Set("Content-Type", ct)
	}
	// The client Authorization header is deliberately not forwarded to the
	// egress: each tenant only reaches its own bound loopback endpoint.
	resp, err := n.proxy.Do(outReq)
	if err != nil {
		denyEntry(w, http.StatusBadGateway, "egress_unavailable")
		return
	}
	defer resp.Body.Close()
	for k, values := range resp.Header {
		if strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Keep-Alive") || strings.EqualFold(k, "Transfer-Encoding") {
			continue
		}
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	down, _ := io.Copy(w, resp.Body)

	// ponytail: usage and quota are local post-forward counters; concurrent
	// in-flight bytes can briefly overshoot quota. Production needs durable
	// reservation/settlement through UsageConfirmer and the accounting path.
	n.mu.Lock()
	if cur := n.clients[clientID]; cur != nil && cur.grant.Generation == gen {
		cur.usage.Requests++
		cur.usage.BytesUp += up.n
		cur.usage.BytesDown += down
		if cur.grant.RemainingQuota > 0 {
			cur.grant.RemainingQuota -= up.n + down
			if cur.grant.RemainingQuota < 0 {
				cur.grant.RemainingQuota = 0
			}
		}
	}
	n.mu.Unlock()
}
