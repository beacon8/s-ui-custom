package sharding

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fixedEgress struct {
	addr string
	body string
	hits atomic.Int64
}

func newFixedEgress(t *testing.T, body string) *fixedEgress {
	t.Helper()
	e := &fixedEgress{body: body}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(e.body))
	}))
	t.Cleanup(srv.Close)
	e.addr = strings.TrimPrefix(srv.URL, "http://")
	return e
}

type rawEntryReply struct {
	status  int
	body    string
	errCode string
}

func (f *shardFixture) rawRequest(entryAddr, token, method, path, body string) rawEntryReply {
	f.t.Helper()
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://"+entryAddr+path, bodyReader)
	if err != nil {
		f.t.Fatalf("build raw request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		f.t.Fatalf("raw request %s: %v", path, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatalf("read raw response: %v", err)
	}
	reply := rawEntryReply{status: resp.StatusCode, body: string(respBody)}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var ee entryError
		if json.Unmarshal(respBody, &ee) == nil {
			reply.errCode = ee.Error
		}
	}
	return reply
}

func TestEffectiveMigrationQuotaTable(t *testing.T) {
	cases := []struct {
		oldRemaining, targetCap, want int64
		wantErr                       bool
	}{
		{0, -1, 0, false},
		{-1, 0, 0, false},
		{0, 0, 0, false},
		{-1, -1, -1, false},
		{-1, 50, 50, false},
		{80, -1, 80, false},
		{80, 100, 80, false},
		{100, 80, 80, false},
		{80, 80, 80, false},
		{1, 0, 0, false},
		{-2, 10, 0, true},
		{10, -2, 0, true},
	}
	for _, tc := range cases {
		got, err := effectiveMigrationQuota(tc.oldRemaining, tc.targetCap)
		if (err != nil) != tc.wantErr {
			t.Fatalf("effectiveMigrationQuota(%d,%d) err=%v wantErr=%v", tc.oldRemaining, tc.targetCap, err, tc.wantErr)
		}
		if !tc.wantErr && got != tc.want {
			t.Fatalf("effectiveMigrationQuota(%d,%d) = %d, want %d", tc.oldRemaining, tc.targetCap, got, tc.want)
		}
	}
}

