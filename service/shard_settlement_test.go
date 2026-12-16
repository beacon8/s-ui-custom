package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/internal/sharding"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/gorm"
)

type shardTestOutbound struct {
	adapter.Outbound
	tag string
}

func (o *shardTestOutbound) Tag() string { return o.tag }

// shardWireBridge routes the node's actual HTTP wire bytes through a real
// core.SessionTracker connection for one managed stable ID, then to the real
// loopback egress and back to the node/user. The same bytes are counted once on
// the node's counting connection and once by the tracker wrapper.
type shardWireBridge struct {
	tracker      *core.SessionTracker
	clientID     uint64
	name         string
	expectedAddr string
	wg           sync.WaitGroup
	dials        atomic.Int64
}

func (b *shardWireBridge) DialContext(_ context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" || addr != b.expectedAddr {
		return nil, fmt.Errorf("unexpected egress dial %s %s", network, addr)
	}
	b.dials.Add(1)
	nodeSide, trackerSide := net.Pipe()
	metadata := adapter.InboundContext{
		Inbound:     "shard-wire-egress",
		User:        b.name,
		Source:      M.ParseSocksaddr("127.0.0.1:22001"),
		Destination: M.ParseSocksaddr(addr),
	}
	idCtx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: b.clientID, Name: b.name})
	idCtx = core.WithTrafficOrigin(idCtx, core.TrafficOriginPanel, b.clientID)
	tracked := b.tracker.RoutedConnection(idCtx, trackerSide, metadata, nil, &shardTestOutbound{tag: "direct"})
	egressConn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		_ = tracked.Close()
		_ = nodeSide.Close()
		return nil, err
	}
	b.wg.Add(2)
	go func() {
		defer b.wg.Done()
		_, _ = io.Copy(egressConn, tracked)
		if closer, ok := egressConn.(interface{ CloseWrite() error }); ok {
			_ = closer.CloseWrite()
		}
	}()
	go func() {
		defer b.wg.Done()
		_, _ = io.Copy(tracked, egressConn)
		_ = tracked.Close()
		_ = egressConn.Close()
	}()
	return nodeSide, nil
}

func (b *shardWireBridge) Wait(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("shard wire bridge did not finish")
	}
}

type shardStaticProofSource struct {
	proof sharding.CommittedSettlementProof
	err   error
}

func (s shardStaticProofSource) SettleAndProve(context.Context, sharding.SettlementRequest) (sharding.CommittedSettlementProof, error) {
	return s.proof, s.err
}

func routeShardTrackerBytes(t *testing.T, tracker *core.SessionTracker, clientID uint64, name string, upBytes, downBytes int) {
	t.Helper()
	client, server := net.Pipe()
	metadata := adapter.InboundContext{
		Inbound: "shard-mode-in", User: name,
		Source: M.ParseSocksaddr("127.0.0.1:23001"), Destination: M.ParseSocksaddr("127.0.0.1:23002"),
	}
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: clientID, Name: name})
	ctx = core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, clientID)
	tracked := tracker.RoutedConnection(ctx, server, metadata, nil, &shardTestOutbound{tag: "direct"})
	writeErr := make(chan error, 1)
	go func() {
		_, err := client.Write(bytes.Repeat([]byte("u"), upBytes))
		writeErr <- err
	}()
	if _, err := io.ReadFull(tracked, make([]byte, upBytes)); err != nil {
		t.Fatal(err)
	}
	if err := <-writeErr; err != nil {
		t.Fatal(err)
	}
	readErr := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(client, make([]byte, downBytes))
		readErr <- err
	}()
	if _, err := tracked.Write(bytes.Repeat([]byte("d"), downBytes)); err != nil {
		t.Fatal(err)
	}
	if err := <-readErr; err != nil {
		t.Fatal(err)
	}
	_ = tracked.Close()
	_ = client.Close()
}

type shardTrackerBinding struct {
	ClientID   sharding.ClientID
	NodeID     sharding.NodeID
	Generation uint64
	Instance   string
	BatchID    uint64
	Digest     string
}

type shardDbBaseline struct {
	captured    bool
	usageUp     int64
	usageDown   int64
	historyRows int
	historyUp   int64
	historyDown int64
}

// shardProofSource adapts real TrafficAccounting + traffic_checkpoints +
// client_usage + stats history to the central CommittedSettlementProof. The
// node/generation binding is injected explicitly; 06 has no schema for it.
type shardProofSource struct {
	t       *testing.T
	acc     *TrafficAccounting
	tracker *core.SessionTracker
	db      *gorm.DB
	target  string
	binding *shardTrackerBinding

	mu       sync.Mutex
	calls    int
	cached   *sharding.CommittedSettlementProof
	baseline shardDbBaseline
}

func (s *shardProofSource) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func shardUsageTotals(t *testing.T, db *gorm.DB, id uint) (int64, int64) {
	t.Helper()
	usage, err := database.LoadClientUsage(db, []uint{id})
	if err != nil {
		t.Fatalf("load client usage %d: %v", id, err)
	}
	row, ok := usage[id]
	if !ok {
		return 0, 0
	}
	return row.TotalUp, row.TotalDown
}

