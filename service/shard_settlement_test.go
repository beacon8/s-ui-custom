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

// exchangeShardTrackerTraffic routes a single synthetic loopback connection
// through the real core SessionTracker. This is the same raw counter path used
// by TCP sessions: client writes become read/up counters and writes back to
// the client become write/down counters.
func exchangeShardTrackerTraffic(t *testing.T, tracker *core.SessionTracker, clientID uint64, name string, upBytes, downBytes int) {
	t.Helper()
	client, server := net.Pipe()
	metadata := adapter.InboundContext{
		Inbound:     "shard-in",
		User:        name,
		Source:      M.ParseSocksaddr("127.0.0.1:21001"),
		Destination: M.ParseSocksaddr("127.0.0.1:21002"),
	}
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: clientID, Name: name})
	tracked := tracker.RoutedConnection(ctx, server, metadata, nil, &shardTestOutbound{tag: "direct"})
	if upBytes > 0 {
		writeErr := make(chan error, 1)
		go func() {
			_, err := client.Write(bytes.Repeat([]byte("u"), upBytes))
			writeErr <- err
		}()
		buf := make([]byte, upBytes)
		if _, err := io.ReadFull(tracked, buf); err != nil {
			t.Fatalf("read uploaded tracker traffic: %v", err)
		}
		if err := <-writeErr; err != nil {
			t.Fatalf("write uploaded tracker traffic: %v", err)
		}
	}
	if downBytes > 0 {
		readErr := make(chan error, 1)
		go func() {
			buf := make([]byte, downBytes)
			_, err := io.ReadFull(client, buf)
			readErr <- err
		}()
		if _, err := tracked.Write(bytes.Repeat([]byte("d"), downBytes)); err != nil {
			t.Fatalf("write downloaded tracker traffic: %v", err)
		}
		if err := <-readErr; err != nil {
			t.Fatalf("read downloaded tracker traffic: %v", err)
		}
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

// shardProofSource is the test-side adapter from real TrafficAccounting,
// traffic_checkpoints, stats history and client_usage to the central
// CommittedSettlementProof. The node/generation binding is supplied explicitly
// for the single independent old-node tracker; production has no schema for
// this binding yet, so it must be a durable journal there.
type shardProofSource struct {
	t       *testing.T
	acc     *TrafficAccounting
	tracker *core.SessionTracker
	db      *gorm.DB
	target  string
	binding *shardTrackerBinding

	mu     sync.Mutex
	calls  int
	cached *sharding.CommittedSettlementProof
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

func (s *shardProofSource) verifyDatabase(proof sharding.CommittedSettlementProof) error {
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
	usage, err := database.LoadClientUsage(s.db, []uint{uint(proof.ClientID)})
	if err != nil {
		return err
	}
	row, ok := usage[uint(proof.ClientID)]
	if !ok {
		return fmt.Errorf("shard proof client %d has no usage row", proof.ClientID)
	}
	if row.TotalUp != proof.BytesUp || row.TotalDown != proof.BytesDown {
		return fmt.Errorf("shard proof usage mismatch for client %d: db=%d/%d proof=%d/%d",
			proof.ClientID, row.TotalUp, row.TotalDown, proof.BytesUp, proof.BytesDown)
	}
	rows, up, down := shardHistoryTotals(s.t, s.db, uint(proof.ClientID))
	if rows == 0 || up != proof.BytesUp || down != proof.BytesDown {
		return fmt.Errorf("shard proof history mismatch for client %d: rows=%d %d/%d want %d/%d",
			proof.ClientID, rows, up, down, proof.BytesUp, proof.BytesDown)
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
	if len(pending.Users) != 1 {
		return sharding.CommittedSettlementProof{}, fmt.Errorf("single-client tracker returned %d user entries", len(pending.Users))
	}
	batchClient := sharding.ClientID(pending.Users[0].ClientID)
	up, down := pending.Users[0].Up, pending.Users[0].Down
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
		HistoryVerified:   true,
		Committed:         true,
		AlreadyCommitted:  res.AlreadyCommitted,
	}
	rows, histUp, histDown := shardHistoryTotals(s.t, s.db, uint(batchClient))
	if rows == 0 || histUp != up || histDown != down {
		return sharding.CommittedSettlementProof{}, fmt.Errorf("committed history mismatch: rows=%d %d/%d want %d/%d", rows, histUp, histDown, up, down)
	}
	proof.HistoryRows = rows
	if err := s.verifyDatabase(proof); err != nil {
		return sharding.CommittedSettlementProof{}, err
	}
	cached := proof
	s.cached = &cached
	return proof, nil
}

func shardEgressServer(t *testing.T, body string, hits *atomic.Int64) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL[len("http://"):]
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

func TestShardSettlementRealAccountingBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		oldClient := &model.Client{Name: "shard-old", Enable: true}
		if err := db.Create(oldClient).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: oldClient.Id}).Error; err != nil {
			t.Fatal(err)
		}
		const token = "synthetic-sharding-accounting-token"
		clientID := sharding.ClientID(oldClient.Id)
		tracker := core.NewSessionTracker()
		exchangeShardTrackerTraffic(t, tracker, uint64(oldClient.Id), oldClient.Name, 3, 4)

		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		target, err := database.UsageBatchTargetIdentity(db)
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		sampleRes, err := acc.Sample(tracker, db, opts)
		if err != nil {
			t.Fatalf("sample real tracker batch: %v", err)
		}
		pending, ok := tracker.PendingTrafficBatch()
		if !ok || pending.Instance != sampleRes.Instance || pending.ID != sampleRes.BatchID {
			t.Fatalf("pending batch after sample = %+v ok=%v res=%+v", pending, ok, sampleRes)
		}
		if len(pending.Users) != 1 || pending.Users[0].ClientID != uint64(oldClient.Id) ||
			pending.Users[0].Up != 3 || pending.Users[0].Down != 4 {
			t.Fatalf("unexpected real tracker batch users: %+v", pending.Users)
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != 0 || down != 0 {
			t.Fatalf("usage before settlement = %d/%d, want 0/0", up, down)
		}
		cp, err := database.LoadTrafficCheckpoint(db, sampleRes.Instance, false)
		if err != nil || !cp.Exists || cp.LastBatchID != 0 || cp.LastDigest != "" {
			t.Fatalf("zero checkpoint before settlement = %+v err=%v", cp, err)
		}

		oldHits := &atomic.Int64{}
		targetHits := &atomic.Int64{}
		oldEgress := shardEgressServer(t, "down", oldHits)
		targetEgress := shardEgressServer(t, "next", targetHits)
		secretA, secretB := "shard-a-secret-synthetic", "shard-b-secret-synthetic"
		nodeA := sharding.NewNode("node-a", secretA, nil)
		nodeB := sharding.NewNode("node-b", secretB, nil)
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
			binding: &shardTrackerBinding{
				ClientID:   clientID,
				NodeID:     "node-a",
				Generation: 1,
				Instance:   sampleRes.Instance,
				BatchID:    sampleRes.BatchID,
				Digest:     sampleRes.Digest,
			},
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
		if _, err := coord.Assign(ctx, clientID, "node-a", sharding.CredentialHash(token), oldEgress, time.Hour, 100); err != nil {
			t.Fatalf("assign old node: %v", err)
		}
		if status, body := shardRawHTTP(t, httpClient, nodeA.EntryAddr(), token, http.MethodPost, "old"); status != http.StatusOK || body != "down" {
			t.Fatalf("old loopback request status=%d body=%q", status, body)
		}
		oldFinal := nodeA.Status(clientID)
		if !oldFinal.Present || oldFinal.Usage.Requests != 1 || oldFinal.Usage.BytesUp != 3 || oldFinal.Usage.BytesDown != 4 || oldFinal.RemainingQuota != 93 {
			t.Fatalf("old node snapshot before migration = %+v", oldFinal)
		}
		settleReq := sharding.SettlementRequest{ClientID: clientID, NodeID: "node-a", Generation: 1, Usage: oldFinal.Usage}

		// Existing 06 traffic accounting does not persist node/generation. Without
		// that durable binding the central adapter must refuse rather than infer
		// it from a tracker instance or display name.
		unbound := &shardProofSource{t: t, acc: acc, tracker: tracker, db: db, target: target, binding: nil}
		unboundConfirmer := sharding.NewAccountingUsageConfirmer(target, unbound)
		if _, err := unboundConfirmer.Confirm(ctx, settleReq); err == nil || !strings.Contains(err.Error(), "missing durable node/generation binding") {
			t.Fatalf("unbound proof source error = %v", err)
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != 0 || down != 0 {
			t.Fatalf("unbound proof changed usage to %d/%d", up, down)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("unbound proof changed spool entries")
		}

		// 1. Old ledger uncommitted: a pre-commit failure must not confirm or
		// activate the target or change usage/checkpoint/history.
		prevBefore, prevAfter := trafficAccountingBeforeCommitHook, trafficAccountingAfterCommitHook
		t.Cleanup(func() {
			trafficAccountingBeforeCommitHook = prevBefore
			trafficAccountingAfterCommitHook = prevAfter
		})
		trafficAccountingBeforeCommitHook = func(*gorm.DB) error { return errors.New("simulated pre-commit failure") }
		err = coord.Migrate(ctx, clientID, "node-b", targetEgress, time.Minute, 1000)
		trafficAccountingBeforeCommitHook = prevBefore
		if err == nil {
			t.Fatal("migration confirmed with uncommitted old ledger")
		}
		if nodeB.Status(clientID).Present {
			t.Fatal("target activated before old ledger commit")
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != 0 || down != 0 {
			t.Fatalf("uncommitted usage changed to %d/%d", up, down)
		}
		if rows, up, down := shardHistoryTotals(t, db, oldClient.Id); rows != 0 || up != 0 || down != 0 {
			t.Fatalf("uncommitted history rows=%d %d/%d", rows, up, down)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("uncommitted spool entry was lost")
		}
		cp, _ = database.LoadTrafficCheckpoint(db, sampleRes.Instance, false)
		if !cp.Exists || cp.LastBatchID != 0 || cp.LastDigest != "" {
			t.Fatalf("uncommitted checkpoint advanced: %+v", cp)
		}

		// 2. Lost confirmation after DB commit: usage/checkpoint/history are
		// committed once, but no receipt means no target activation. Retrying
		// TrafficAccounting must prove AlreadyCommitted without double charge.
		trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error { return errors.New("simulated lost confirmation after commit") }
		err = coord.ResumeMigration(ctx, clientID)
		trafficAccountingAfterCommitHook = prevAfter
		if err == nil {
			t.Fatal("migration confirmed despite lost post-commit confirmation")
		}
		if nodeB.Status(clientID).Present {
			t.Fatal("target activated without committed confirmation proof")
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != 3 || down != 4 {
			t.Fatalf("committed-once usage = %d/%d, want 3/4", up, down)
		}
		if rows, up, down := shardHistoryTotals(t, db, oldClient.Id); rows != 2 || up != 3 || down != 4 {
			t.Fatalf("committed-once history rows=%d %d/%d, want 2 rows 3/4", rows, up, down)
		}
		cp, _ = database.LoadTrafficCheckpoint(db, sampleRes.Instance, false)
		if !cp.Exists || cp.LastBatchID != sampleRes.BatchID || cp.LastDigest != sampleRes.Digest {
			t.Fatalf("checkpoint after lost confirmation = %+v", cp)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("spool entry removed before confirmation proof")
		}

		// 3. Wrong expected database target is refused even though accounting
		// has committed; then the correct target adapter reconciles the same
		// committed batch without charging twice.
		wrongTarget := sharding.NewAccountingUsageConfirmer("sqlite:/wrong-shard-target", source)
		_, err = wrongTarget.Confirm(ctx, settleReq)
		var cmdErr *sharding.CommandError
		if !errors.As(err, &cmdErr) || cmdErr.Code != sharding.CodeSettlementProofInvalid {
			t.Fatalf("wrong database target confirm error = %v", err)
		}
		if nodeB.Status(clientID).Present {
			t.Fatal("target activated after wrong-target confirmation")
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != 3 || down != 4 {
			t.Fatalf("usage after wrong target proof = %d/%d, want 3/4", up, down)
		}
		if rows, up, down := shardHistoryTotals(t, db, oldClient.Id); rows != 2 || up != 3 || down != 4 {
			t.Fatalf("history after wrong target proof rows=%d %d/%d", rows, up, down)
		}

		requireNoErrorShard(t, coord.ResumeMigration(ctx, clientID))
		own, _ := coord.Ownership(clientID)
		if own.Owner != "node-b" || own.Generation != 2 || own.MigrationInProgress {
			t.Fatalf("ownership after committed proof = %+v", own)
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != 3 || down != 4 {
			t.Fatalf("usage after confirmed migration = %d/%d, want 3/4 (no double charge)", up, down)
		}
		if rows, up, down := shardHistoryTotals(t, db, oldClient.Id); rows != 2 || up != 3 || down != 4 {
			t.Fatalf("history after confirmed migration rows=%d %d/%d, want 2 rows 3/4", rows, up, down)
		}
		targetStatus := nodeB.Status(clientID)
		if !targetStatus.Present || targetStatus.Generation != 2 || targetStatus.RemainingQuota != 93 {
			t.Fatalf("target snapshot after migration = %+v, want remaining 93 (100-3-4)", targetStatus)
		}
		_, entry, err := coord.Entry(clientID)
		requireNoErrorShard(t, err)
		if status, body := shardRawHTTP(t, httpClient, entry, token, http.MethodGet, ""); status != http.StatusOK || body != "next" {
			t.Fatalf("target loopback request status=%d body=%q", status, body)
		}
		if oldHits.Load() != 1 || targetHits.Load() != 1 {
			t.Fatalf("egress hits old=%d target=%d, want 1/1", oldHits.Load(), targetHits.Load())
		}
		if got := nodeB.Status(clientID).RemainingQuota; got != 89 {
			t.Fatalf("target remaining after 4-byte response = %d, want 89", got)
		}

		// 4. Adapter retry is idempotent; tampered/mismatched requests never
		// charge again or confirm another identity.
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
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != 3 || down != 4 {
			t.Fatalf("conflicting retry changed usage to %d/%d", up, down)
		}
		badIdentity := []sharding.SettlementRequest{
			{ClientID: clientID, NodeID: "node-c", Generation: 1, Usage: oldFinal.Usage},
			{ClientID: clientID, NodeID: "node-a", Generation: 2, Usage: oldFinal.Usage},
		}
		for _, bad := range badIdentity {
			if _, err := confirmer.Confirm(ctx, bad); err == nil {
				t.Fatalf("mismatched proof identity %+v was confirmed", bad)
			}
		}
		if up, down := shardUsageTotals(t, db, oldClient.Id); up != 3 || down != 4 {
			t.Fatalf("mismatched identity changed usage to %d/%d", up, down)
		}

		// 5. Delete old client and recreate with the same display name: old
		// stable-id history remains, new id gets no old usage, and the old
		// proof cannot be confirmed for the new id.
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
		if rows, up, down := shardHistoryTotals(t, db, oldClient.Id); rows != 2 || up != 3 || down != 4 {
			t.Fatalf("old stable-id history lost after same-name recreate: rows=%d %d/%d", rows, up, down)
		}
		if up, down := shardUsageTotals(t, db, newClient.Id); up != 0 || down != 0 {
			t.Fatalf("recreated same-name client inherited usage %d/%d", up, down)
		}
		_, err = confirmer.Confirm(ctx, sharding.SettlementRequest{
			ClientID:   sharding.ClientID(newClient.Id),
			NodeID:     "node-a",
			Generation: 1,
			Usage:      oldFinal.Usage,
		})
		if err == nil {
			t.Fatal("old proof was confirmed for recreated same-name client id")
		}
		if up, down := shardUsageTotals(t, db, newClient.Id); up != 0 || down != 0 {
			t.Fatalf("recreated client charged by old proof: %d/%d", up, down)
		}
	})
}

func requireNoErrorShard(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
