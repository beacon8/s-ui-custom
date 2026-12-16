package sharding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- synthetic fixture -------------------------------------------------------

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Unix(1_800_000_000, 0)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type egressMarker struct {
	Egress        string `json:"egress"`
	Path          string `json:"path"`
	Query         string `json:"query"`
	Method        string `json:"method"`
	AuthForwarded bool   `json:"authForwarded"`
}

type testEgress struct {
	label  string
	server *httptest.Server
	hits   atomic.Int64
}

func newTestEgress(t *testing.T, label string) *testEgress {
	t.Helper()
	e := &testEgress{label: label}
	e.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(egressMarker{
			Egress:        e.label,
			Path:          r.URL.Path,
			Query:         r.URL.RawQuery,
			Method:        r.Method,
			AuthForwarded: r.Header.Get("Authorization") != "",
		})
	}))
	t.Cleanup(e.server.Close)
	return e
}

func (e *testEgress) Addr() string {
	return strings.TrimPrefix(e.server.URL, "http://")
}

func (e *testEgress) Hits() int64 { return e.hits.Load() }

type faultTransport struct {
	mu          sync.Mutex
	inner       NodeTransport
	down        bool
	beforeApply func(ctx context.Context, node NodeID, cmd Command) error
	afterApply  func(ctx context.Context, node NodeID, cmd Command, ack Ack, err error) (Ack, error)
	afterStatus func(ctx context.Context, node NodeID, clientID ClientID, status NodeStatus, err error) (NodeStatus, error)

	commands    []Command
	acks        []Ack
	statusCalls int
}

func (f *faultTransport) setDown(down bool) {
	f.mu.Lock()
	f.down = down
	f.mu.Unlock()
}

func (f *faultTransport) Apply(ctx context.Context, node NodeID, cmd Command) (Ack, error) {
	f.mu.Lock()
	down := f.down
	before := f.beforeApply
	after := f.afterApply
	f.mu.Unlock()
	if down {
		return Ack{}, errors.New("simulated control plane disconnect")
	}
	if before != nil {
		if err := before(ctx, node, cmd); err != nil {
			return Ack{}, err
		}
	}
	f.mu.Lock()
	f.commands = append(f.commands, cmd)
	f.mu.Unlock()
	ack, err := f.inner.Apply(ctx, node, cmd)
	if after != nil {
		ack, err = after(ctx, node, cmd, ack, err)
	}
	f.mu.Lock()
	if err == nil {
		f.acks = append(f.acks, ack)
	}
	f.mu.Unlock()
	return ack, err
}

func (f *faultTransport) Status(ctx context.Context, node NodeID, clientID ClientID) (NodeStatus, error) {
	f.mu.Lock()
	down := f.down
	after := f.afterStatus
	f.statusCalls++
	f.mu.Unlock()
	if down {
		return NodeStatus{}, errors.New("simulated control plane disconnect")
	}
	status, err := f.inner.Status(ctx, node, clientID)
	if after != nil {
		status, err = after(ctx, node, clientID, status, err)
	}
	return status, err
}

func (f *faultTransport) commandList() []Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Command, len(f.commands))
	copy(out, f.commands)
	return out
}

func (f *faultTransport) countCommands(op Op, client ClientID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, cmd := range f.commands {
		if cmd.Op == op && (client == 0 || cmd.ClientID == client) {
			count++
		}
	}
	return count
}

// memoryConfirmer is a simulated settlement boundary test double. It records
// observed snapshots and returns deterministic synthetic receipts only; it is
// not a real accounting settlement implementation.
type memoryConfirmer struct {
	mu        sync.Mutex
	confirms  []SettlementRequest
	receipts  map[string]string
	failErr   error
	onConfirm func(SettlementRequest) error
}

func (m *memoryConfirmer) setFail(err error) {
	m.mu.Lock()
	m.failErr = err
	m.mu.Unlock()
}

func (m *memoryConfirmer) requests() []SettlementRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SettlementRequest, len(m.confirms))
	copy(out, m.confirms)
	return out
}