func shardHistoryTotals(t *testing.T, db *gorm.DB, id uint) (int, int64, int64) {
	t.Helper()
	var rows []model.Stats
	if err := db.Where("resource = ? AND tag = ?", statsClientResource, statsClientTag(uint64(id))).Find(&rows).Error; err != nil {
		t.Fatalf("load client history %d: %v", id, err)
	}
	var up, down int64
	for _, row := range rows {
		if row.Direction {
			up += row.Traffic
		} else {
			down += row.Traffic
		}
	}
	return len(rows), up, down
}

func (s *shardProofSource) captureBaseline(clientID uint) {
	if s.baseline.captured {
		return
	}
	up, down := shardUsageTotals(s.t, s.db, clientID)
	rows, histUp, histDown := shardHistoryTotals(s.t, s.db, clientID)
	s.baseline = shardDbBaseline{
		captured:    true,
		usageUp:     up,
		usageDown:   down,
		historyRows: rows,
		historyUp:   histUp,
		historyDown: histDown,
	}
}

// verifyDatabase compares this batch's delta against the non-zero baseline
// captured before the first settlement attempt, never total counters to batch
// bytes.
func (s *shardProofSource) verifyDatabase(proof sharding.CommittedSettlementProof) error {
	if !s.baseline.captured {
		return errors.New("shard proof baseline was not captured before settlement")
	}
	currentTarget, err := database.UsageBatchTargetIdentity(s.db)
	if err != nil {
		return err
	}
	if currentTarget != s.target || proof.Target != s.target {
		return fmt.Errorf("shard proof database target mismatch: proof=%q current=%q bound=%q", proof.Target, currentTarget, s.target)
	}
	cp, err := database.LoadTrafficCheckpoint(s.db, proof.Instance, false)
	if err != nil {
		return err
	}
	if !cp.Exists || cp.LastBatchID != proof.BatchID || cp.LastDigest != proof.BatchDigest || cp.Status != model.TrafficCheckpointActive {
		return fmt.Errorf("shard proof checkpoint mismatch: %+v", cp)
	}
	newUp, newDown := shardUsageTotals(s.t, s.db, uint(proof.ClientID))
	deltaUp, deltaDown := newUp-s.baseline.usageUp, newDown-s.baseline.usageDown
	if deltaUp != proof.BytesUp || deltaDown != proof.BytesDown {
		return fmt.Errorf("shard proof usage delta for client %d = %d/%d, proof=%d/%d (baseline %d/%d)",
			proof.ClientID, deltaUp, deltaDown, proof.BytesUp, proof.BytesDown, s.baseline.usageUp, s.baseline.usageDown)
	}
	rows, histUp, histDown := shardHistoryTotals(s.t, s.db, uint(proof.ClientID))
	histDeltaUp, histDeltaDown := histUp-s.baseline.historyUp, histDown-s.baseline.historyDown
	switch {
	case proof.HistoryVerified:
		if proof.HistoryRows <= 0 || rows <= 0 || histDeltaUp != proof.BytesUp || histDeltaDown != proof.BytesDown {
			return fmt.Errorf("shard proof verified history mismatch: rows=%d delta=%d/%d bytes=%d/%d",
				rows, histDeltaUp, histDeltaDown, proof.BytesUp, proof.BytesDown)
		}
	case proof.HistoryDisabled:
		if proof.HistoryRows != 0 || rows != s.baseline.historyRows || histDeltaUp != 0 || histDeltaDown != 0 {
			return fmt.Errorf("history changed while history receipt says disabled: rows=%d delta=%d/%d",
				rows, histDeltaUp, histDeltaDown)
		}
	case proof.ZeroTraffic:
		if proof.BytesUp != 0 || proof.BytesDown != 0 || proof.HistoryRows != 0 ||
			rows != s.baseline.historyRows || histDeltaUp != 0 || histDeltaDown != 0 {
			return fmt.Errorf("zero-traffic receipt mismatch: rows=%d delta=%d/%d bytes=%d/%d",
				rows, histDeltaUp, histDeltaDown, proof.BytesUp, proof.BytesDown)
		}
	default:
		return errors.New("shard proof has no history verified/disabled/zero-traffic receipt")
	}
	return nil
}

