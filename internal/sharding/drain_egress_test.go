package sharding

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitNodeStatus(t *testing.T, node *Node, clientID ClientID, pred func(NodeStatus) bool) NodeStatus {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := node.Status(clientID)
		if pred(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("node status for client %d did not reach condition; last=%+v", clientID, st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestInFlightDrainFinalSnapshotBlocksSwitch uses a real loopback response
// barrier: the old egress flushes one chunk and withholds the last byte while
// migration is requested. The coordinator must observe only a draining state,
// never confirm usage or activate the target, until the last byte has been
// forwarded and the final per-generation snapshot is frozen.
func TestInFlightDrainFinalSnapshotBlocksSwitch(t *testing.T) {
	f := newFixture(t)
	egressTarget := newTestEgress(t, "egress-drain-target")

	started := make(chan string, 1)
	firstSent := make(chan struct{}, 1)
	release := make(chan struct{})
	var oldHits atomic.Int64
	oldServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oldHits.Add(1)
		body, _ := io.ReadAll(r.Body)
		started <- string(body)
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("first-"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		firstSent <- struct{}{}
		<-release
		_, _ = w.Write([]byte("last"))
	}))
	t.Cleanup(oldServer.Close)

	const (
		alice      = ClientID(9001)
		tokenAlice = "synthetic-alice-token-drain"
		payload    = "synthetic-request-body-payload"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), strings.TrimPrefix(oldServer.URL, "http://"), time.Hour, -1)
	requireNoError(t, err)

	type clientResult struct {
		status int
		body   string
		err    error
	}
	resultCh := make(chan clientResult, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, "http://"+f.nodeA.EntryAddr()+"/drain?rid=inflight", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+tokenAlice)
		req.Header.Set("Content-Type", "text/plain")
		resp, err := f.client.Do(req)
		if err != nil {
			resultCh <- clientResult{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		resultCh <- clientResult{status: resp.StatusCode, body: string(body), err: err}
	}()

	select {
	case got := <-started:
		if got != payload {
			t.Fatalf("egress received body %q, want %q", got, payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("egress never received in-flight request body")
	}
	select {
	case <-firstSent:
	case <-time.After(3 * time.Second):
		t.Fatal("egress never flushed first response chunk")
	}

	// Old egress has not sent its last byte yet. Migration must isolate new
	// traffic but report draining and perform no confirmation or activation.
	err = f.coord.Migrate(ctx, alice, "node-b", egressTarget.Addr(), time.Minute, -1)
	requireCode(t, err, CodeOldDraining)
	// Retry and resume while draining still cannot confirm or activate.
	err = f.coord.Migrate(ctx, alice, "node-b", egressTarget.Addr(), time.Minute, -1)
	requireCode(t, err, CodeMigrationInProgress)
	err = f.coord.ResumeMigration(ctx, alice)
	requireCode(t, err, CodeOldDraining)
	draining := f.nodeA.Status(alice)
	if !draining.Isolated || !draining.Draining || draining.Settled || draining.Inflight != 1 || draining.Ambiguous != "" || draining.Usage.Requests != 0 {
		t.Fatalf("unexpected draining status: %+v", draining)
	}
	if f.nodeB.Status(alice).Present {
		t.Fatal("target activated while old in-flight response was still streaming")
	}
	if got := len(f.confirmer.requests()); got != 0 {
		t.Fatalf("usage confirmed while in-flight: %d", got)
	}
	if egressTarget.Hits() != 0 {
		t.Fatalf("target egress hit during drain: %d", egressTarget.Hits())
	}
	own, _ := f.coord.Ownership(alice)
	if own.Owner != "node-a" || own.Generation != 1 || !own.MigrationInProgress {
		t.Fatalf("ownership switched during drain: %+v", own)
	}

	// New requests on the isolated old node are rejected without touching the
	// old egress or any fallback.
	requireEntryDenied(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/drain?rid=new"), http.StatusForbidden, CodeClientIsolated)
	requireEntryDenied(t, f.request(f.nodeB.EntryAddr(), tokenAlice, "/drain?rid=new"), http.StatusUnauthorized, CodeUnknownClient)
	if oldHits.Load() != 1 {
		t.Fatalf("old egress hits during drain = %d, want 1", oldHits.Load())
	}

	// Release the final byte and prove the complete body arrived before the
	// final snapshot appears.
	close(release)
	select {
	case got := <-resultCh:
		requireNoError(t, got.err)
		if got.status != http.StatusOK || got.body != "first-last" {
			t.Fatalf("client result status=%d body=%q", got.status, got.body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("client did not receive final response bytes")
	}
	final := waitNodeStatus(t, f.nodeA, alice, func(st NodeStatus) bool { return st.Settled })
	if !final.Isolated || final.Draining || final.Inflight != 0 || final.Ambiguous != "" {
		t.Fatalf("unexpected final old status: %+v", final)
	}
	if final.Usage.Requests != 1 || final.Usage.BytesUp != int64(len(payload)) || final.Usage.BytesDown != int64(len("first-last")) {
		t.Fatalf("unexpected final usage: %+v", final.Usage)
	}
	if got := len(f.confirmer.requests()); got != 0 {
		t.Fatalf("usage confirmed before resume: %d", got)
	}
	if f.nodeB.Status(alice).Present || egressTarget.Hits() != 0 {
		t.Fatal("target became active before resume confirmation")
	}

	requireNoError(t, f.coord.ResumeMigration(ctx, alice))
	own, _ = f.coord.Ownership(alice)
	if own.Owner != "node-b" || own.Generation != 2 || own.MigrationInProgress {
		t.Fatalf("unexpected ownership after drain resume: %+v", own)
	}
	confirms := f.confirmer.requests()
	if len(confirms) != 1 || confirms[0].Usage != final.Usage {
		t.Fatalf("settlement usage = %+v, want final snapshot %+v", confirms, final.Usage)
	}
	if owner, ok := f.coord.EgressOwner(strings.TrimPrefix(oldServer.URL, "http://")); ok {
		t.Fatalf("old egress still reserved by %d after completion", owner)
	}
	_, entry, err := f.coord.Entry(alice)
	requireNoError(t, err)
	requireEntryMarker(t, f.request(entry, tokenAlice, "/after?rid=moved"), "egress-drain-target", "rid=moved")
	if oldHits.Load() != 1 || egressTarget.Hits() != 1 {
		t.Fatalf("unexpected post-switch hits old=%d target=%d", oldHits.Load(), egressTarget.Hits())
	}
}

func TestCanceledInFlightBlocksSettlement(t *testing.T) {
	f := newFixture(t)
	firstSent := make(chan struct{}, 1)
	releaseNext := make(chan struct{})
	var hits atomic.Int64
	chunk := strings.Repeat("x", 4096)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial-"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		firstSent <- struct{}{}
		select {
		case <-releaseNext:
		case <-time.After(3 * time.Second):
			return
		}
		for i := 0; i < 64; i++ {
			if _, err := w.Write([]byte(chunk)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(slow.Close)
	egressTarget := newTestEgress(t, "egress-cancel-target")

	const (
		alice      = ClientID(9101)
		tokenAlice = "synthetic-alice-token-cancel"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), strings.TrimPrefix(slow.URL, "http://"), time.Hour, -1)
	requireNoError(t, err)

	reqCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+f.nodeA.EntryAddr()+"/cancel", nil)
		req.Header.Set("Authorization", "Bearer "+tokenAlice)
		resp, err := f.client.Do(req)
		if err != nil {
			done <- err
			return
		}
		buf := make([]byte, len("partial-"))
		_, err = io.ReadFull(resp.Body, buf)
		cancel()
		_ = resp.Body.Close()
		done <- err
	}()
	select {
	case <-firstSent:
	case <-time.After(3 * time.Second):
		t.Fatal("slow egress did not start response")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("client request did not finish after cancel")
	}
	// The client is gone; releasing more egress bytes makes the node's
	// response copy fail, so accounting cannot be treated as settled.
	time.Sleep(30 * time.Millisecond)
	close(releaseNext)
	st := waitNodeStatus(t, f.nodeA, alice, func(st NodeStatus) bool { return st.Inflight == 0 && st.Ambiguous != "" })
	if st.Settled || st.Usage.Requests != 0 {
		t.Fatalf("canceled request was reported as settled usage: %+v", st)
	}

	err = f.coord.Migrate(ctx, alice, "node-b", egressTarget.Addr(), time.Minute, -1)
	requireCode(t, err, CodeOldUsageAmbiguous)
	old := f.nodeA.Status(alice)
	if !old.Isolated || old.Settled || old.Ambiguous == "" {
		t.Fatalf("old node should be isolated with ambiguous accounting: %+v", old)
	}
	if f.nodeB.Status(alice).Present || egressTarget.Hits() != 0 {
		t.Fatal("target activated despite ambiguous canceled request")
	}
	if got := len(f.confirmer.requests()); got != 0 {
		t.Fatalf("ambiguous usage was confirmed: %d", got)
	}
	err = f.coord.ResumeMigration(ctx, alice)
	requireCode(t, err, CodeOldUsageAmbiguous)
	if f.nodeB.Status(alice).Present || len(f.confirmer.requests()) != 0 {
		t.Fatal("resume activated target after ambiguous usage")
	}
	requireEntryDenied(t, f.request(f.nodeA.EntryAddr(), tokenAlice, "/cancel?again=1"), http.StatusForbidden, CodeClientIsolated)
	if hits.Load() != 1 {
		t.Fatalf("slow egress hits = %d, want 1", hits.Load())
	}
}

func TestRequestUploadFailureBlocksSettlement(t *testing.T) {
	f := newFixture(t)
	egress := newTestEgress(t, "egress-upload-fail")
	const (
		alice      = ClientID(9201)
		tokenAlice = "synthetic-alice-token-upload"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egress.Addr(), time.Hour, -1)
	requireNoError(t, err)

	conn, err := net.DialTimeout("tcp", f.nodeA.EntryAddr(), time.Second)
	requireNoError(t, err)
	_, err = io.WriteString(conn, "POST /partial HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer "+tokenAlice+"\r\nContent-Length: 100\r\n\r\npartial")
	requireNoError(t, err)
	requireNoError(t, conn.Close())

	st := waitNodeStatus(t, f.nodeA, alice, func(st NodeStatus) bool { return st.Inflight == 0 && st.Ambiguous != "" })
	if st.Settled || st.Usage.Requests != 0 || egress.Hits() != 0 {
		t.Fatalf("partial request upload was not rejected as ambiguous: %+v hits=%d", st, egress.Hits())
	}
	err = f.coord.Migrate(ctx, alice, "node-b", egress.Addr(), time.Minute, -1)
	requireCode(t, err, CodeOldUsageAmbiguous)
	if f.nodeB.Status(alice).Present || len(f.confirmer.requests()) != 0 || egress.Hits() != 0 {
		t.Fatal("target activated or egress reached after failed upload")
	}
}

func TestExclusiveEgressReservations(t *testing.T) {
	f := newFixture(t)
	egressA1 := newTestEgress(t, "egress-excl-a1")
	egressB2 := newTestEgress(t, "egress-excl-b2")
	egressC := newTestEgress(t, "egress-excl-c")

	const (
		alice      = ClientID(9301)
		bob        = ClientID(9302)
		tokenAlice = "synthetic-alice-token-excl"
		tokenBob   = "synthetic-bob-token-excl"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), time.Hour, -1)
	requireNoError(t, err)
	if owner, ok := f.coord.EgressOwner(egressA1.Addr()); !ok || owner != alice {
		t.Fatalf("egress A1 owner = %d,%v, want Alice", owner, ok)
	}

	commandsBefore := len(f.transport.commandList())
	_, err = f.coord.Assign(ctx, bob, "node-b", CredentialHash(tokenBob), egressA1.Addr(), time.Hour, -1)
	requireCode(t, err, CodeEgressInUse)
	if got := len(f.transport.commandList()); got != commandsBefore {
		t.Fatalf("conflicting assign issued commands: before=%d after=%d", commandsBefore, got)
	}
	if f.nodeB.Status(bob).Present {
		t.Fatal("conflicting assign delivered a grant to the node")
	}
	if owner, ok := f.coord.EgressOwner(egressA1.Addr()); !ok || owner != alice {
		t.Fatalf("conflicting assign changed owner: %d,%v", owner, ok)
	}

	_, err = f.coord.Assign(ctx, bob, "node-b", CredentialHash(tokenBob), egressB2.Addr(), time.Hour, -1)
	requireNoError(t, err)
	commandsBefore = len(f.transport.commandList())
	err = f.coord.Migrate(ctx, bob, "node-a", egressA1.Addr(), time.Minute, -1)
	requireCode(t, err, CodeEgressInUse)
	if got := len(f.transport.commandList()); got != commandsBefore {
		t.Fatalf("conflicting migrate issued commands: before=%d after=%d", commandsBefore, got)
	}
	ownBob, _ := f.coord.Ownership(bob)
	if ownBob.Owner != "node-b" || ownBob.Generation != 1 || ownBob.MigrationInProgress {
		t.Fatalf("conflicting migrate changed Bob ownership: %+v", ownBob)
	}
	if owner, ok := f.coord.EgressOwner(egressA1.Addr()); !ok || owner != alice {
		t.Fatalf("conflicting migrate changed A1 owner: %d,%v", owner, ok)
	}

	// Concurrent reservation of one free egress must pick exactly one owner.
	const (
		carol      = ClientID(9303)
		dave       = ClientID(9304)
		tokenCarol = "synthetic-carol-token-excl"
		tokenDave  = "synthetic-dave-token-excl"
	)
	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, errs[0] = f.coord.Assign(ctx, carol, "node-a", CredentialHash(tokenCarol), egressC.Addr(), time.Hour, -1)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errs[1] = f.coord.Assign(ctx, dave, "node-b", CredentialHash(tokenDave), egressC.Addr(), time.Hour, -1)
	}()
	close(start)
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("concurrent reservation errors = %v, %v", errs[0], errs[1])
	}
	winner, loser := carol, dave
	loserNode := f.nodeB
	var loserErr error = errs[1]
	if errs[0] != nil {
		winner, loser = dave, carol
		loserNode = f.nodeA
		loserErr = errs[0]
	}
	requireCode(t, loserErr, CodeEgressInUse)
	if owner, ok := f.coord.EgressOwner(egressC.Addr()); !ok || owner != winner {
		t.Fatalf("concurrent egress owner = %d,%v, want %d", owner, ok, winner)
	}
	if loserNode.Status(loser).Present {
		t.Fatal("losing concurrent reservation installed a node grant")
	}
	if _, ok := f.coord.Ownership(loser); ok {
		t.Fatal("losing concurrent reservation left a client placeholder")
	}

	// Node-side exclusivity also rejects activating the same egress for a
	// second active client even if control-plane state were bypassed.
	_, err = f.control.Apply(ctx, "node-a", Command{
		ID: "node-egress-collision", Seq: 1, NodeID: "node-a", ClientID: 9305,
		Generation: 1, Op: OpActivate, TokenHash: CredentialHash("synthetic-9305"),
		Egress: egressA1.Addr(), LeaseUntil: f.clock.Now().Add(time.Hour).UnixNano(), RemainingQuota: -1,
	})
	requireCode(t, err, CodeEgressInUse)
	if f.nodeA.Status(9305).Present {
		t.Fatal("node activated a second client on an occupied active egress")
	}
}

func TestMigrationEgressReservationsOnFailureAndUnknownOutcome(t *testing.T) {
	t.Run("usage confirmation failure keeps both reservations", func(t *testing.T) {
		f := newFixture(t)
		egressA1 := newTestEgress(t, "egress-res-fail-a1")
		egressA2 := newTestEgress(t, "egress-res-fail-a2")
		const (
			alice      = ClientID(9401)
			bob        = ClientID(9402)
			tokenAlice = "synthetic-alice-token-res-fail"
			tokenBob   = "synthetic-bob-token-res-fail"
		)
		ctx := context.Background()
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), time.Hour, -1)
		requireNoError(t, err)
		f.confirmer.setFail(errors.New("simulated accounting unavailable"))
		err = f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
		if err == nil || !strings.Contains(err.Error(), "simulated accounting unavailable") {
			t.Fatalf("migration error = %v", err)
		}
		for _, addr := range []string{egressA1.Addr(), egressA2.Addr()} {
			if owner, ok := f.coord.EgressOwner(addr); !ok || owner != alice {
				t.Fatalf("egress %s owner=%d,%v, want Alice while pending", addr, owner, ok)
			}
		}
		_, err = f.coord.Assign(ctx, bob, "node-b", CredentialHash(tokenBob), egressA2.Addr(), time.Hour, -1)
		requireCode(t, err, CodeEgressInUse)
		_, err = f.coord.Assign(ctx, bob, "node-a", CredentialHash(tokenBob), egressA1.Addr(), time.Hour, -1)
		requireCode(t, err, CodeEgressInUse)

		f.confirmer.setFail(nil)
		requireNoError(t, f.coord.ResumeMigration(ctx, alice))
		if _, ok := f.coord.EgressOwner(egressA1.Addr()); ok {
			t.Fatal("old egress was not released after successful completion")
		}
		if owner, ok := f.coord.EgressOwner(egressA2.Addr()); !ok || owner != alice {
			t.Fatalf("target egress owner = %d,%v after completion", owner, ok)
		}
		_, err = f.coord.Assign(ctx, bob, "node-a", CredentialHash(tokenBob), egressA1.Addr(), time.Hour, -1)
		requireNoError(t, err)
	})

	t.Run("unknown activation keeps both reservations and reconciles", func(t *testing.T) {
		f := newFixture(t)
		egressA1 := newTestEgress(t, "egress-res-unknown-a1")
		egressA2 := newTestEgress(t, "egress-res-unknown-a2")
		const (
			alice      = ClientID(9411)
			bob        = ClientID(9412)
			tokenAlice = "synthetic-alice-token-res-unknown"
			tokenBob   = "synthetic-bob-token-res-unknown"
		)
		ctx := context.Background()
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), time.Hour, -1)
		requireNoError(t, err)
		f.transport.mu.Lock()
		f.transport.afterApply = func(_ context.Context, _ NodeID, cmd Command, ack Ack, err error) (Ack, error) {
			if err == nil && cmd.Op == OpActivate && cmd.ClientID == alice && cmd.NodeID == "node-b" {
				return Ack{}, context.DeadlineExceeded
			}
			return ack, err
		}
		f.transport.mu.Unlock()
		err = f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
		if err == nil {
			t.Fatal("migration should report unknown activation outcome")
		}
		own, _ := f.coord.Ownership(alice)
		if own.Owner != "node-a" || own.Generation != 1 || !own.MigrationInProgress {
			t.Fatalf("coordinator ownership after unknown ack: %+v", own)
		}
		if target := f.nodeB.Status(alice); !target.Present || target.Generation != 2 || target.Isolated {
			t.Fatalf("target actually applied activation but status=%+v", target)
		}
		for _, addr := range []string{egressA1.Addr(), egressA2.Addr()} {
			if owner, ok := f.coord.EgressOwner(addr); !ok || owner != alice {
				t.Fatalf("egress %s owner=%d,%v after unknown outcome", addr, owner, ok)
			}
		}
		_, err = f.coord.Assign(ctx, bob, "node-b", CredentialHash(tokenBob), egressA2.Addr(), time.Hour, -1)
		requireCode(t, err, CodeEgressInUse)

		actBefore := f.transport.countCommands(OpActivate, alice)
		requireNoError(t, f.coord.ResumeMigration(ctx, alice))
		own, _ = f.coord.Ownership(alice)
		if own.Owner != "node-b" || own.Generation != 2 || own.MigrationInProgress {
			t.Fatalf("ownership after unknown-ack resume: %+v", own)
		}
		if got := f.transport.countCommands(OpActivate, alice); got != actBefore {
			t.Fatalf("resume reissued activate after unknown ack: before=%d after=%d", actBefore, got)
		}
		if _, ok := f.coord.EgressOwner(egressA1.Addr()); ok {
			t.Fatal("old egress was not released after reconciliation")
		}
		if owner, ok := f.coord.EgressOwner(egressA2.Addr()); !ok || owner != alice {
			t.Fatalf("target egress owner = %d,%v after reconciliation", owner, ok)
		}
	})

	t.Run("definitive activation rejection keeps reservations until resolved", func(t *testing.T) {
		f := newFixture(t)
		egressA1 := newTestEgress(t, "egress-res-reject-a1")
		egressA2 := newTestEgress(t, "egress-res-reject-a2")
		const (
			alice      = ClientID(9421)
			bob        = ClientID(9422)
			tokenAlice = "synthetic-alice-token-res-reject"
			tokenBob   = "synthetic-bob-token-res-reject"
		)
		ctx := context.Background()
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), time.Hour, -1)
		requireNoError(t, err)
		var reject atomic.Bool
		reject.Store(true)
		f.transport.mu.Lock()
		f.transport.beforeApply = func(_ context.Context, _ NodeID, cmd Command) error {
			if reject.Load() && cmd.Op == OpActivate && cmd.ClientID == alice && cmd.NodeID == "node-b" {
				return &CommandError{Code: CodeUnauthorized, Message: "simulated target rejection"}
			}
			return nil
		}
		f.transport.mu.Unlock()
		err = f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
		requireCode(t, err, CodeUnauthorized)
		if f.nodeB.Status(alice).Present {
			t.Fatal("definitively rejected activation applied on target")
		}
		for _, addr := range []string{egressA1.Addr(), egressA2.Addr()} {
			if owner, ok := f.coord.EgressOwner(addr); !ok || owner != alice {
				t.Fatalf("egress %s owner=%d,%v after definitive failure", addr, owner, ok)
			}
		}
		_, err = f.coord.Assign(ctx, bob, "node-b", CredentialHash(tokenBob), egressA2.Addr(), time.Hour, -1)
		requireCode(t, err, CodeEgressInUse)

		reject.Store(false)
		requireNoError(t, f.coord.ResumeMigration(ctx, alice))
		own, _ := f.coord.Ownership(alice)
		if own.Owner != "node-b" || own.Generation != 2 {
			t.Fatalf("ownership after retry = %+v", own)
		}
		if _, ok := f.coord.EgressOwner(egressA1.Addr()); ok {
			t.Fatal("old egress was not released after retry success")
		}
		if owner, ok := f.coord.EgressOwner(egressA2.Addr()); !ok || owner != alice {
			t.Fatalf("target egress owner = %d,%v after retry", owner, ok)
		}
	})
}