func TestMigrationQuotaUsesFinalDrainedRemaining(t *testing.T) {
	f := newFixture(t)
	release := make(chan struct{})
	firstSent := make(chan struct{}, 1)
	var oldEgressHits atomic.Int64
	oldServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oldEgressHits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		if r.URL.Path == "/slow" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("12345"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			firstSent <- struct{}{}
			<-release
			_, _ = w.Write([]byte("67890"))
			return
		}
		_, _ = w.Write([]byte("0123456789"))
	}))
	t.Cleanup(oldServer.Close)
	oldAddr := strings.TrimPrefix(oldServer.URL, "http://")
	targetEgress := newFixedEgress(t, "abcdefghij")

	const (
		alice      = ClientID(9801)
		tokenAlice = "synthetic-alice-token-quota-drain"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), oldAddr, time.Hour, 100)
	requireNoError(t, err)
	first := f.rawRequest(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/first", "")
	if first.status != http.StatusOK || len(first.body) != 10 {
		t.Fatalf("first request status=%d body=%q", first.status, first.body)
	}
	if got := f.nodeA.Status(alice).RemainingQuota; got != 90 {
		t.Fatalf("remaining after first request = %d, want 90", got)
	}

	type result struct {
		status int
		body   string
		err    error
	}
	resultCh := make(chan result, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, "http://"+f.nodeA.EntryAddr()+"/slow", nil)
		req.Header.Set("Authorization", "Bearer "+tokenAlice)
		resp, err := f.client.Do(req)
		if err != nil {
			resultCh <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		resultCh <- result{status: resp.StatusCode, body: string(b), err: err}
	}()
	select {
	case <-firstSent:
	case <-time.After(3 * time.Second):
		t.Fatal("slow egress never flushed")
	}
	err = f.coord.Migrate(ctx, alice, "node-b", targetEgress.addr, time.Minute, 1000)
	requireCode(t, err, CodeOldDraining)
	if got := f.confirmer.requests(); len(got) != 0 {
		t.Fatalf("confirmed while draining: %+v", got)
	}
	close(release)
	select {
	case got := <-resultCh:
		requireNoError(t, got.err)
		if got.status != 200 || got.body != "1234567890" {
			t.Fatalf("slow request status=%d body=%q", got.status, got.body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("slow request did not finish")
	}
	st := waitNodeStatus(t, f.nodeA, alice, func(st NodeStatus) bool { return st.Settled })
	if st.Usage.BytesDown != 20 || st.Usage.Requests != 2 || st.RemainingQuota != 80 {
		t.Fatalf("old final snapshot = usage %+v remaining %d", st.Usage, st.RemainingQuota)
	}
	// The frozen old snapshot must stay immutable under a fresh isolate retry.
	probe, err := f.control.Apply(ctx, "node-a", Command{
		ID: "freeze-probe", Seq: 50, NodeID: "node-a", ClientID: alice,
		Generation: 1, Op: OpIsolate,
	})
	requireNoError(t, err)
	if !probe.Isolated || !probe.Settled || probe.Usage != st.Usage || probe.RemainingQuota != 80 {
		t.Fatalf("frozen isolate retry changed snapshot: %+v", probe)
	}
	if after := f.nodeA.Status(alice); after.Usage != st.Usage || after.RemainingQuota != 80 {
		t.Fatalf("frozen status changed: %+v", after)
	}

	requireNoError(t, f.coord.ResumeMigration(ctx, alice))
	confirms := f.confirmer.requests()
	if len(confirms) != 1 || confirms[0].Usage != st.Usage {
		t.Fatalf("settlement request = %+v, want usage %+v", confirms, st.Usage)
	}
	target := f.nodeB.Status(alice)
	if !target.Present || target.Generation != 2 || target.RemainingQuota != 80 {
		t.Fatalf("target after migration = %+v, want remaining 80 (min(final 80, cap 1000))", target)
	}
	_, entry, err := f.coord.Entry(alice)
	requireNoError(t, err)
	served := f.rawRequest(entry, tokenAlice, http.MethodGet, "/target", "")
	if served.status != http.StatusOK || served.body != "abcdefghij" {
		t.Fatalf("target request status=%d body=%q", served.status, served.body)
	}
	if got := f.nodeB.Status(alice).RemainingQuota; got != 70 {
		t.Fatalf("target remaining after response = %d, want 70", got)
	}
	if oldEgressHits.Load() != 2 || targetEgress.hits.Load() != 1 {
		t.Fatalf("egress hits old=%d target=%d, want 2/1", oldEgressHits.Load(), targetEgress.hits.Load())
	}

	// Replaying the captured migration activation command is rejected and
	// cannot reset the consumed quota on the target.
	var targetActivate Command
	for _, cmd := range f.transport.commandList() {
		if cmd.ClientID == alice && cmd.Op == OpActivate && cmd.NodeID == "node-b" && cmd.Generation == 2 {
			targetActivate = cmd
		}
	}
	if targetActivate.ID == "" {
		t.Fatal("missing captured target activation command")
	}
	_, err = f.control.Apply(ctx, "node-b", targetActivate)
	requireCode(t, err, CodeReplay)
	afterReplay := f.nodeB.Status(alice)
	if afterReplay.Generation != 2 || afterReplay.RemainingQuota != 70 {
		t.Fatalf("replayed activation changed target: %+v", afterReplay)
	}
	requireCode(t, f.coord.ResumeMigration(ctx, alice), CodeNoMigration)
	requireCode(t, f.coord.Migrate(ctx, alice, "node-b", targetEgress.addr, time.Minute, -1), CodeAlreadyOwner)
}

func TestMigrationQuotaTargetCapStrictAndZeroNeverUnlimited(t *testing.T) {
	ctx := context.Background()

	t.Run("target cap stricter than final remaining", func(t *testing.T) {
		f := newFixture(t)
		oldEgress := newFixedEgress(t, "0123456789")
		targetEgress := newFixedEgress(t, "abcdefghij")
		const (
			alice      = ClientID(9811)
			tokenAlice = "synthetic-alice-token-cap"
		)
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), oldEgress.addr, time.Hour, 100)
		requireNoError(t, err)
		if got := f.rawRequest(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/one", ""); got.status != 200 {
			t.Fatalf("old request status=%d", got.status)
		}
		requireNoError(t, f.coord.Migrate(ctx, alice, "node-b", targetEgress.addr, time.Minute, 20))
		if got := f.nodeB.Status(alice).RemainingQuota; got != 20 {
			t.Fatalf("target remaining = %d, want cap 20", got)
		}
		for i := 0; i < 2; i++ {
			if got := f.rawRequest(f.nodeB.EntryAddr(), tokenAlice, http.MethodGet, "/two", ""); got.status != 200 || got.body != "abcdefghij" {
				t.Fatalf("target request %d status=%d body=%q", i, got.status, got.body)
			}
		}
		if got := f.nodeB.Status(alice).RemainingQuota; got != 0 {
			t.Fatalf("target remaining after cap exhausted = %d, want 0", got)
		}
		denied := f.rawRequest(f.nodeB.EntryAddr(), tokenAlice, http.MethodGet, "/over", "")
		if denied.status != http.StatusTooManyRequests || denied.errCode != "quota_exhausted" {
			t.Fatalf("over-cap request status=%d code=%q", denied.status, denied.errCode)
		}
		if targetEgress.hits.Load() != 2 || oldEgress.hits.Load() != 1 {
			t.Fatalf("over-cap request reached egress: old=%d target=%d", oldEgress.hits.Load(), targetEgress.hits.Load())
		}
	})

	t.Run("spent zero old cannot become unlimited with cap -1", func(t *testing.T) {
		f := newFixture(t)
		oldEgress := newFixedEgress(t, "0123456789")
		targetEgress := newFixedEgress(t, "abcdefghij")
		const (
			bob      = ClientID(9812)
			tokenBob = "synthetic-bob-token-zero"
		)
		_, err := f.coord.Assign(ctx, bob, "node-a", CredentialHash(tokenBob), oldEgress.addr, time.Hour, 10)
		requireNoError(t, err)
		if got := f.rawRequest(f.nodeA.EntryAddr(), tokenBob, http.MethodGet, "/spend", ""); got.status != 200 {
			t.Fatalf("old request status=%d", got.status)
		}
		if got := f.nodeA.Status(bob).RemainingQuota; got != 0 {
			t.Fatalf("old remaining = %d, want 0", got)
		}
		requireNoError(t, f.coord.Migrate(ctx, bob, "node-b", targetEgress.addr, time.Minute, -1))
		if got := f.nodeB.Status(bob).RemainingQuota; got != 0 {
			t.Fatalf("target remaining = %d, want 0 (not unlimited)", got)
		}
		denied := f.rawRequest(f.nodeB.EntryAddr(), tokenBob, http.MethodGet, "/must-deny", "")
		if denied.status != http.StatusTooManyRequests || denied.errCode != "quota_exhausted" {
			t.Fatalf("zero-quota target request status=%d code=%q", denied.status, denied.errCode)
		}
		if targetEgress.hits.Load() != 0 {
			t.Fatalf("zero-quota target hit egress %d", targetEgress.hits.Load())
		}
	})

	t.Run("unlimited old with target cap zero becomes zero", func(t *testing.T) {
		f := newFixture(t)
		oldEgress := newFixedEgress(t, "0123456789")
		targetEgress := newFixedEgress(t, "abcdefghij")
		const (
			carol      = ClientID(9813)
			tokenCarol = "synthetic-carol-token-unlimited"
		)
		_, err := f.coord.Assign(ctx, carol, "node-a", CredentialHash(tokenCarol), oldEgress.addr, time.Hour, -1)
		requireNoError(t, err)
		requireNoError(t, f.coord.Migrate(ctx, carol, "node-b", targetEgress.addr, time.Minute, 0))
		if got := f.nodeB.Status(carol).RemainingQuota; got != 0 {
			t.Fatalf("target remaining = %d, want 0", got)
		}
		denied := f.rawRequest(f.nodeB.EntryAddr(), tokenCarol, http.MethodGet, "/deny", "")
		if denied.status != http.StatusTooManyRequests || denied.errCode != "quota_exhausted" {
			t.Fatalf("zero cap target request status=%d code=%q", denied.status, denied.errCode)
		}
		if targetEgress.hits.Load() != 0 {
			t.Fatalf("zero-cap target hit egress %d", targetEgress.hits.Load())
		}
	})
}