func (m *memoryConfirmer) Confirm(_ context.Context, req SettlementRequest) (string, error) {
	m.mu.Lock()
	hook := m.onConfirm
	fail := m.failErr
	m.mu.Unlock()
	if hook != nil {
		if err := hook(req); err != nil {
			return "", err
		}
	}
	if fail != nil {
		return "", fail
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.confirms = append(m.confirms, req)
	if m.receipts == nil {
		m.receipts = make(map[string]string)
	}
	key := strconv.FormatUint(uint64(req.ClientID), 10) + "/" + string(req.NodeID) + "/" + strconv.FormatUint(req.Generation, 10)
	if id, ok := m.receipts[key]; ok {
		return id, nil
	}
	id := "simulated-settlement-receipt"
	m.receipts[key] = id
	return id, nil
}

type shardFixture struct {
	t         *testing.T
	clock     *testClock
	nodeA     *Node
	nodeB     *Node
	secretA   string
	secretB   string
	control   *ControlClient
	transport *faultTransport
	coord     *Coordinator
	confirmer *memoryConfirmer
	client    *http.Client
}

func newFixture(t *testing.T) *shardFixture {
	t.Helper()
	clock := newTestClock()
	secretA := "node-a-control-secret-synthetic"
	secretB := "node-b-control-secret-synthetic"
	nodeA := NewNode("node-a", secretA, clock.Now)
	nodeB := NewNode("node-b", secretB, clock.Now)
	if err := nodeA.Start(); err != nil {
		t.Fatalf("start node-a: %v", err)
	}
	if err := nodeB.Start(); err != nil {
		_ = nodeA.Close()
		t.Fatalf("start node-b: %v", err)
	}
	control := NewControlClient(map[NodeID]NodeEndpoint{
		"node-a": {URL: nodeA.ControlURL(), Secret: secretA},
		"node-b": {URL: nodeB.ControlURL(), Secret: secretB},
	}, nil)
	ft := &faultTransport{inner: control}
	confirmer := &memoryConfirmer{}
	coord := NewCoordinator(ft, confirmer, clock.Now)
	if err := coord.RegisterNodeEntry("node-a", nodeA.EntryAddr()); err != nil {
		t.Fatalf("register node-a entry: %v", err)
	}
	if err := coord.RegisterNodeEntry("node-b", nodeB.EntryAddr()); err != nil {
		t.Fatalf("register node-b entry: %v", err)
	}
	f := &shardFixture{
		t:         t,
		clock:     clock,
		nodeA:     nodeA,
		nodeB:     nodeB,
		secretA:   secretA,
		secretB:   secretB,
		control:   control,
		transport: ft,
		coord:     coord,
		confirmer: confirmer,
		client:    newHTTPClient(3 * time.Second),
	}
	t.Cleanup(func() {
		_ = nodeA.Close()
		_ = nodeB.Close()
		control.CloseIdleConnections()
		f.client.CloseIdleConnections()
	})
	return f
}

type entryReply struct {
	status  int
	marker  egressMarker
	raw     string
	errCode string
}

func (f *shardFixture) request(entryAddr, token, path string) entryReply {
	f.t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+entryAddr+path, nil)
	if err != nil {
		f.t.Fatalf("build entry request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		f.t.Fatalf("entry request %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatalf("read entry response: %v", err)
	}
	reply := entryReply{status: resp.StatusCode, raw: string(body)}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, &reply.marker); err != nil {
			f.t.Fatalf("decode egress marker %q: %v", string(body), err)
		}
	} else {
		var ee entryError
		if json.Unmarshal(body, &ee) == nil {
			reply.errCode = ee.Error
		}
	}
	return reply
}

func knownClientCount(n *Node) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.clients)
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %q, got nil", code)
	}
	var cmdErr *CommandError
	if !errors.As(err, &cmdErr) || cmdErr.Code != code {
		t.Fatalf("expected error code %q, got %v", code, err)
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for signal")
	}
}

func requireEntryMarker(t *testing.T, reply entryReply, egress, query string) {
	t.Helper()
	if reply.status != http.StatusOK {
		t.Fatalf("entry status = %d body=%s", reply.status, reply.raw)
	}
	if reply.marker.Egress != egress {
		t.Fatalf("egress marker = %q, want %q", reply.marker.Egress, egress)
	}
	if query != "" && reply.marker.Query != query {
		t.Fatalf("query marker = %q, want %q", reply.marker.Query, query)
	}
	if reply.marker.AuthForwarded {
		t.Fatal("client Authorization header was forwarded to egress")
	}
}

func requireEntryDenied(t *testing.T, reply entryReply, status int, code string) {
	t.Helper()
	if reply.status != status {
		t.Fatalf("entry status = %d, want %d body=%s", reply.status, status, reply.raw)
	}
	if reply.errCode != code {
		t.Fatalf("entry error code = %q, want %q body=%s", reply.errCode, code, reply.raw)
	}
}

func requireEntryBodyNotOK(t *testing.T, reply entryReply) {
	t.Helper()
	if reply.status == http.StatusOK {
		t.Fatalf("expected denied entry request, got 200 body=%s", reply.raw)
	}
}

// --- sample: two clients, two nodes, loopback markers, migration --------------