func TestAssignEgressReservationFailureAndUnknownOutcome(t *testing.T) {
	t.Run("definitive node rejection releases only own egress", func(t *testing.T) {
		f := newFixture(t)
		egressA := newTestEgress(t, "egress-assign-fail-a")
		egressB := newTestEgress(t, "egress-assign-fail-b")
		const (
			alice      = ClientID(9451)
			bob        = ClientID(9452)
			carol      = ClientID(9453)
			tokenAlice = "synthetic-alice-token-assign-fail"
			tokenBob   = "synthetic-bob-token-assign-fail"
			tokenCarol = "synthetic-carol-token-assign-fail"
		)
		ctx := context.Background()
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA.Addr(), time.Hour, -1)
		requireNoError(t, err)
		f.transport.mu.Lock()
		f.transport.beforeApply = func(_ context.Context, _ NodeID, cmd Command) error {
			if cmd.Op == OpActivate && cmd.ClientID == bob {
				return &CommandError{Code: CodeUnauthorized, Message: "simulated node rejection"}
			}
			return nil
		}
		f.transport.mu.Unlock()
		_, err = f.coord.Assign(ctx, bob, "node-b", CredentialHash(tokenBob), egressB.Addr(), time.Hour, -1)
		requireCode(t, err, CodeUnauthorized)
		if f.nodeB.Status(bob).Present {
			t.Fatal("rejected assign installed a node grant")
		}
		if _, exists := f.coord.Ownership(bob); exists {
			t.Fatal("rejected assign left a client placeholder")
		}
		if _, ok := f.coord.EgressOwner(egressB.Addr()); ok {
			t.Fatal("definitively rejected assign leaked its own egress reservation")
		}
		if owner, ok := f.coord.EgressOwner(egressA.Addr()); !ok || owner != alice {
			t.Fatalf("rejected assign released another client's egress: %d,%v", owner, ok)
		}
		_, err = f.coord.Assign(ctx, carol, "node-b", CredentialHash(tokenCarol), egressB.Addr(), time.Hour, -1)
		requireNoError(t, err)
	})

	t.Run("unknown assign outcome keeps reservation and cannot be reclaimed", func(t *testing.T) {
		f := newFixture(t)
		egress := newTestEgress(t, "egress-assign-unknown")
		const (
			alice      = ClientID(9461)
			bob        = ClientID(9462)
			tokenAlice = "synthetic-alice-token-assign-unknown"
			tokenBob   = "synthetic-bob-token-assign-unknown"
		)
		ctx := context.Background()
		f.transport.setDown(true)
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egress.Addr(), time.Hour, -1)
		requireCode(t, err, CodeAssignUncertain)
		if owner, ok := f.coord.EgressOwner(egress.Addr()); !ok || owner != alice {
			t.Fatalf("unknown assign released egress reservation: %d,%v", owner, ok)
		}
		own, ok := f.coord.Ownership(alice)
		if !ok || own.Assigned {
			t.Fatalf("unknown assign placeholder state=%+v ok=%v", own, ok)
		}
		_, err = f.coord.Assign(ctx, bob, "node-a", CredentialHash(tokenBob), egress.Addr(), time.Hour, -1)
		requireCode(t, err, CodeEgressInUse)
		f.transport.setDown(false)
		if f.nodeA.Status(alice).Present || f.nodeA.Status(bob).Present {
			t.Fatal("unknown assign unexpectedly delivered a node grant")
		}
	})

	t.Run("lost assign ack reconciles from status without false release", func(t *testing.T) {
		f := newFixture(t)
		egress := newTestEgress(t, "egress-assign-lost-ack")
		const (
			alice      = ClientID(9471)
			bob        = ClientID(9472)
			tokenAlice = "synthetic-alice-token-assign-lost"
			tokenBob   = "synthetic-bob-token-assign-lost"
		)
		ctx := context.Background()
		f.transport.mu.Lock()
		f.transport.afterApply = func(_ context.Context, _ NodeID, cmd Command, ack Ack, err error) (Ack, error) {
			if err == nil && cmd.Op == OpActivate && cmd.ClientID == alice {
				return Ack{}, context.DeadlineExceeded
			}
			return ack, err
		}
		f.transport.mu.Unlock()
		ack, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egress.Addr(), time.Hour, -1)
		requireNoError(t, err)
		if ack.NodeID != "node-a" || ack.Generation != 1 {
			t.Fatalf("reconciled assign ack = %+v", ack)
		}
		own, ok := f.coord.Ownership(alice)
		if !ok || !own.Assigned || own.Owner != "node-a" {
			t.Fatalf("reconciled ownership = %+v ok=%v", own, ok)
		}
		if owner, ok := f.coord.EgressOwner(egress.Addr()); !ok || owner != alice {
			t.Fatalf("lost ack assign lost its egress reservation: %d,%v", owner, ok)
		}
		_, err = f.coord.Assign(ctx, bob, "node-a", CredentialHash(tokenBob), egress.Addr(), time.Hour, -1)
		requireCode(t, err, CodeEgressInUse)
	})
}