func (s *shardProofSource) SettleAndProve(ctx context.Context, req sharding.SettlementRequest) (sharding.CommittedSettlementProof, error) {
	if err := ctx.Err(); err != nil {
		return sharding.CommittedSettlementProof{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	binding := s.binding
	if binding == nil {
		return sharding.CommittedSettlementProof{}, errors.New("missing durable node/generation binding for old-node tracker")
	}
	if binding.ClientID != req.ClientID || binding.NodeID != req.NodeID || binding.Generation != req.Generation {
		return sharding.CommittedSettlementProof{}, fmt.Errorf("shard binding (%d,%s,%d) does not match request (%d,%s,%d)",
			binding.ClientID, binding.NodeID, binding.Generation, req.ClientID, req.NodeID, req.Generation)
	}
	if s.cached != nil {
		proof := *s.cached
		if err := s.verifyDatabase(proof); err != nil {
			return sharding.CommittedSettlementProof{}, err
		}
		proof.AlreadyCommitted = true
		return proof, nil
	}
	pending, ok := s.tracker.PendingTrafficBatch()
	if !ok {
		return sharding.CommittedSettlementProof{}, errors.New("tracker has no sampled pending batch")
	}
	if pending.Instance != binding.Instance || pending.ID != binding.BatchID || trafficBatchDigest(pending) != binding.Digest {
		return sharding.CommittedSettlementProof{}, fmt.Errorf("tracker pending batch (%s/%d) does not match durable binding (%s/%d)",
			pending.Instance, pending.ID, binding.Instance, binding.BatchID)
	}
	zeroTraffic := len(pending.Users) == 0 && len(pending.Inbound) == 0 && len(pending.Outbound) == 0 && len(pending.Unmanaged) == 0
	batchClient := binding.ClientID
	var up, down int64
	if len(pending.Users) > 1 {
		return sharding.CommittedSettlementProof{}, fmt.Errorf("single-client tracker returned %d user entries", len(pending.Users))
	}
	if len(pending.Users) == 1 {
		if pending.Users[0].ClientID != uint64(binding.ClientID) {
			return sharding.CommittedSettlementProof{}, fmt.Errorf("tracker batch client %d does not match durable binding %d", pending.Users[0].ClientID, binding.ClientID)
		}
		up, down = pending.Users[0].Up, pending.Users[0].Down
	} else if !zeroTraffic {
		return sharding.CommittedSettlementProof{}, errors.New("tracker batch has inbound/outbound traffic without a bound stable client id")
	}
	if !s.baseline.captured {
		s.captureBaseline(uint(binding.ClientID))
	}
	results, err := s.acc.Settle(s.tracker, s.db)
	if err != nil {
		return sharding.CommittedSettlementProof{}, err
	}
	if len(results) != 1 {
		return sharding.CommittedSettlementProof{}, fmt.Errorf("TrafficAccounting.Settle returned %d results", len(results))
	}
	res := results[0]
	if res.Instance != pending.Instance || res.BatchID != pending.ID || res.BatchDigest != binding.Digest {
		return sharding.CommittedSettlementProof{}, fmt.Errorf("settlement result (%s/%d) does not match pending batch", res.Instance, res.BatchID)
	}
	cp, err := database.LoadTrafficCheckpoint(s.db, res.Instance, false)
	if err != nil {
		return sharding.CommittedSettlementProof{}, err
	}
	if !cp.Exists || cp.LastBatchID != res.BatchID || cp.LastDigest != res.BatchDigest || cp.Status != model.TrafficCheckpointActive {
		return sharding.CommittedSettlementProof{}, fmt.Errorf("committed checkpoint mismatch: %+v", cp)
	}
	proof := sharding.CommittedSettlementProof{
		ClientID:          batchClient,
		NodeID:            binding.NodeID,
		Generation:        binding.Generation,
		BytesUp:           up,
		BytesDown:         down,
		Target:            s.target,
		Instance:          res.Instance,
		BatchID:           res.BatchID,
		BatchDigest:       res.BatchDigest,
		CheckpointBatchID: cp.LastBatchID,
		CheckpointDigest:  cp.LastDigest,
		Committed:         true,
		AlreadyCommitted:  res.AlreadyCommitted,
	}
	rows, histUp, histDown := shardHistoryTotals(s.t, s.db, uint(batchClient))
	histDeltaUp, histDeltaDown := histUp-s.baseline.historyUp, histDown-s.baseline.historyDown
	switch {
	case !res.EnableTraffic:
		if rows != s.baseline.historyRows || histDeltaUp != 0 || histDeltaDown != 0 {
			return sharding.CommittedSettlementProof{}, errors.New("history was written despite history-disabled settlement")
		}
		proof.HistoryDisabled = true
		proof.HistoryRows = 0
	case zeroTraffic:
		if rows != s.baseline.historyRows || histDeltaUp != 0 || histDeltaDown != 0 {
			return sharding.CommittedSettlementProof{}, errors.New("zero-traffic settlement unexpectedly wrote history")
		}
		proof.ZeroTraffic = true
		proof.HistoryRows = 0
	default:
		if rows <= 0 || histDeltaUp != up || histDeltaDown != down {
			return sharding.CommittedSettlementProof{}, fmt.Errorf("committed history mismatch: rows=%d delta=%d/%d bytes=%d/%d",
				rows, histDeltaUp, histDeltaDown, up, down)
		}
		proof.HistoryVerified = true
		proof.HistoryRows = rows
	}
	if err := s.verifyDatabase(proof); err != nil {
		return sharding.CommittedSettlementProof{}, err
	}
	cached := proof
	s.cached = &cached
	return proof, nil
}

func shardRawHTTP(t *testing.T, client *http.Client, entryAddr, token, method, body string) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = bytes.NewReader([]byte(body))
	}
	req, err := http.NewRequest(method, "http://"+entryAddr+"/shard", reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("shard entry request: %v", err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(respBody)
}

func requireNoErrorShard(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestShardSettlementRealAccountingBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		oldClient := &model.Client{Name: "shard-old", Enable: true}
		if err := db.Create(oldClient).Error; err != nil {
			t.Fatal(err)
		}
		// Non-zero lifetime and history baselines: settlement must compare
		// increments, not equate total account counters to this batch.
		const baseUp, baseDown = int64(100), int64(40)
		const baseHistUp, baseHistDown = int64(1000), int64(2000)
		if err := db.Create(&model.ClientUsage{
			ClientId: oldClient.Id, TotalUp: baseUp, TotalDown: baseDown, BaseUp: 30, BaseDown: 10,
		}).Error; err != nil {
			t.Fatal(err)
		}
		seedStats := []model.Stats{
			{Resource: statsClientResource, Tag: statsClientTag(uint64(oldClient.Id)), DateTime: 1, Direction: true, Traffic: baseHistUp},
			{Resource: statsClientResource, Tag: statsClientTag(uint64(oldClient.Id)), DateTime: 1, Direction: false, Traffic: baseHistDown},
		}
		if err := db.Create(&seedStats).Error; err != nil {
			t.Fatal(err)
		}

		const token = "synthetic-sharding-accounting-token"
		clientID := sharding.ClientID(oldClient.Id)
		tracker := core.NewSessionTracker()
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		target, err := database.UsageBatchTargetIdentity(db)
		if err != nil {
			t.Fatal(err)
		}

		var oldEgressMu sync.Mutex
		var oldEgressGot, oldEgressReply string
		var oldHits atomic.Int64
		oldEgressServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			oldHits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			reply := fmt.Sprintf("egress-reply:%s|bytes=%d", raw, len(raw))
			oldEgressMu.Lock()
			oldEgressGot = string(raw)
			oldEgressReply = reply
			oldEgressMu.Unlock()
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, reply)
		}))
		t.Cleanup(oldEgressServer.Close)
		oldEgress := strings.TrimPrefix(oldEgressServer.URL, "http://")

		var targetHits atomic.Int64
		var targetMu sync.Mutex
		var targetGot, targetReply string
		targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			reply := fmt.Sprintf("target-ack:%s|n=%d", raw, len(raw))
			targetMu.Lock()
			targetGot = string(raw)
			targetReply = reply
			targetMu.Unlock()
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, reply)
		}))
		t.Cleanup(targetServer.Close)
		targetEgress := strings.TrimPrefix(targetServer.URL, "http://")

		secretA, secretB := "shard-a-secret-synthetic", "shard-b-secret-synthetic"
		nodeA := sharding.NewNode("node-a", secretA, nil)
		nodeB := sharding.NewNode("node-b", secretB, nil)
		bridge := &shardWireBridge{tracker: tracker, clientID: uint64(oldClient.Id), name: oldClient.Name, expectedAddr: oldEgress}
		nodeA.SetEgressDialer(bridge.DialContext)
		if err := nodeA.Start(); err != nil {
			t.Fatal(err)
		}
		if err := nodeB.Start(); err != nil {
			_ = nodeA.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = nodeA.Close()
			_ = nodeB.Close()
		})
		control := sharding.NewControlClient(map[sharding.NodeID]sharding.NodeEndpoint{
			"node-a": {URL: nodeA.ControlURL(), Secret: secretA},
			"node-b": {URL: nodeB.ControlURL(), Secret: secretB},
		}, nil)
		t.Cleanup(control.CloseIdleConnections)
		httpClient := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}
		t.Cleanup(httpClient.CloseIdleConnections)

		source := &shardProofSource{
			t:       t,
			acc:     acc,
			tracker: tracker,
			db:      db,
			target:  target,
		}
		confirmer := sharding.NewAccountingUsageConfirmer(target, source)
		coord := sharding.NewCoordinator(control, confirmer, nil)
		if err := coord.RegisterNodeEntry("node-a", nodeA.EntryAddr()); err != nil {
			t.Fatal(err)
		}
		if err := coord.RegisterNodeEntry("node-b", nodeB.EntryAddr()); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		const oldInitialQuota = int64(2000)
		if _, err := coord.Assign(ctx, clientID, "node-a", sharding.CredentialHash(token), oldEgress, time.Hour, oldInitialQuota); err != nil {
			t.Fatalf("assign old node: %v", err)
		}

		// The same variable-content request/response passes through the real
		// tracker connection, the real loopback egress and back to the user.
		uploadContent := fmt.Sprintf("upload-%d-%s-end-77", oldClient.Id, strings.Repeat("payload-x", 13))
		status, userBody := shardRawHTTP(t, httpClient, nodeA.EntryAddr(), token, http.MethodPost, uploadContent)
		oldEgressMu.Lock()
		egressReceived := oldEgressGot
		wantUserBody := oldEgressReply
		oldEgressMu.Unlock()
		if status != http.StatusOK || userBody != wantUserBody {
			t.Fatalf("user response status=%d body=%q want=%q", status, userBody, wantUserBody)
		}
		if egressReceived != uploadContent {
			t.Fatalf("egress received upload %q, want %q", egressReceived, uploadContent)
		}
		if len(uploadContent) < 20 || len(wantUserBody) <= len(uploadContent) {
			t.Fatalf("test content lengths are not varied: upload=%d reply=%d", len(uploadContent), len(wantUserBody))
		}
		bridge.Wait(t)
		oldFinal := nodeA.Status(clientID)
		if !oldFinal.Present || oldFinal.Usage.Requests != 1 {
			t.Fatalf("old node snapshot before sample = %+v", oldFinal)
		}
		if oldFinal.Usage.BytesUp <= int64(len(uploadContent)) || oldFinal.Usage.BytesDown <= int64(len(wantUserBody)) {
			t.Fatalf("old node wire usage %+v does not exceed payload %d/%d", oldFinal.Usage, len(uploadContent), len(wantUserBody))
		}
		if oldFinal.RemainingQuota != oldInitialQuota-oldFinal.Usage.BytesUp-oldFinal.Usage.BytesDown {
			t.Fatalf("old remaining quota %d does not match wire bytes %+v", oldFinal.RemainingQuota, oldFinal.Usage)
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != baseUp || down != baseDown {
			t.Fatalf("usage before settlement = %d/%d, want baseline %d/%d", up, down, baseUp, baseDown)
		}

		// Sample the actual node traffic from the independent tracker after
		// the wire request already completed; no post-hoc counter feeding.
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		sampleRes, err := acc.Sample(tracker, db, opts)
		if err != nil {
			t.Fatalf("sample real tracker batch: %v", err)
		}
		pending, ok := tracker.PendingTrafficBatch()
		if !ok || pending.Instance != sampleRes.Instance || pending.ID != sampleRes.BatchID || trafficBatchDigest(pending) != sampleRes.Digest {
			t.Fatalf("pending batch after sample = %+v ok=%v res=%+v", pending, ok, sampleRes)
		}
		if len(pending.Users) != 1 || pending.Users[0].ClientID != uint64(oldClient.Id) ||
			pending.Users[0].Up != oldFinal.Usage.BytesUp || pending.Users[0].Down != oldFinal.Usage.BytesDown {
			t.Fatalf("tracker batch users %+v do not equal node wire snapshot %+v", pending.Users, oldFinal.Usage)
		}
		wireUp, wireDown := pending.Users[0].Up, pending.Users[0].Down
		if wireUp <= int64(len(uploadContent)) || wireDown <= int64(len(wantUserBody)) {
			t.Fatalf("tracker wire bytes %d/%d not larger than payload %d/%d", wireUp, wireDown, len(uploadContent), len(wantUserBody))
		}
		source.binding = &shardTrackerBinding{
			ClientID:   clientID,
			NodeID:     "node-a",
			Generation: 1,
			Instance:   sampleRes.Instance,
			BatchID:    sampleRes.BatchID,
			Digest:     sampleRes.Digest,
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != baseUp || down != baseDown {
			t.Fatalf("sample changed usage to %d/%d", up, down)
		}
		cp, err := database.LoadTrafficCheckpoint(db, sampleRes.Instance, false)
		if err != nil || !cp.Exists || cp.LastBatchID != 0 || cp.LastDigest != "" {
			t.Fatalf("zero checkpoint before settlement = %+v err=%v", cp, err)
		}
		settleReq := sharding.SettlementRequest{ClientID: clientID, NodeID: "node-a", Generation: 1, Usage: oldFinal.Usage}

		// Missing durable node/generation binding must refuse proof.
		unbound := &shardProofSource{t: t, acc: acc, tracker: tracker, db: db, target: target, binding: nil}
		if _, err := sharding.NewAccountingUsageConfirmer(target, unbound).Confirm(ctx, settleReq); err == nil ||
			!strings.Contains(err.Error(), "missing durable node/generation binding") {
			t.Fatalf("unbound proof source error = %v", err)
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != baseUp || down != baseDown {
			t.Fatalf("unbound proof changed usage to %d/%d", up, down)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("unbound proof changed spool entries")
		}

		// 1. Old ledger uncommitted: pre-commit failure must not confirm/activate.
		prevBefore, prevAfter := trafficAccountingBeforeCommitHook, trafficAccountingAfterCommitHook
		t.Cleanup(func() {
			trafficAccountingBeforeCommitHook = prevBefore
			trafficAccountingAfterCommitHook = prevAfter
		})
		trafficAccountingBeforeCommitHook = func(*gorm.DB) error { return errors.New("simulated pre-commit failure") }
		err = coord.Migrate(ctx, clientID, "node-b", targetEgress, time.Minute, 5000)
		trafficAccountingBeforeCommitHook = prevBefore
		if err == nil {
			t.Fatal("migration confirmed with uncommitted old ledger")
		}
		if nodeB.Status(clientID).Present {
			t.Fatal("target activated before old ledger commit")
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != baseUp || down != baseDown {
			t.Fatalf("uncommitted usage changed to %d/%d", up, down)
		}
		if rows, up, down := shardHistoryTotals(t, db, oldClient.Id); rows != 2 || up != baseHistUp || down != baseHistDown {
			t.Fatalf("uncommitted history rows=%d %d/%d", rows, up, down)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("uncommitted spool entry was lost")
		}
		cp, _ = database.LoadTrafficCheckpoint(db, sampleRes.Instance, false)
		if !cp.Exists || cp.LastBatchID != 0 || cp.LastDigest != "" {
			t.Fatalf("uncommitted checkpoint advanced: %+v", cp)
		}

		// 2. Lost confirmation after DB commit: committed once, no target.
		trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error { return errors.New("simulated lost confirmation after commit") }
		err = coord.ResumeMigration(ctx, clientID)
		trafficAccountingAfterCommitHook = prevAfter
		if err == nil {
			t.Fatal("migration confirmed despite lost post-commit confirmation")
		}
		if nodeB.Status(clientID).Present {
			t.Fatal("target activated without committed confirmation proof")
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != baseUp+wireUp || down != baseDown+wireDown {
			t.Fatalf("committed-once usage = %d/%d, want %d/%d", up, down, baseUp+wireUp, baseDown+wireDown)
		}
		if rows, up, down := shardHistoryTotals(t, db, oldClient.Id); rows != 4 || up != baseHistUp+wireUp || down != baseHistDown+wireDown {
			t.Fatalf("committed-once history rows=%d %d/%d, want 4 rows %d/%d", rows, up, down, baseHistUp+wireUp, baseHistDown+wireDown)
		}
		cp, _ = database.LoadTrafficCheckpoint(db, sampleRes.Instance, false)
		if !cp.Exists || cp.LastBatchID != sampleRes.BatchID || cp.LastDigest != sampleRes.Digest {
			t.Fatalf("checkpoint after lost confirmation = %+v", cp)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("spool entry removed before confirmation proof")
		}

		// 3. Wrong database target rejected; correct target reconciles same
		// AlreadyCommitted batch without double charge.
		wrongTarget := sharding.NewAccountingUsageConfirmer("sqlite:/wrong-shard-target", source)
		_, err = wrongTarget.Confirm(ctx, settleReq)
		var cmdErr *sharding.CommandError
		if !errors.As(err, &cmdErr) || cmdErr.Code != sharding.CodeSettlementProofInvalid {
			t.Fatalf("wrong database target confirm error = %v", err)
		}
		if nodeB.Status(clientID).Present {
			t.Fatal("target activated after wrong-target confirmation")
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != baseUp+wireUp || down != baseDown+wireDown {
			t.Fatalf("usage after wrong target proof = %d/%d", up, down)
		}
		if rows, up, down := shardHistoryTotals(t, db, oldClient.Id); rows != 4 || up != baseHistUp+wireUp || down != baseHistDown+wireDown {
			t.Fatalf("history after wrong target proof rows=%d %d/%d", rows, up, down)
		}

		requireNoErrorShard(t, coord.ResumeMigration(ctx, clientID))
		own, _ := coord.Ownership(clientID)
		if own.Owner != "node-b" || own.Generation != 2 || own.MigrationInProgress {
			t.Fatalf("ownership after committed proof = %+v", own)
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != baseUp+wireUp || down != baseDown+wireDown {
			t.Fatalf("usage after confirmed migration = %d/%d (no double charge)", up, down)
		}
		if rows, up, down := shardHistoryTotals(t, db, oldClient.Id); rows != 4 || up != baseHistUp+wireUp || down != baseHistDown+wireDown {
			t.Fatalf("history after confirmed migration rows=%d %d/%d (no duplicate)", rows, up, down)
		}
		expectedRemaining := oldInitialQuota - wireUp - wireDown
		targetStatus := nodeB.Status(clientID)
		if !targetStatus.Present || targetStatus.Generation != 2 || targetStatus.RemainingQuota != expectedRemaining {
			t.Fatalf("target snapshot after migration = %+v, want remaining %d", targetStatus, expectedRemaining)
		}
		_, entry, err := coord.Entry(clientID)
		requireNoErrorShard(t, err)
		targetUpload := fmt.Sprintf("after-migration-%s-tail", strings.Repeat("z", 27))
		status, targetUserBody := shardRawHTTP(t, httpClient, entry, token, http.MethodPost, targetUpload)
		targetMu.Lock()
		targetEgressReceived := targetGot
		wantTargetBody := targetReply
		targetMu.Unlock()
		if status != http.StatusOK || targetUserBody != wantTargetBody {
			t.Fatalf("target user response status=%d body=%q want=%q", status, targetUserBody, wantTargetBody)
		}
		if targetEgressReceived != targetUpload {
			t.Fatalf("target egress received %q, want %q", targetEgressReceived, targetUpload)
		}
		if oldHits.Load() != 1 || targetHits.Load() != 1 || bridge.dials.Load() != 1 {
			t.Fatalf("hits old=%d target=%d trackerDials=%d, want 1/1/1", oldHits.Load(), targetHits.Load(), bridge.dials.Load())
		}
		wantAfterTarget := expectedRemaining - int64(len(targetUpload)) - int64(len(wantTargetBody))
		if got := nodeB.Status(clientID).RemainingQuota; got != wantAfterTarget {
			t.Fatalf("target remaining after response = %d, want %d", got, wantAfterTarget)
		}

		// 4. Adapter retry idempotent; tampered/mismatched requests rejected.
		callsBefore := source.Calls()
		receiptOne, err := confirmer.Confirm(ctx, settleReq)
		requireNoErrorShard(t, err)
		receiptTwo, err := confirmer.Confirm(ctx, settleReq)
		requireNoErrorShard(t, err)
		if receiptOne == "" || receiptOne != receiptTwo || source.Calls() != callsBefore {
			t.Fatalf("idempotent retry receipt=%q/%q calls=%d->%d", receiptOne, receiptTwo, callsBefore, source.Calls())
		}
		badUsage := settleReq
		badUsage.Usage.BytesDown++
		_, err = confirmer.Confirm(ctx, badUsage)
		if !errors.As(err, &cmdErr) || cmdErr.Code != sharding.CodeSettlementConflict {
			t.Fatalf("usage mismatch retry error = %v", err)
		}
		for _, bad := range []sharding.SettlementRequest{
			{ClientID: clientID, NodeID: "node-c", Generation: 1, Usage: oldFinal.Usage},
			{ClientID: clientID, NodeID: "node-a", Generation: 2, Usage: oldFinal.Usage},
		} {
			if _, err := confirmer.Confirm(ctx, bad); err == nil {
				t.Fatalf("mismatched proof identity %+v was confirmed", bad)
			}
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != baseUp+wireUp || down != baseDown+wireDown {
			t.Fatalf("retries changed usage to %d/%d", up, down)
		}

		// 5. Delete and recreate same display name: old stable-id history
		// remains, new id starts empty, old proof cannot confirm new id.
		if err := db.Delete(&model.Client{}, oldClient.Id).Error; err != nil {
			t.Fatal(err)
		}
		newClient := &model.Client{Name: oldClient.Name, Enable: true}
		if err := db.Create(newClient).Error; err != nil {
			t.Fatal(err)
		}
		if newClient.Id == oldClient.Id {
			t.Fatalf("recreated client reused id %d", oldClient.Id)
		}
		if rows, up, down := shardHistoryTotals(t, db, oldClient.Id); rows != 4 || up != baseHistUp+wireUp || down != baseHistDown+wireDown {
			t.Fatalf("old stable-id history lost after same-name recreate: rows=%d %d/%d", rows, up, down)
		}
		if up, down := shardUsageTotals(t, db, newClient.Id); up != 0 || down != 0 {
			t.Fatalf("recreated same-name client inherited usage %d/%d", up, down)
		}
		if _, err := confirmer.Confirm(ctx, sharding.SettlementRequest{
			ClientID: sharding.ClientID(newClient.Id), NodeID: "node-a", Generation: 1, Usage: oldFinal.Usage,
		}); err == nil {
			t.Fatal("old proof was confirmed for recreated same-name client id")
		}
		if up, down := shardUsageTotals(t, db, newClient.Id); up != 0 || down != 0 {
			t.Fatalf("recreated client charged by old proof: %d/%d", up, down)
		}
	})
}

func TestShardSettlementExplicitModeReceiptsBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		ctx := context.Background()
		target, err := database.UsageBatchTargetIdentity(db)
		if err != nil {
			t.Fatal(err)
		}

		// Zero traffic with history enabled: only an explicit zero-traffic
		// receipt is accepted; no fake history row is written.
		zeroClient := &model.Client{Name: "shard-zero", Enable: true}
		if err := db.Create(zeroClient).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: zeroClient.Id, TotalUp: 7, TotalDown: 9}).Error; err != nil {
			t.Fatal(err)
		}
		zeroTracker := core.NewSessionTracker()
		zeroAcc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		zeroSample, err := zeroAcc.Sample(zeroTracker, db, TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60})
		requireNoErrorShard(t, err)
		zeroPending, ok := zeroTracker.PendingTrafficBatch()
		if !ok || len(zeroPending.Users) != 0 || len(zeroPending.Inbound) != 0 || len(zeroPending.Outbound) != 0 || len(zeroPending.Unmanaged) != 0 {
			t.Fatalf("expected empty tracker batch, got %+v ok=%v", zeroPending, ok)
		}
		zeroID := sharding.ClientID(zeroClient.Id)
		zeroSource := &shardProofSource{
			t: t, acc: zeroAcc, tracker: zeroTracker, db: db, target: target,
			binding: &shardTrackerBinding{
				ClientID: zeroID, NodeID: "node-a", Generation: 1,
				Instance: zeroSample.Instance, BatchID: zeroSample.BatchID, Digest: zeroSample.Digest,
			},
		}
		zeroReq := sharding.SettlementRequest{ClientID: zeroID, NodeID: "node-a", Generation: 1, Usage: sharding.Usage{}}
		zeroProof, err := zeroSource.SettleAndProve(ctx, zeroReq)
		requireNoErrorShard(t, err)
		if !zeroProof.ZeroTraffic || zeroProof.HistoryVerified || zeroProof.HistoryDisabled || zeroProof.HistoryRows != 0 || zeroProof.BytesUp != 0 || zeroProof.BytesDown != 0 {
			t.Fatalf("unexpected zero-traffic proof: %+v", zeroProof)
		}
		if up, down := shardUsageTotals(t, db, zeroClient.Id); up != 7 || down != 9 {
			t.Fatalf("zero-traffic settlement changed usage to %d/%d", up, down)
		}
		if rows, _, _ := shardHistoryTotals(t, db, zeroClient.Id); rows != 0 {
			t.Fatalf("zero-traffic settlement fabricated %d history rows", rows)
		}
		badZero := zeroProof
		badZero.ZeroTraffic = false
		if _, err := sharding.NewAccountingUsageConfirmer(target, shardStaticProofSource{proof: badZero}).Confirm(ctx, zeroReq); err == nil {
			t.Fatal("zero-traffic proof without explicit receipt was accepted")
		}
		if _, err := sharding.NewAccountingUsageConfirmer(target, zeroSource).Confirm(ctx, zeroReq); err != nil {
			t.Fatalf("explicit zero-traffic receipt rejected: %v", err)
		}

		// History disabled with real tracker traffic: usage is committed as
		// delta from the non-zero baseline, history stays untouched, and only an
		// explicit history-disabled receipt is accepted.
		histClient := &model.Client{Name: "shard-history-off", Enable: true}
		if err := db.Create(histClient).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: histClient.Id, TotalUp: 50, TotalDown: 60}).Error; err != nil {
			t.Fatal(err)
		}
		histTracker := core.NewSessionTracker()
		routeShardTrackerBytes(t, histTracker, uint64(histClient.Id), histClient.Name, 5, 7)
		histAcc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		histSample, err := histAcc.Sample(histTracker, db, TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60})
		requireNoErrorShard(t, err)
		histPending, ok := histTracker.PendingTrafficBatch()
		if !ok || len(histPending.Users) != 1 || histPending.Users[0].ClientID != uint64(histClient.Id) ||
			histPending.Users[0].Up != 5 || histPending.Users[0].Down != 7 {
			t.Fatalf("unexpected history-off tracker batch: %+v ok=%v", histPending, ok)
		}
		histID := sharding.ClientID(histClient.Id)
		histSource := &shardProofSource{
			t: t, acc: histAcc, tracker: histTracker, db: db, target: target,
			binding: &shardTrackerBinding{
				ClientID: histID, NodeID: "node-a", Generation: 1,
				Instance: histSample.Instance, BatchID: histSample.BatchID, Digest: histSample.Digest,
			},
		}
		histReq := sharding.SettlementRequest{ClientID: histID, NodeID: "node-a", Generation: 1, Usage: sharding.Usage{Requests: 1, BytesUp: 5, BytesDown: 7}}
		histProof, err := histSource.SettleAndProve(ctx, histReq)
		requireNoErrorShard(t, err)
		if !histProof.HistoryDisabled || histProof.HistoryVerified || histProof.HistoryRows != 0 || histProof.BytesUp != 5 || histProof.BytesDown != 7 {
			t.Fatalf("unexpected history-disabled proof: %+v", histProof)
		}
		if up, down := shardUsageTotals(t, db, histClient.Id); up != 55 || down != 67 {
			t.Fatalf("history-disabled usage delta = %d/%d, want 55/67", up, down)
		}
		if rows, _, _ := shardHistoryTotals(t, db, histClient.Id); rows != 0 {
			t.Fatalf("history-disabled settlement fabricated %d history rows", rows)
		}
		badHist := histProof
		badHist.HistoryDisabled = false
		if _, err := sharding.NewAccountingUsageConfirmer(target, shardStaticProofSource{proof: badHist}).Confirm(ctx, histReq); err == nil {
			t.Fatal("history-disabled proof without explicit receipt was accepted")
		}
		if _, err := sharding.NewAccountingUsageConfirmer(target, histSource).Confirm(ctx, histReq); err != nil {
			t.Fatalf("explicit history-disabled receipt rejected: %v", err)
		}
	})
}