func TestSampleTwoNodeOwnershipForwardAndMigrate(t *testing.T) {
	f := newFixture(t)
	egressA1 := newTestEgress(t, "egress-alice-node-a")
	egressB2 := newTestEgress(t, "egress-bob-node-b")
	egressA2 := newTestEgress(t, "egress-alice-node-b")

	const (
		alice      = ClientID(1001)
		bob        = ClientID(1002)
		tokenAlice = "synthetic-alice-token-0001"
		tokenBob   = "synthetic-bob-token-0002"
	)
	ctx := context.Background()

	ackAlice, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), time.Hour, -1)
	requireNoError(t, err)
	if ackAlice.NodeID != "node-a" || ackAlice.ClientID != alice || ackAlice.Generation != 1 || ackAlice.Seq == 0 || ackAlice.Isolated {
		t.Fatalf("unexpected alice assign ack: %+v", ackAlice)
	}
	ackBob, err := f.coord.Assign(ctx, bob, "node-b", CredentialHash(tokenBob), egressB2.Addr(), time.Hour, -1)
	requireNoError(t, err)
	if ackBob.NodeID != "node-b" || ackBob.Generation != 1 || ackBob.Isolated {
		t.Fatalf("unexpected bob assign ack: %+v", ackBob)
	}

	// Each node initially receives only its own client's minimal grant.
	if got := knownClientCount(f.nodeA); got != 1 {
		t.Fatalf("node-a grant count = %d, want 1", got)
	}
	if got := knownClientCount(f.nodeB); got != 1 {
		t.Fatalf("node-b grant count = %d, want 1", got)
	}
	initialAlice := f.nodeA.Status(alice)
	if !initialAlice.Present || initialAlice.Generation != 1 || initialAlice.Isolated || initialAlice.Egress != egressA1.Addr() {
		t.Fatalf("unexpected initial alice status: %+v", initialAlice)
	}

	owner, entry, err := f.coord.Entry(alice)
	requireNoError(t, err)
	if owner != "node-a" || entry != f.nodeA.EntryAddr() {
		t.Fatalf("alice entry = %s %s, want node-a", owner, entry)
	}
	requireEntryMarker(t, f.request(entry, tokenAlice, "/whoami?rid=alice-first"), "egress-alice-node-a", "rid=alice-first")
	if egressA1.Hits() != 1 || egressB2.Hits() != 0 || egressA2.Hits() != 0 {
		t.Fatalf("unexpected initial egress hits: A1=%d B2=%d A2=%d", egressA1.Hits(), egressB2.Hits(), egressA2.Hits())
	}

	owner, entry, err = f.coord.Entry(bob)
	requireNoError(t, err)
	if owner != "node-b" || entry != f.nodeB.EntryAddr() {
		t.Fatalf("bob entry = %s %s, want node-b", owner, entry)
	}
	requireEntryMarker(t, f.request(entry, tokenBob, "/whoami?rid=bob-first"), "egress-bob-node-b", "rid=bob-first")
	if egressB2.Hits() != 1 {
		t.Fatalf("bob egress hits = %d, want 1", egressB2.Hits())
	}

	// Wrong or missing credentials never reach any egress.
	requireEntryDenied(t, f.request(f.nodeA.EntryAddr(), "wrong-"+tokenAlice, "/whoami"), http.StatusUnauthorized, CodeUnknownClient)
	requireEntryDenied(t, f.request(f.nodeA.EntryAddr(), "", "/whoami"), http.StatusUnauthorized, CodeUnknownClient)
	if egressA1.Hits() != 1 || egressB2.Hits() != 1 || egressA2.Hits() != 0 {
		t.Fatalf("denied request hit an egress: A1=%d B2=%d A2=%d", egressA1.Hits(), egressB2.Hits(), egressA2.Hits())
	}

	// Migrate Alice to node-b with its new bound loopback egress.
	requireNoError(t, f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Hour, -1))

	ownAlice, ok := f.coord.Ownership(alice)
	if !ok || !ownAlice.Assigned || ownAlice.Owner != "node-b" || ownAlice.Generation != 2 || ownAlice.MigrationInProgress {
		t.Fatalf("unexpected alice ownership after migration: %+v", ownAlice)
	}
	ownBob, _ := f.coord.Ownership(bob)
	if ownBob.Owner != "node-b" || ownBob.Generation != 1 {
		t.Fatalf("bob ownership changed unexpectedly: %+v", ownBob)
	}

	oldStatus := f.nodeA.Status(alice)
	if !oldStatus.Present || !oldStatus.Isolated || oldStatus.Generation != 1 || oldStatus.Usage.Requests != 1 || oldStatus.Usage.BytesDown == 0 {
		t.Fatalf("unexpected old node status after migration: %+v", oldStatus)
	}
	targetStatus := f.nodeB.Status(alice)
	if !targetStatus.Present || targetStatus.Isolated || targetStatus.Generation != 2 || targetStatus.Egress != egressA2.Addr() {
		t.Fatalf("unexpected target node status after migration: %+v", targetStatus)
	}
	if got := knownClientCount(f.nodeA); got != 1 {
		t.Fatalf("node-a still holds unexpected client count %d", got)
	}
	if got := knownClientCount(f.nodeB); got != 2 {
		t.Fatalf("node-b grant count = %d, want 2 (bob + alice)", got)
	}
	confirms := f.confirmer.requests()
	if len(confirms) != 1 {
		t.Fatalf("settlement requests = %d, want 1", len(confirms))
	}
	if confirms[0].ClientID != alice || confirms[0].NodeID != "node-a" || confirms[0].Generation != 1 || confirms[0].Usage != oldStatus.Usage {
		t.Fatalf("unexpected settlement request: %+v old=%+v", confirms[0], oldStatus.Usage)
	}

	// Old node entry must remain isolated and never reach its old egress.
	requireEntryDenied(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/whoami?rid=alice-old"), http.StatusForbidden, CodeClientIsolated)
	if egressA1.Hits() != 1 {
		t.Fatalf("old egress was reached after isolation: %d", egressA1.Hits())
	}

	// New owner entry routes Alice via the new marker.
	owner, entry, err = f.coord.Entry(alice)
	requireNoError(t, err)
	if owner != "node-b" || entry != f.nodeB.EntryAddr() {
		t.Fatalf("alice entry after migration = %s %s", owner, entry)
	}
	requireEntryMarker(t, f.request(entry, tokenAlice, "/whoami?rid=alice-moved"), "egress-alice-node-b", "rid=alice-moved")
	if egressA2.Hits() != 1 {
		t.Fatalf("target egress hits = %d, want 1", egressA2.Hits())
	}

	// Bob remains on its own loopback egress and cannot cross into Alice's.
	requireEntryMarker(t, f.request(f.nodeB.EntryAddr(), tokenBob, "/whoami?rid=bob-still"), "egress-bob-node-b", "rid=bob-still")
	requireEntryMarker(t, f.request(f.nodeB.EntryAddr(), tokenAlice, "/whoami?rid=alice-cross-path"), "egress-alice-node-b", "rid=alice-cross-path")
	requireEntryDenied(t, f.request(f.nodeA.EntryAddr(), tokenBob, "/whoami?rid=bob-old-node"), http.StatusUnauthorized, CodeUnknownClient)
	if egressA1.Hits() != 1 || egressB2.Hits() != 2 || egressA2.Hits() != 2 {
		t.Fatalf("final egress markers mixed: A1=%d B2=%d A2=%d", egressA1.Hits(), egressB2.Hits(), egressA2.Hits())
	}
}