func TestProxyDoesNotFollowEgressRedirect(t *testing.T) {
	f := newFixture(t)
	var targetHits atomic.Int64
	var originHits atomic.Int64
	var originAuthSeen atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte("redirect-target-body"))
	}))
	t.Cleanup(target.Close)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		if r.Header.Get("Authorization") != "" {
			originAuthSeen.Store(true)
		}
		w.Header().Set("Location", target.URL+"/redirected?rid=should-not-follow")
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte("origin-redirect-body"))
	}))
	t.Cleanup(origin.Close)

	const (
		clientID = ClientID(9501)
		token    = "synthetic-redirect-token"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, clientID, "node-a", CredentialHash(token), strings.TrimPrefix(origin.URL, "http://"), time.Hour, -1)
	requireNoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "http://"+f.nodeA.EntryAddr()+"/redir?rid=start", nil)
	requireNoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := f.client.Do(req)
	requireNoError(t, err)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	requireNoError(t, err)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("proxy status = %d, want 302 (must not follow redirect)", resp.StatusCode)
	}
	if got, want := resp.Header.Get("Location"), target.URL+"/redirected?rid=should-not-follow"; got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
	if string(body) != "origin-redirect-body" {
		t.Fatalf("proxy body = %q, want origin redirect body", body)
	}
	if originHits.Load() != 1 || targetHits.Load() != 0 {
		t.Fatalf("redirect hit counts origin=%d target=%d, want 1/0", originHits.Load(), targetHits.Load())
	}
	if originAuthSeen.Load() {
		t.Fatal("client Authorization leaked to egress")
	}
}

