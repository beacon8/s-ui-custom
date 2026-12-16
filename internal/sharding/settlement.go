package sharding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
)

// CommittedSettlementProof is the central accounting evidence required before
// the coordinator may activate the next generation. Existing 06 accounting can
// prove ClientID, byte deltas, database Target, committed Instance/BatchID/
// BatchDigest, checkpoint and history. NodeID/Generation are not stored by
// TrafficBatch/traffic_checkpoints, so the proof source must obtain them from a
// durable shard-generation binding (never infer them from a display name or a
// tracker-generated instance string).
type CommittedSettlementProof struct {
	ClientID   ClientID
	NodeID     NodeID
	Generation uint64

	BytesUp   int64
	BytesDown int64

	Target      string
	Instance    string
	BatchID     uint64
	BatchDigest string

	CheckpointBatchID uint64
	CheckpointDigest  string
	HistoryVerified   bool
	HistoryDisabled   bool
	ZeroTraffic       bool
	HistoryRows       int

	Committed        bool
	AlreadyCommitted bool
}

// SettlementProofSource settles or verifies the durable accounting batch for
// one migration generation. It must be idempotent: a retry after a lost ACK
// returns the same committed batch (AlreadyCommitted=true) without charging
// the client twice, and an uncommitted/failed batch returns an error or
// Committed=false. It must never return a synthetic receipt or infer a client
// from a display name. In production the returned proof is backed by
// TrafficAccounting + traffic_checkpoints + stats history and a durable
// (node,generation)->instance/batch binding; this sample has no schema for that
// binding, so missing binding must fail closed.
type SettlementProofSource interface {
	SettleAndProve(ctx context.Context, req SettlementRequest) (CommittedSettlementProof, error)
}

type settlementKey struct {
	client     ClientID
	node       NodeID
	generation uint64
}

type accountingReceipt struct {
	usage   Usage
	receipt string
	proof   CommittedSettlementProof
}

type confirmFlight struct {
	done chan struct{}
}

// AccountingUsageConfirmer is the central-side UsageConfirmer adapter. It only
// returns a receipt after the proof source proves the same client, node,
// generation, byte usage, database target, committed batch digest, checkpoint
// and history rows. Retries for the same key are idempotent; a different usage
// for an already-confirmed generation is rejected instead of charging again.
type AccountingUsageConfirmer struct {
	expectedTarget string
	source         SettlementProofSource

	mu       sync.Mutex
	receipts map[settlementKey]accountingReceipt
	flights  map[settlementKey]*confirmFlight
}

func NewAccountingUsageConfirmer(expectedTarget string, source SettlementProofSource) *AccountingUsageConfirmer {
	return &AccountingUsageConfirmer{
		expectedTarget: strings.TrimSpace(expectedTarget),
		source:         source,
		receipts:       make(map[settlementKey]accountingReceipt),
		flights:        make(map[settlementKey]*confirmFlight),
	}
}

func validSettlementUsage(usage Usage) bool {
	return usage.BytesUp >= 0 && usage.BytesDown >= 0
}

func validHexDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for i := 0; i < len(digest); i++ {
		c := digest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validateCommittedProof(expectedTarget string, req SettlementRequest, proof CommittedSettlementProof) error {
	if !proof.Committed {
		return ErrSettlementUnconfirmed
	}
	if proof.ClientID != req.ClientID || proof.NodeID != req.NodeID || proof.Generation != req.Generation {
		return fmt.Errorf("%w: proof identity (%d,%s,%d) does not match request (%d,%s,%d)",
			ErrSettlementProofInvalid, proof.ClientID, proof.NodeID, proof.Generation,
			req.ClientID, req.NodeID, req.Generation)
	}
	if proof.BytesUp != req.Usage.BytesUp || proof.BytesDown != req.Usage.BytesDown {
		return fmt.Errorf("%w: proof usage %d/%d does not match request %d/%d",
			ErrSettlementProofInvalid, proof.BytesUp, proof.BytesDown, req.Usage.BytesUp, req.Usage.BytesDown)
	}
	if proof.Target == "" || expectedTarget == "" || proof.Target != expectedTarget {
		return fmt.Errorf("%w: proof target %q does not match expected %q",
			ErrSettlementProofInvalid, proof.Target, expectedTarget)
	}
	if strings.TrimSpace(proof.Instance) == "" || proof.BatchID == 0 || !validHexDigest(proof.BatchDigest) {
		return fmt.Errorf("%w: proof batch identity is incomplete", ErrSettlementProofInvalid)
	}
	if proof.CheckpointBatchID != proof.BatchID || proof.CheckpointDigest != proof.BatchDigest {
		return fmt.Errorf("%w: proof checkpoint does not match committed batch", ErrSettlementProofInvalid)
	}
	if proof.HistoryVerified {
		if proof.HistoryRows <= 0 || proof.HistoryDisabled || proof.ZeroTraffic {
			return fmt.Errorf("%w: verified history proof has contradictory fields", ErrSettlementProofInvalid)
		}
	} else if proof.HistoryDisabled {
		if proof.HistoryRows != 0 {
			return fmt.Errorf("%w: history-disabled receipt must not claim history rows", ErrSettlementProofInvalid)
		}
	} else if proof.ZeroTraffic {
		if proof.HistoryRows != 0 || proof.BytesUp != 0 || proof.BytesDown != 0 || proof.HistoryDisabled {
			return fmt.Errorf("%w: zero-traffic receipt has contradictory fields", ErrSettlementProofInvalid)
		}
	} else {
		return fmt.Errorf("%w: history is neither verified nor explicitly disabled/zero-traffic", ErrSettlementProofInvalid)
	}
	return nil
}

func settlementReceipt(expectedTarget string, req SettlementRequest, proof CommittedSettlementProof) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%s|%d|%d|%d|%s|%d|%s|v=%t|d=%t|z=%t",
		proof.Target, req.ClientID, req.NodeID, req.Generation,
		proof.BytesUp, proof.BytesDown, proof.Instance, proof.BatchID, proof.BatchDigest,
		proof.HistoryVerified, proof.HistoryDisabled, proof.ZeroTraffic)))
	return "accounting-settlement:" + hex.EncodeToString(sum[:])
}

func (a *AccountingUsageConfirmer) Confirm(ctx context.Context, req SettlementRequest) (string, error) {
	if a == nil || a.expectedTarget == "" || a.source == nil {
		return "", ErrSettlementProofInvalid
	}
	if req.ClientID == 0 || strings.TrimSpace(string(req.NodeID)) == "" || req.Generation == 0 || !validSettlementUsage(req.Usage) {
		return "", ErrSettlementProofInvalid
	}
	key := settlementKey{client: req.ClientID, node: req.NodeID, generation: req.Generation}

	for {
		a.mu.Lock()
		if existing, ok := a.receipts[key]; ok {
			a.mu.Unlock()
			if existing.usage != req.Usage {
				return "", ErrSettlementConflict
			}
			return existing.receipt, nil
		}
		if flight, ok := a.flights[key]; ok {
			a.mu.Unlock()
			select {
			case <-flight.done:
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		flight := &confirmFlight{done: make(chan struct{})}
		a.flights[key] = flight
		a.mu.Unlock()

		proof, err := a.source.SettleAndProve(ctx, req)
		if err == nil {
			err = validateCommittedProof(a.expectedTarget, req, proof)
		}
		receipt := ""
		if err == nil {
			receipt = settlementReceipt(a.expectedTarget, req, proof)
		}

		a.mu.Lock()
		if err == nil {
			// Another path cannot have inserted a conflicting receipt while the
			// singleflight flight was active, but recheck defensively.
			if existing, ok := a.receipts[key]; ok && existing.usage != req.Usage {
				err = ErrSettlementConflict
				receipt = ""
			} else if !ok {
				a.receipts[key] = accountingReceipt{usage: req.Usage, receipt: receipt, proof: proof}
			}
		}
		delete(a.flights, key)
		close(flight.done)
		a.mu.Unlock()
		if err != nil {
			return "", err
		}
		return receipt, nil
	}
}