// --- control-plane loss, lease expiry, quota, recovery -----------------------

func TestControlPlaneDisconnectLeaseExpiryAndRecovery(t *testing.T) {
	f := newFixture(t)
	egressA1 := newTestEgress(t, "egress-alice-a")
	egressA2 := newTestEgress(t, "egress-alice-target")
	egressB2 := newTestEgress(t, "egress-bob-b")

	const (
		alice      = ClientID(1001)
		bob        = ClientID(1002)
		tokenAlice = "synthetic-alice-token-control"
		tokenBob   = "synthetic-bob-token-control"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), 10*time.Second, -1)
	requireNoError(t, err)
	_, err = f.coord.Assign(ctx, bob, "node-b", CredentialHash(tokenBob), egressB2.Addr(), 5*time.Second, -1)
	requireNoError(t, err)

	requireEntryMarker(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/ping?rid=before-down"), "egress-alice-a", "rid=before-down")
	if egressA1.Hits() != 1 {
		t.Fatalf("alice egress hits = %d, want 1", egressA1.Hits())
	}

	// Control plane disconnects. Existing grants may serve only inside their
	// lease; no second node may activate without old-node confirmation.
	f.transport.setDown(true)
	f.clock.Advance(9 * time.Second)
	requireEntryMarker(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/ping?rid=within-lease"), "egress-alice-a", "rid=within-lease")

	err = f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
	if err == nil {
		t.Fatal("migration succeeded while control plane was disconnected")
	}
	if f.nodeB.Status(alice).Present {
		t.Fatal("target node activated while old node was unconfirmed (dual active)")
	}
	own, _ := f.coord.Ownership(alice)
	if own.Owner != "node-a" || own.Generation != 1 || !own.MigrationInProgress {
		t.Fatalf("ownership changed under control-plane loss: %+v", own)
	}
	if egressA2.Hits() != 0 {
		t.Fatalf("target egress was reached while unconfirmed: %d", egressA2.Hits())
	}

	// Leases expire with no control plane: both nodes refuse; no default egress.
	f.clock.Advance(2 * time.Second)
	beforeA1 := egressA1.Hits()
	beforeB2 := egressB2.Hits()
	requireEntryDenied(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/ping?rid=expired"), http.StatusServiceUnavailable, CodeExpiredLease)
	requireEntryDenied(t, f.request(f.nodeB.EntryAddr(), tokenBob, "/ping?rid=expired"), http.StatusServiceUnavailable, CodeExpiredLease)
	if egressA1.Hits() != beforeA1 || egressB2.Hits() != beforeB2 || egressA2.Hits() != 0 {
		t.Fatalf("expired lease fell back to an egress: A1=%d B2=%d A2=%d", egressA1.Hits(), egressB2.Hits(), egressA2.Hits())
	}

	// Control returns: resume migration reconciles old isolation/usage, confirms
	// settlement, and only then activates node-b at generation 2.
	f.transport.setDown(false)
	requireNoError(t, f.coord.ResumeMigration(ctx, alice))
	own, _ = f.coord.Ownership(alice)
	if own.Owner != "node-b" || own.Generation != 2 || own.MigrationInProgress {
		t.Fatalf("unexpected ownership after recovery: %+v", own)
	}
	oldStatus := f.nodeA.Status(alice)
	if !oldStatus.Isolated || oldStatus.Usage.Requests != 2 {
		t.Fatalf("old node isolation/usage after recovery: %+v", oldStatus)
	}
	confirms := f.confirmer.requests()
	if len(confirms) != 1 || confirms[0].Usage.Requests != 2 {
		t.Fatalf("unexpected settlement after recovery: %+v", confirms)
	}
	_, entry, err := f.coord.Entry(alice)
	requireNoError(t, err)
	requireEntryMarker(t, f.request(entry, tokenAlice, "/ping?rid=after-recovery"), "egress-alice-target", "rid=after-recovery")

	// Bob's expired lease can be renewed after control returns and serves again.
	requireEntryDenied(t, f.request(f.nodeB.EntryAddr(), tokenBob, "/ping?rid=before-renew"), http.StatusServiceUnavailable, CodeExpiredLease)
	_, err = f.coord.Renew(ctx, bob, time.Minute)
	requireNoError(t, err)
	requireEntryMarker(t, f.request(f.nodeB.EntryAddr(), tokenBob, "/ping?rid=after-renew"), "egress-bob-b", "rid=after-renew")
	if egressA1.Hits() != 2 || egressA2.Hits() != 1 || egressB2.Hits() != 1 {
		t.Fatalf("unexpected egress hits: A1=%d A2=%d B2=%d", egressA1.Hits(), egressA2.Hits(), egressB2.Hits())
	}
}

func TestLocalQuotaStopsForwardingWithoutControlPlane(t *testing.T) {
	f := newFixture(t)
	egress := newTestEgress(t, "egress-carol")
	const token = "synthetic-carol-token-quota"
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, 3001, "node-a", CredentialHash(token), egress.Addr(), time.Hour, 1)
	requireNoError(t, err)
	// Only one byte remains, far less than the egress response: the request
	// must not be reported as a successful full response. It delivers at most
	// one byte, consumes exactly that byte, and closes the connection abruptly.
	reply := f.rawMaybe(f.nodeA.EntryAddr(), token, http.MethodGet, "/q?rid=first", "")
	if reply.err == nil {
		t.Fatalf("over-quota large response was reported as complete success: status=%d body=%q", reply.status, reply.body)
	}
	if len(reply.body) > 1 {
		t.Fatalf("over-quota response body length = %d, want <=1 delivered byte", len(reply.body))
	}
	st := f.nodeA.Status(3001)
	if st.RemainingQuota != 0 {
		t.Fatalf("remaining quota = %d, want 0 after exactly one delivered byte", st.RemainingQuota)
	}
	if st.Ambiguous == "" {
		t.Fatalf("partial quota-cut response was not marked ambiguous: %+v", st)
	}
	hits := egress.Hits()
	f.transport.setDown(true)
	requireEntryDenied(t, f.request(f.nodeA.EntryAddr(), token, "/q?rid=second"), http.StatusTooManyRequests, "quota_exhausted")
	if egress.Hits() != hits {
		t.Fatalf("quota-exhausted request reached egress: before=%d after=%d", hits, egress.Hits())
	}
}

// --- delayed ack, duplicate migration, usage confirmation gating -------------

func TestDelayedIsolationAckAndDuplicateMigration(t *testing.T) {
	f := newFixture(t)
	egressA1 := newTestEgress(t, "egress-delay-a")
	egressA2 := newTestEgress(t, "egress-delay-target")
	const (
		alice      = ClientID(4001)
		tokenAlice = "synthetic-alice-token-delay"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), time.Hour, -1)
	requireNoError(t, err)
	requireEntryMarker(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/d?rid=one"), "egress-delay-a", "rid=one")

	applied := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f.transport.mu.Lock()
	f.transport.afterApply = func(_ context.Context, _ NodeID, cmd Command, ack Ack, err error) (Ack, error) {
		if err == nil && cmd.Op == OpIsolate && cmd.ClientID == alice {
			once.Do(func() { close(applied) })
			<-release
		}
		return ack, err
	}
	f.transport.mu.Unlock()

	errCh := make(chan error, 1)
	go func() {
		errCh <- f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
	}()
	waitSignal(t, applied)

	// Node-a applied isolation, but its ack is still delayed. Node-b must not
	// be activated and usage must not be confirmed yet.
	old := f.nodeA.Status(alice)
	if !old.Isolated || old.Usage.Requests != 1 {
		t.Fatalf("old node state while ack delayed: %+v", old)
	}
	if f.nodeB.Status(alice).Present {
		t.Fatal("target activated before old isolation ack completed")
	}
	own, _ := f.coord.Ownership(alice)
	if own.Owner != "node-a" || own.Generation != 1 || !own.MigrationInProgress {
		t.Fatalf("ownership advanced before ack: %+v", own)
	}
	if len(f.confirmer.requests()) != 0 {
		t.Fatal("usage was confirmed before isolation ack completed")
	}
	if egressA2.Hits() != 0 {
		t.Fatalf("target egress hit before activation: %d", egressA2.Hits())
	}
	err = f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
	requireCode(t, err, CodeMigrationInProgress)
	err = f.coord.Migrate(ctx, alice, "node-a", egressA1.Addr(), time.Minute, -1)
	requireCode(t, err, CodeMigrationInProgress)

	close(release)
	select {
	case err := <-errCh:
		requireNoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("migration did not finish after delayed ack release")
	}
	own, _ = f.coord.Ownership(alice)
	if own.Owner != "node-b" || own.Generation != 2 || own.MigrationInProgress {
		t.Fatalf("unexpected ownership after delayed ack: %+v", own)
	}
	confirms := f.confirmer.requests()
	if len(confirms) != 1 || confirms[0].Usage.Requests != 1 {
		t.Fatalf("unexpected settlement after delayed ack: %+v", confirms)
	}
	if got := f.transport.countCommands(OpIsolate, alice); got != 1 {
		t.Fatalf("isolate commands = %d, want 1", got)
	}
	if got := f.transport.countCommands(OpActivate, alice); got != 2 {
		t.Fatalf("activate commands = %d, want 2 (initial + target)", got)
	}
	_, entry, err := f.coord.Entry(alice)
	requireNoError(t, err)
	requireEntryMarker(t, f.request(entry, tokenAlice, "/d?rid=two"), "egress-delay-target", "rid=two")
}

func TestUsageConfirmationFailureAndResume(t *testing.T) {
	f := newFixture(t)
	egressA1 := newTestEgress(t, "egress-confirm-a")
	egressA2 := newTestEgress(t, "egress-confirm-target")
	const (
		alice      = ClientID(5001)
		tokenAlice = "synthetic-alice-token-confirm"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), time.Hour, -1)
	requireNoError(t, err)
	requireEntryMarker(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/c?rid=one"), "egress-confirm-a", "rid=one")
	requireEntryMarker(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/c?rid=two"), "egress-confirm-a", "rid=two")

	f.confirmer.setFail(errors.New("simulated accounting unavailable"))
	err = f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
	if err == nil || !strings.Contains(err.Error(), "simulated accounting unavailable") {
		t.Fatalf("migration error = %v, want simulated accounting failure", err)
	}
	old := f.nodeA.Status(alice)
	if !old.Isolated || old.Usage.Requests != 2 || old.Usage.BytesDown == 0 {
		t.Fatalf("old node state after unconfirmed usage: %+v", old)
	}
	if f.nodeB.Status(alice).Present {
		t.Fatal("target activated without confirmed old usage")
	}
	own, _ := f.coord.Ownership(alice)
	if own.Owner != "node-a" || own.Generation != 1 || !own.MigrationInProgress {
		t.Fatalf("ownership changed without settlement: %+v", own)
	}
	if len(f.confirmer.requests()) != 0 {
		t.Fatal("failed settlement was recorded as confirmed")
	}
	if egressA2.Hits() != 0 {
		t.Fatalf("target egress hit without settlement: %d", egressA2.Hits())
	}

	// Repeated migration must not issue a second isolate/activate sequence.
	before := len(f.transport.commandList())
	err = f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
	requireCode(t, err, CodeMigrationInProgress)
	if got := len(f.transport.commandList()); got != before {
		t.Fatalf("duplicate migration issued extra commands: before=%d after=%d", before, got)
	}
	// While old is isolated and target inactive, both entries fail closed.
	requireEntryDenied(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/c?rid=old"), http.StatusForbidden, CodeClientIsolated)
	requireEntryDenied(t, f.request(f.nodeB.EntryAddr(), tokenAlice, "/c?rid=new"), http.StatusUnauthorized, CodeUnknownClient)

	f.confirmer.setFail(nil)
	requireNoError(t, f.coord.ResumeMigration(ctx, alice))
	own, _ = f.coord.Ownership(alice)
	if own.Owner != "node-b" || own.Generation != 2 || own.MigrationInProgress {
		t.Fatalf("unexpected ownership after resume: %+v", own)
	}
	confirms := f.confirmer.requests()
	if len(confirms) != 1 || confirms[0].Usage.Requests != 2 || confirms[0].Usage.BytesDown == 0 {
		t.Fatalf("unexpected settlement after resume: %+v", confirms)
	}
	_, entry, err := f.coord.Entry(alice)
	requireNoError(t, err)
	requireEntryMarker(t, f.request(entry, tokenAlice, "/c?rid=three"), "egress-confirm-target", "rid=three")

	err = f.coord.ResumeMigration(ctx, alice)
	requireCode(t, err, CodeNoMigration)
	err = f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
	requireCode(t, err, CodeAlreadyOwner)
}

func TestLostIsolationAckResumesFromStatus(t *testing.T) {
	f := newFixture(t)
	egressA1 := newTestEgress(t, "egress-lost-a")
	egressA2 := newTestEgress(t, "egress-lost-target")
	const (
		alice      = ClientID(6001)
		tokenAlice = "synthetic-alice-token-lost-ack"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), time.Hour, -1)
	requireNoError(t, err)
	requireEntryMarker(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/l?rid=one"), "egress-lost-a", "rid=one")

	var dropped atomic.Bool
	f.transport.mu.Lock()
	f.transport.afterApply = func(_ context.Context, _ NodeID, cmd Command, ack Ack, err error) (Ack, error) {
		if err == nil && cmd.Op == OpIsolate && cmd.ClientID == alice && dropped.CompareAndSwap(false, true) {
			return Ack{}, context.DeadlineExceeded
		}
		return ack, err
	}
	f.transport.mu.Unlock()

	err = f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
	if err == nil {
		t.Fatal("migration should report lost ack error")
	}
	old := f.nodeA.Status(alice)
	if !old.Isolated || old.Usage.Requests != 1 {
		t.Fatalf("old node should already be isolated after lost ack: %+v", old)
	}
	if f.nodeB.Status(alice).Present {
		t.Fatal("target activated after lost ack")
	}
	own, _ := f.coord.Ownership(alice)
	if own.Owner != "node-a" || !own.MigrationInProgress || len(f.confirmer.requests()) != 0 {
		t.Fatalf("unexpected state after lost ack: own=%+v confirms=%d", own, len(f.confirmer.requests()))
	}
	before := f.transport.countCommands(OpIsolate, alice)
	if before != 1 {
		t.Fatalf("isolate commands after lost ack = %d, want 1", before)
	}

	requireNoError(t, f.coord.ResumeMigration(ctx, alice))
	if got := f.transport.countCommands(OpIsolate, alice); got != 1 {
		t.Fatalf("resume replayed isolate command: count=%d", got)
	}
	if got := f.transport.countCommands(OpActivate, alice); got != 2 {
		t.Fatalf("activate commands = %d, want 2", got)
	}
	confirms := f.confirmer.requests()
	if len(confirms) != 1 || confirms[0].Usage.Requests != 1 {
		t.Fatalf("unexpected settlement after lost ack resume: %+v", confirms)
	}
	own, _ = f.coord.Ownership(alice)
	if own.Owner != "node-b" || own.Generation != 2 || own.MigrationInProgress {
		t.Fatalf("unexpected ownership after lost ack resume: %+v", own)
	}
}

// --- rejections: old instructions, replay, ownership, gate, auth -------------

func TestRejectOldCommandsReplayWrongOwnershipMissingEgressAndAuth(t *testing.T) {
	f := newFixture(t)
	egressA1 := newTestEgress(t, "egress-reject-a1")
	egressB2 := newTestEgress(t, "egress-reject-b2")
	egressA2 := newTestEgress(t, "egress-reject-a2")

	const (
		alice      = ClientID(7001)
		bob        = ClientID(7002)
		tokenAlice = "synthetic-alice-token-reject"
		tokenBob   = "synthetic-bob-token-reject"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), time.Hour, -1)
	requireNoError(t, err)
	_, err = f.coord.Assign(ctx, bob, "node-b", CredentialHash(tokenBob), egressB2.Addr(), time.Hour, -1)
	requireNoError(t, err)
	requireEntryMarker(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/r?rid=alice-initial"), "egress-reject-a1", "rid=alice-initial")
	requireNoError(t, f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1))
	requireEntryMarker(t, f.request(f.nodeB.EntryAddr(), tokenAlice, "/r?rid=alice-moved"), "egress-reject-a2", "rid=alice-moved")

	cmds := f.transport.commandList()
	var oldActivate, oldIsolate Command
	for _, cmd := range cmds {
		if cmd.ClientID != alice {
			continue
		}
		if cmd.Op == OpActivate && cmd.Generation == 1 {
			oldActivate = cmd
		}
		if cmd.Op == OpIsolate && cmd.Generation == 1 {
			oldIsolate = cmd
		}
	}
	if oldActivate.ID == "" || oldIsolate.ID == "" {
		t.Fatalf("missing captured commands: %+v", cmds)
	}

	// Exact replay of the old isolate instruction is rejected by the node.
	_, err = f.control.Apply(ctx, "node-a", oldIsolate)
	requireCode(t, err, CodeReplay)
	// Re-sending the even older activate sequence is rejected as stale.
	_, err = f.control.Apply(ctx, "node-a", oldActivate)
	requireCode(t, err, CodeStaleCommand)
	// Old generation with a fresh sequence on the new node is rejected too.
	future := f.clock.Now().Add(time.Hour).UnixNano()
	_, err = f.control.Apply(ctx, "node-b", Command{
		ID: "old-generation-new-seq", Seq: 999, NodeID: "node-b", ClientID: alice,
		Generation: 1, Op: OpActivate, TokenHash: CredentialHash(tokenAlice),
		Egress: egressA1.Addr(), LeaseUntil: future, RemainingQuota: -1,
	})
	requireCode(t, err, CodeStaleGeneration)
	// A command addressed to the wrong node is rejected before any state change.
	_, err = f.control.Apply(ctx, "node-b", Command{
		ID: "wrong-owner-command", Seq: 1000, NodeID: "node-a", ClientID: alice,
		Generation: 3, Op: OpActivate, TokenHash: CredentialHash(tokenAlice),
		Egress: egressA1.Addr(), LeaseUntil: future, RemainingQuota: -1,
	})
	requireCode(t, err, CodeWrongOwner)
	// Coordinator rejects duplicate placement and migration to the same owner.
	_, err = f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), time.Hour, -1)
	requireCode(t, err, CodeAlreadyAssigned)
	err = f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
	requireCode(t, err, CodeAlreadyOwner)

	// Node states are unchanged by all rejected commands.
	stAlice := f.nodeB.Status(alice)
	if !stAlice.Present || stAlice.Generation != 2 || stAlice.Isolated || stAlice.Egress != egressA2.Addr() {
		t.Fatalf("target alice state changed by rejected commands: %+v", stAlice)
	}
	stOld := f.nodeA.Status(alice)
	if !stOld.Present || stOld.Generation != 1 || !stOld.Isolated {
		t.Fatalf("old alice state changed by rejected commands: %+v", stOld)
	}

	// Missing egress is rejected by coordinator and node; nothing is installed.
	_, err = f.coord.Assign(ctx, 7100, "node-a", CredentialHash("synthetic-token-7100"), "   ", time.Hour, -1)
	requireCode(t, err, CodeMissingEgress)
	_, err = f.coord.Assign(ctx, 7101, "node-a", CredentialHash("synthetic-token-7101"), "not-host-port", time.Hour, -1)
	requireCode(t, err, CodeInvalidEgress)
	beforeCmds := len(f.transport.commandList())
	err = f.coord.Migrate(ctx, alice, "node-a", " \t ", time.Minute, -1)
	requireCode(t, err, CodeMissingEgress)
	if got := len(f.transport.commandList()); got != beforeCmds {
		t.Fatalf("missing-egress migration issued commands: before=%d after=%d", beforeCmds, got)
	}
	own, _ := f.coord.Ownership(alice)
	if own.Owner != "node-b" || own.Generation != 2 || own.MigrationInProgress {
		t.Fatalf("missing-egress migration altered ownership: %+v", own)
	}
	_, err = f.control.Apply(ctx, "node-a", Command{
		ID: "missing-egress-activate", Seq: 1, NodeID: "node-a", ClientID: 7102,
		Generation: 1, Op: OpActivate, TokenHash: CredentialHash("synthetic-token-7102"),
		Egress: "", LeaseUntil: future, RemainingQuota: -1,
	})
	requireCode(t, err, CodeMissingEgress)
	// An activation command whose lease is already expired is rejected.
	_, err = f.control.Apply(ctx, "node-a", Command{
		ID: "expired-lease-activate", Seq: 1, NodeID: "node-a", ClientID: 7105,
		Generation: 1, Op: OpActivate, TokenHash: CredentialHash("synthetic-token-7105"),
		Egress: egressA1.Addr(), LeaseUntil: f.clock.Now().Add(-time.Second).UnixNano(), RemainingQuota: -1,
	})
	requireCode(t, err, CodeExpiredLease)
	if f.nodeA.Status(7105).Present {
		t.Fatal("node installed an already expired grant")
	}
	if f.nodeA.Status(7102).Present {
		t.Fatal("node installed a grant without egress")
	}
	requireEntryDenied(t, f.request(f.nodeA.EntryAddr(), "synthetic-token-7102", "/r"), http.StatusUnauthorized, CodeUnknownClient)

	// A second client cannot reuse another tenant's credential hash on a node.
	_, err = f.control.Apply(ctx, "node-b", Command{
		ID: "credential-collision", Seq: 1, NodeID: "node-b", ClientID: 7103,
		Generation: 1, Op: OpActivate, TokenHash: CredentialHash(tokenAlice),
		Egress: egressB2.Addr(), LeaseUntil: future, RemainingQuota: -1,
	})
	requireCode(t, err, CodeCredentialCollision)
	if f.nodeB.Status(7103).Present {
		t.Fatal("node installed a colliding credential for a second client")
	}

	// Control-channel authentication: unsigned or tampered commands are
	// rejected and do not reach node state.
	rawCommand, err := json.Marshal(Command{
		ID: "unsigned-activate", Seq: 1, NodeID: "node-a", ClientID: 7104,
		Generation: 1, Op: OpActivate, TokenHash: CredentialHash("synthetic-token-7104"),
		Egress: egressA1.Addr(), LeaseUntil: future, RemainingQuota: -1,
	})
	requireNoError(t, err)
	resp, err := f.client.Post(f.nodeA.ControlURL()+"/v1/command", "application/json", bytes.NewReader(rawCommand))
	requireNoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned control status = %d body=%s", resp.StatusCode, body)
	}
	var authErr CommandError
	if err := json.Unmarshal(body, &authErr); err != nil || authErr.Code != CodeUnauthorized {
		t.Fatalf("unsigned control error = %s", body)
	}
	if f.nodeA.Status(7104).Present {
		t.Fatal("unsigned command was applied")
	}

	statusBody, err := json.Marshal(StatusRequest{NodeID: "node-a", ClientID: alice})
	requireNoError(t, err)
	postSigned := func(path, nodeHeader, secret, nonce, sigOverride string, payload []byte) (int, []byte) {
		t.Helper()
		ts := strconv.FormatInt(time.Now().UnixNano(), 10)
		sig := signControlRequest([]byte(secret), http.MethodPost, path, nodeHeader, ts, nonce, payload)
		if sigOverride != "" {
			sig = sigOverride
		}
		req, err := http.NewRequest(http.MethodPost, "http://"+strings.TrimPrefix(f.nodeA.ControlURL(), "http://")+path, bytes.NewReader(payload))
		requireNoError(t, err)
		req.Header.Set(controlNodeHeader, nodeHeader)
		req.Header.Set(controlTimestampHeader, ts)
		req.Header.Set(controlNonceHeader, nonce)
		req.Header.Set(controlSignatureHeader, sig)
		resp, err := f.client.Do(req)
		requireNoError(t, err)
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		requireNoError(t, err)
		return resp.StatusCode, out
	}
	statusCode, statusResp := postSigned("/v1/status", "node-a", f.secretA, "replay-nonce-synthetic", "", statusBody)
	if statusCode != http.StatusOK {
		t.Fatalf("valid signed status = %d body=%s", statusCode, statusResp)
	}
	statusCode, statusResp = postSigned("/v1/status", "node-a", f.secretA, "replay-nonce-synthetic", "", statusBody)
	if statusCode != http.StatusUnauthorized {
		t.Fatalf("replayed control status = %d body=%s", statusCode, statusResp)
	}
	if err := json.Unmarshal(statusResp, &authErr); err != nil || authErr.Code != CodeAuthReplay {
		t.Fatalf("replayed control error = %s", statusResp)
	}
	statusCode, statusResp = postSigned("/v1/status", "node-a", f.secretA, "bad-signature-nonce-synthetic", strings.Repeat("0", 64), statusBody)
	if statusCode != http.StatusUnauthorized {
		t.Fatalf("bad signature status = %d body=%s", statusCode, statusResp)
	}
	if err := json.Unmarshal(statusResp, &authErr); err != nil || authErr.Code != CodeUnauthorized {
		t.Fatalf("bad signature error = %s", statusResp)
	}

	if egressA1.Hits() != 1 || egressB2.Hits() != 0 || egressA2.Hits() != 1 {
		t.Fatalf("rejections reached an egress: A1=%d B2=%d A2=%d", egressA1.Hits(), egressB2.Hits(), egressA2.Hits())
	}
}