func TestStableEntryKeepsClientAddressAcrossMigration(t *testing.T) {
	f := newFixture(t)
	egressA1 := newTestEgress(t, "egress-stable-a1")
	egressA2 := newTestEgress(t, "egress-stable-a2")
	egressB2 := newTestEgress(t, "egress-stable-b2")
	stable := NewStableEntry(f.coord)
	if err := stable.Start(); err != nil {
		t.Fatalf("start stable entry: %v", err)
	}
	t.Cleanup(func() { _ = stable.Close() })
	const (
		alice      = ClientID(9601)
		bob        = ClientID(9602)
		tokenAlice = "synthetic-alice-token-stable"
		tokenBob   = "synthetic-bob-token-stable"
	)
	requireNoError(t, stable.RegisterCredential(tokenAlice, alice))
	requireNoError(t, stable.RegisterCredential(tokenBob, bob))
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), egressA1.Addr(), time.Hour, -1)
	requireNoError(t, err)
	_, err = f.coord.Assign(ctx, bob, "node-b", CredentialHash(tokenBob), egressB2.Addr(), time.Hour, -1)
	requireNoError(t, err)

	stableAddr := stable.Addr()
	requireEntryMarker(t, f.request(stableAddr, tokenAlice, "/s?rid=before"), "egress-stable-a1", "rid=before")
	requireEntryMarker(t, f.request(stableAddr, tokenBob, "/s?rid=bob"), "egress-stable-b2", "rid=bob")
	requireEntryDenied(t, f.request(stableAddr, "unknown-stable-token", "/s"), http.StatusUnauthorized, CodeUnknownClient)

	// A pending migration fails closed at the same stable client address: old
	// owner rejects as isolated and target is not active yet.
	f.confirmer.setFail(errors.New("simulated accounting unavailable for stable entry"))
	err = f.coord.Migrate(ctx, alice, "node-b", egressA2.Addr(), time.Minute, -1)
	if err == nil {
		t.Fatal("migration should remain blocked on settlement failure")
	}
	requireEntryDenied(t, f.request(stableAddr, tokenAlice, "/s?rid=pending"), http.StatusForbidden, CodeClientIsolated)
	if egressA2.Hits() != 0 {
		t.Fatalf("target egress reached during pending stable request: %d", egressA2.Hits())
	}

	f.confirmer.setFail(nil)
	requireNoError(t, f.coord.ResumeMigration(ctx, alice))
	requireEntryMarker(t, f.request(stableAddr, tokenAlice, "/s?rid=after"), "egress-stable-a2", "rid=after")
	requireEntryMarker(t, f.request(stableAddr, tokenBob, "/s?rid=after-bob"), "egress-stable-b2", "rid=after-bob")
	if stable.Addr() != stableAddr {
		t.Fatalf("stable client address changed: %q -> %q", stableAddr, stable.Addr())
	}
	requireEntryDenied(t, f.request(stableAddr, tokenBob+"-wrong", "/s"), http.StatusUnauthorized, CodeUnknownClient)
	if egressA1.Hits() != 1 || egressA2.Hits() != 1 || egressB2.Hits() != 2 {
		t.Fatalf("unexpected stable egress hits: A1=%d A2=%d B2=%d", egressA1.Hits(), egressA2.Hits(), egressB2.Hits())
	}
}