func TestBrokenAckStatusValidationBlocksSwitch(t *testing.T) {
	ctx := context.Background()
	const (
		alice      = ClientID(9821)
		tokenAlice = "synthetic-alice-token-tamper"
	)

	ackCases := []struct {
		name   string
		tamper func(ack Ack) Ack
	}{
		{"wrong client", func(ack Ack) Ack { ack.ClientID = 9999; return ack }},
		{"wrong node", func(ack Ack) Ack { ack.NodeID = "node-b"; return ack }},
		{"wrong generation", func(ack Ack) Ack { ack.Generation = 2; return ack }},
		{"wrong command id", func(ack Ack) Ack { ack.CommandID = "other"; return ack }},
		{"wrong seq", func(ack Ack) Ack { ack.Seq++; return ack }},
		{"wrong op", func(ack Ack) Ack { ack.Op = OpActivate; return ack }},
		{"settled with ambiguity", func(ack Ack) Ack { ack.Settled = true; ack.Ambiguous = "bad"; return ack }},
		{"invalid remaining quota", func(ack Ack) Ack { ack.RemainingQuota = -2; return ack }},
		{"inflated remaining quota", func(ack Ack) Ack { ack.RemainingQuota = 99; return ack }},
		{"unlimited remaining quota", func(ack Ack) Ack { ack.RemainingQuota = -1; return ack }},
		{"settled with inflight", func(ack Ack) Ack { ack.Settled = true; ack.Inflight = 1; return ack }},
	}
	for _, tc := range ackCases {
		t.Run("ack_"+tc.name, func(t *testing.T) {
			f := newFixture(t)
			oldEgress := newFixedEgress(t, "0123456789")
			targetEgress := newFixedEgress(t, "abcdefghij")
			_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), oldEgress.addr, time.Hour, 100)
			requireNoError(t, err)
			if got := f.rawRequest(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/pre", ""); got.status != 200 {
				t.Fatalf("pre request status=%d", got.status)
			}
			f.transport.mu.Lock()
			f.transport.afterApply = func(_ context.Context, _ NodeID, cmd Command, ack Ack, err error) (Ack, error) {
				if err == nil && cmd.Op == OpIsolate && cmd.ClientID == alice {
					ack = tc.tamper(ack)
				}
				return ack, err
			}
			f.transport.mu.Unlock()
			err = f.coord.Migrate(ctx, alice, "node-b", targetEgress.addr, time.Minute, -1)
			requireCode(t, err, CodeInvalidSnapshot)
			if f.nodeB.Status(alice).Present || len(f.confirmer.requests()) != 0 {
				t.Fatalf("tampered isolate ack confirmed/activated: target=%+v confirms=%d", f.nodeB.Status(alice), len(f.confirmer.requests()))
			}
			own, _ := f.coord.Ownership(alice)
			if own.Owner != "node-a" || own.MigrationInProgress == false {
				t.Fatalf("ownership changed on tampered ack: %+v", own)
			}
		})
	}

	statusCases := []struct {
		name   string
		code   string
		tamper func(status NodeStatus) NodeStatus
	}{
		{"wrong client", CodeInvalidSnapshot, func(st NodeStatus) NodeStatus { st.ClientID = 9999; return st }},
		{"wrong node", CodeInvalidSnapshot, func(st NodeStatus) NodeStatus { st.NodeID = "node-b"; return st }},
		{"wrong generation", CodeOwnershipConflict, func(st NodeStatus) NodeStatus { st.Generation = 2; return st }},
		{"invalid remaining quota", CodeInvalidSnapshot, func(st NodeStatus) NodeStatus { st.RemainingQuota = -2; return st }},
		{"settled without isolation", CodeInvalidSnapshot, func(st NodeStatus) NodeStatus { st.Settled = true; return st }},
		{"draining without isolation", CodeInvalidSnapshot, func(st NodeStatus) NodeStatus { st.Draining = true; return st }},
		{"negative usage", CodeInvalidSnapshot, func(st NodeStatus) NodeStatus { st.Usage.BytesDown = -1; return st }},
	}
	for _, tc := range statusCases {
		t.Run("status_"+tc.name, func(t *testing.T) {
			f := newFixture(t)
			oldEgress := newFixedEgress(t, "0123456789")
			targetEgress := newFixedEgress(t, "abcdefghij")
			_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), oldEgress.addr, time.Hour, 100)
			requireNoError(t, err)
			f.transport.mu.Lock()
			f.transport.afterStatus = func(_ context.Context, node NodeID, client ClientID, status NodeStatus, err error) (NodeStatus, error) {
				if err == nil && node == "node-a" && client == alice {
					status = tc.tamper(status)
				}
				return status, err
			}
			f.transport.mu.Unlock()
			err = f.coord.Migrate(ctx, alice, "node-b", targetEgress.addr, time.Minute, -1)
			requireCode(t, err, tc.code)
			if f.nodeB.Status(alice).Present || len(f.confirmer.requests()) != 0 {
				t.Fatalf("tampered status confirmed/activated: target=%+v confirms=%d", f.nodeB.Status(alice), len(f.confirmer.requests()))
			}
			if f.nodeA.Status(alice).Isolated {
				t.Fatal("tampered pre-isolate status still caused isolation command")
			}
		})
	}

	t.Run("tampered target activation ack does not become owner until status reconciles", func(t *testing.T) {
		f := newFixture(t)
		oldEgress := newFixedEgress(t, "0123456789")
		targetEgress := newFixedEgress(t, "abcdefghij")
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), oldEgress.addr, time.Hour, -1)
		requireNoError(t, err)
		var tamper atomic.Bool
		tamper.Store(true)
		f.transport.mu.Lock()
		f.transport.afterApply = func(_ context.Context, _ NodeID, cmd Command, ack Ack, err error) (Ack, error) {
			if err == nil && tamper.Load() && cmd.Op == OpActivate && cmd.NodeID == "node-b" && cmd.ClientID == alice {
				ack.ClientID = 9999
			}
			return ack, err
		}
		f.transport.mu.Unlock()
		err = f.coord.Migrate(ctx, alice, "node-b", targetEgress.addr, time.Minute, -1)
		requireCode(t, err, CodeInvalidSnapshot)
		own, _ := f.coord.Ownership(alice)
		if own.Owner != "node-a" || !own.MigrationInProgress {
			t.Fatalf("tampered target ack changed ownership: %+v", own)
		}
		if got := len(f.confirmer.requests()); got != 1 {
			t.Fatalf("expected one prior confirmation, got %d", got)
		}
		// Entry still resolves to old isolated node; no traffic reaches target.
		if _, entry, err := f.coord.Entry(alice); err != nil || entry != f.nodeA.EntryAddr() {
			t.Fatalf("entry after tampered target ack = %q err=%v", entry, err)
		}
		denied := f.rawRequest(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/while-uncertain", "")
		if denied.status != http.StatusForbidden || denied.errCode != CodeClientIsolated {
			t.Fatalf("entry during uncertain target ack status=%d code=%q", denied.status, denied.errCode)
		}
		if targetEgress.hits.Load() != 0 {
			t.Fatalf("target egress hit while ownership uncertain: %d", targetEgress.hits.Load())
		}
		tamper.Store(false)
		requireNoError(t, f.coord.ResumeMigration(ctx, alice))
		own, _ = f.coord.Ownership(alice)
		if own.Owner != "node-b" || own.Generation != 2 || own.MigrationInProgress {
			t.Fatalf("resume after target ack reconcile = %+v", own)
		}
		if got := len(f.confirmer.requests()); got != 1 {
			t.Fatalf("resume re-confirmed usage: %d", got)
		}
		served := f.rawRequest(f.nodeB.EntryAddr(), tokenAlice, http.MethodGet, "/after-reconcile", "")
		if served.status != 200 || served.body != "abcdefghij" {
			t.Fatalf("target request after reconcile status=%d body=%q", served.status, served.body)
		}
	})
}

