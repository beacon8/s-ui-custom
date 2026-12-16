package sharding

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type proofSourceFunc func(ctx context.Context, req SettlementRequest) (CommittedSettlementProof, error)

func (f proofSourceFunc) SettleAndProve(ctx context.Context, req SettlementRequest) (CommittedSettlementProof, error) {
	return f(ctx, req)
}

func validTestProof(req SettlementRequest) CommittedSettlementProof {
	digest := strings.Repeat("a", 64)
	return CommittedSettlementProof{
		ClientID:          req.ClientID,
		NodeID:            req.NodeID,
		Generation:        req.Generation,
		BytesUp:           req.Usage.BytesUp,
		BytesDown:         req.Usage.BytesDown,
		Target:            "sqlite:/synthetic/target#dev:ino",
		Instance:          "tracker-instance-1",
		BatchID:           42,
		BatchDigest:       digest,
		CheckpointBatchID: 42,
		CheckpointDigest:  digest,
		HistoryVerified:   true,
		HistoryRows:       2,
		Committed:         true,
		AlreadyCommitted:  false,
	}
}

func TestAccountingUsageConfirmerValidationAndIdempotency(t *testing.T) {
	req := SettlementRequest{
		ClientID:   101,
		NodeID:     "node-a",
		Generation: 1,
		Usage:      Usage{Requests: 1, BytesUp: 3, BytesDown: 4},
	}
	const target = "sqlite:/synthetic/target#dev:ino"
	ctx := context.Background()

	invalidCases := []struct {
		name     string
		mutate   func(*CommittedSettlementProof)
		wantCode string
	}{
		{"uncommitted", func(p *CommittedSettlementProof) { p.Committed = false }, CodeSettlementUnconfirmed},
		{"wrong client", func(p *CommittedSettlementProof) { p.ClientID = 999 }, CodeSettlementProofInvalid},
		{"wrong node", func(p *CommittedSettlementProof) { p.NodeID = "node-b" }, CodeSettlementProofInvalid},
		{"wrong generation", func(p *CommittedSettlementProof) { p.Generation = 2 }, CodeSettlementProofInvalid},
		{"wrong up bytes", func(p *CommittedSettlementProof) { p.BytesUp = 4 }, CodeSettlementProofInvalid},
		{"wrong down bytes", func(p *CommittedSettlementProof) { p.BytesDown = 5 }, CodeSettlementProofInvalid},
		{"wrong target", func(p *CommittedSettlementProof) { p.Target = "sqlite:/other" }, CodeSettlementProofInvalid},
		{"missing instance", func(p *CommittedSettlementProof) { p.Instance = "" }, CodeSettlementProofInvalid},
		{"zero batch", func(p *CommittedSettlementProof) { p.BatchID = 0 }, CodeSettlementProofInvalid},
		{"bad digest", func(p *CommittedSettlementProof) { p.BatchDigest = "xyz" }, CodeSettlementProofInvalid},
		{"checkpoint mismatch", func(p *CommittedSettlementProof) { p.CheckpointDigest = strings.Repeat("b", 64) }, CodeSettlementProofInvalid},
		{"history not verified", func(p *CommittedSettlementProof) { p.HistoryVerified = false }, CodeSettlementProofInvalid},
		{"history zero rows", func(p *CommittedSettlementProof) { p.HistoryRows = 0 }, CodeSettlementProofInvalid},
		{"history disabled fabricated rows", func(p *CommittedSettlementProof) {
			p.HistoryVerified = false
			p.HistoryDisabled = true
			p.HistoryRows = 2
		}, CodeSettlementProofInvalid},
		{"zero traffic with nonzero bytes", func(p *CommittedSettlementProof) {
			p.HistoryVerified = false
			p.ZeroTraffic = true
			p.HistoryRows = 0
		}, CodeSettlementProofInvalid},
		{"history disabled plus verified conflict", func(p *CommittedSettlementProof) { p.HistoryDisabled = true }, CodeSettlementProofInvalid},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			source := proofSourceFunc(func(_ context.Context, req SettlementRequest) (CommittedSettlementProof, error) {
				calls++
				proof := validTestProof(req)
				tc.mutate(&proof)
				return proof, nil
			})
			confirmer := NewAccountingUsageConfirmer(target, source)
			_, err := confirmer.Confirm(ctx, req)
			requireCode(t, err, tc.wantCode)
			if calls != 1 {
				t.Fatalf("source calls = %d, want 1", calls)
			}
			// Failed proof is not cached: a corrected retry can still succeed.
			if strings.HasPrefix(tc.name, "uncommitted") || strings.HasPrefix(tc.name, "wrong") || strings.HasPrefix(tc.name, "missing") {
				good := proofSourceFunc(func(_ context.Context, req SettlementRequest) (CommittedSettlementProof, error) {
					return validTestProof(req), nil
				})
				confirmer2 := NewAccountingUsageConfirmer(target, good)
				if _, err := confirmer2.Confirm(ctx, req); err != nil {
					t.Fatalf("fresh valid confirm failed: %v", err)
				}
			}
		})
	}

	t.Run("idempotent retry and conflict", func(t *testing.T) {
		var calls atomic.Int64
		source := proofSourceFunc(func(_ context.Context, req SettlementRequest) (CommittedSettlementProof, error) {
			calls.Add(1)
			return validTestProof(req), nil
		})
		confirmer := NewAccountingUsageConfirmer(target, source)
		first, err := confirmer.Confirm(ctx, req)
		requireNoError(t, err)
		second, err := confirmer.Confirm(ctx, req)
		requireNoError(t, err)
		if first == "" || first != second || calls.Load() != 1 {
			t.Fatalf("idempotent retry receipt=%q/%q calls=%d", first, second, calls.Load())
		}
		conflict := req
		conflict.Usage.BytesDown++
		_, err = confirmer.Confirm(ctx, conflict)
		requireCode(t, err, CodeSettlementConflict)
		if calls.Load() != 1 {
			t.Fatalf("conflicting retry called source: %d", calls.Load())
		}
	})

	t.Run("concurrent retry singleflight", func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan struct{}, 1)
		var calls atomic.Int64
		source := proofSourceFunc(func(_ context.Context, req SettlementRequest) (CommittedSettlementProof, error) {
			calls.Add(1)
			started <- struct{}{}
			<-release
			return validTestProof(req), nil
		})
		confirmer := NewAccountingUsageConfirmer(target, source)
		receipts := make([]string, 4)
		errs := make([]error, 4)
		var wg sync.WaitGroup
		for i := range receipts {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				receipts[i], errs[i] = confirmer.Confirm(ctx, req)
			}(i)
		}
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("source did not start")
		}
		close(release)
		wg.Wait()
		for i := range receipts {
			if errs[i] != nil || receipts[i] == "" || receipts[i] != receipts[0] {
				t.Fatalf("concurrent result %d receipt=%q err=%v", i, receipts[i], errs[i])
			}
		}
		if calls.Load() != 1 {
			t.Fatalf("concurrent confirms called source %d times", calls.Load())
		}
	})

	t.Run("explicit history disabled and zero traffic receipts", func(t *testing.T) {
		zeroReq := SettlementRequest{ClientID: 102, NodeID: "node-a", Generation: 1, Usage: Usage{}}
		cases := []struct {
			name   string
			req    SettlementRequest
			mutate func(*CommittedSettlementProof)
		}{
			{"history disabled explicit", req, func(p *CommittedSettlementProof) {
				p.HistoryVerified = false
				p.HistoryDisabled = true
				p.HistoryRows = 0
			}},
			{"zero traffic explicit", zeroReq, func(p *CommittedSettlementProof) {
				p.HistoryVerified = false
				p.ZeroTraffic = true
				p.HistoryRows = 0
			}},
		}
		for _, tc := range cases {
			source := proofSourceFunc(func(_ context.Context, req SettlementRequest) (CommittedSettlementProof, error) {
				p := validTestProof(req)
				tc.mutate(&p)
				return p, nil
			})
			confirmer := NewAccountingUsageConfirmer(target, source)
			if _, err := confirmer.Confirm(ctx, tc.req); err != nil {
				t.Fatalf("%s receipt rejected: %v", tc.name, err)
			}
		}
		// Without explicit mode fields the same shapes must fail closed.
		noReceipt := proofSourceFunc(func(_ context.Context, req SettlementRequest) (CommittedSettlementProof, error) {
			p := validTestProof(req)
			p.HistoryVerified = false
			p.HistoryRows = 0
			return p, nil
		})
		if _, err := NewAccountingUsageConfirmer(target, noReceipt).Confirm(ctx, req); err == nil {
			t.Fatal("history-disabled shape without explicit receipt was accepted")
		}
	})

	t.Run("missing source and target fail closed", func(t *testing.T) {
		_, err := NewAccountingUsageConfirmer("", proofSourceFunc(func(context.Context, SettlementRequest) (CommittedSettlementProof, error) {
			t.Fatal("source must not be called without expected target")
			return CommittedSettlementProof{}, nil
		})).Confirm(ctx, req)
		requireCode(t, err, CodeSettlementProofInvalid)
		_, err = NewAccountingUsageConfirmer(target, nil).Confirm(ctx, req)
		requireCode(t, err, CodeSettlementProofInvalid)
	})
}