func TestSettledStatusQuotaTamperBlocksResume(t *testing.T) {
	ctx := context.Background()
	const (
		alice      = ClientID(9831)
		tokenAlice = "synthetic-alice-token-status-quota"
	)
	for _, tc := range []struct {
		name  string
		quota int64
	}{
		{"inflated", 99},
		{"unlimited", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			oldEgress := newFixedEgress(t, "0123456789")
			targetEgress := newFixedEgress(t, "abcdefghij")
			_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), oldEgress.addr, time.Hour, 100)
			requireNoError(t, err)
			if got := f.rawRequest(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/pre", ""); got.status != 200 {
				t.Fatalf("pre request status=%d", got.status)
			}
			// Lose the isolate ACK after the node applied it, so Resume must
			// reconcile the settled snapshot from signed Status.
			f.transport.mu.Lock()
			f.transport.afterApply = func(_ context.Context, _ NodeID, cmd Command, ack Ack, err error) (Ack, error) {
				if err == nil && cmd.Op == OpIsolate && cmd.ClientID == alice {
					return Ack{}, context.DeadlineExceeded
				}
				return ack, err
			}
			f.transport.mu.Unlock()
			if err := f.coord.Migrate(ctx, alice, "node-b", targetEgress.addr, time.Minute, 1000); err == nil {
				t.Fatal("migration should report lost isolate ack")
			}
			if st := f.nodeA.Status(alice); !st.Isolated || !st.Settled || st.RemainingQuota != 90 {
				t.Fatalf("old node settled state = %+v", st)
			}
			var tamper atomic.Bool
			tamper.Store(true)
			f.transport.mu.Lock()
			f.transport.afterStatus = func(_ context.Context, node NodeID, client ClientID, status NodeStatus, err error) (NodeStatus, error) {
				if err == nil && node == "node-a" && client == alice && status.Isolated && status.Settled && tamper.Load() {
					status.RemainingQuota = tc.quota
				}
				return status, err
			}
			f.transport.mu.Unlock()
			err = f.coord.ResumeMigration(ctx, alice)
			requireCode(t, err, CodeInvalidSnapshot)
			if f.nodeB.Status(alice).Present || len(f.confirmer.requests()) != 0 {
				t.Fatalf("tampered settled status activated target: target=%+v confirms=%d", f.nodeB.Status(alice), len(f.confirmer.requests()))
			}
			tamper.Store(false)
			requireNoError(t, f.coord.ResumeMigration(ctx, alice))
			if len(f.confirmer.requests()) != 1 {
				t.Fatalf("confirms after tamper cleared = %d, want 1", len(f.confirmer.requests()))
			}
			if got := f.nodeB.Status(alice).RemainingQuota; got != 90 {
				t.Fatalf("target remaining = %d, want 90", got)
			}
		})
	}
}
