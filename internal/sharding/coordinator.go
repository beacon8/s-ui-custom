package sharding

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

// Coordinator owns the single authoritative ownership map in this sample. It
// never persists to the production database and never gives a node database
// credentials; it sends each node only the minimal Grant for its own clients.
type Coordinator struct {
	transport NodeTransport
	confirmer UsageConfirmer
	now       func() time.Time

	mu           sync.Mutex
	instanceID   string
	clients      map[ClientID]*clientState
	entryAddrs   map[NodeID]string
	egressOwners map[string]ClientID
}

type clientState struct {
	opMu sync.Mutex

	clientID   ClientID
	assigned   bool
	owner      NodeID
	generation uint64
	tokenHash  string
	egress     string
	leaseUntil int64
	quota      int64
	seq        uint64
	migration  *migrationState
}

type migrationState struct {
	from         NodeID
	to           NodeID
	toEgress     string
	ttl          time.Duration
	quota        int64
	oldGen       uint64
	oldEgress    string
	tokenHash    string
	isolated     *Usage // final old-node usage once isolation and drain are completed
	oldQuota     int64  // final trusted remaining quota for the old generation
	settlementID string
}

// Ownership is the coordinator's externally observable current assignment.
type Ownership struct {
	ClientID            ClientID
	Assigned            bool
	Owner               NodeID
	Generation          uint64
	Egress              string
	LeaseUntil          int64
	MigrationInProgress bool
}

// NewCoordinator builds an in-memory coordinator. It has no default egress and
// no fallback owner: unassigned or migrating clients fail closed.
func NewCoordinator(transport NodeTransport, confirmer UsageConfirmer, now func() time.Time) *Coordinator {
	if now == nil {
		now = time.Now
	}
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		// crypto/rand failure is not expected; keep command IDs unique enough
		// for this in-memory sample rather than panicking.
		nonce = []byte(fmt.Sprintf("%d", time.Now().UnixNano()))
	}
	return &Coordinator{
		transport:    transport,
		confirmer:    confirmer,
		now:          now,
		instanceID:   hex.EncodeToString(nonce),
		clients:      make(map[ClientID]*clientState),
		entryAddrs:   make(map[NodeID]string),
		egressOwners: make(map[string]ClientID),
	}
}

// RegisterNodeEntry records where the sample fixture should send an already
// authenticated client request for a node. It is not a production ingress.
func (c *Coordinator) RegisterNodeEntry(node NodeID, addr string) error {
	if strings.TrimSpace(string(node)) == "" {
		return ErrInvalidNode
	}
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return ErrMissingEgress
	}
	c.mu.Lock()
	c.entryAddrs[node] = trimmed
	c.mu.Unlock()
	return nil
}

func (c *Coordinator) state(clientID ClientID) (*clientState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.clients[clientID]
	if st == nil {
		return nil, ErrUnknownClient
	}
	return st, nil
}

func (c *Coordinator) newCommandLocked(st *clientState, node NodeID, op Op, generation uint64) Command {
	st.seq++
	return Command{
		ID:         fmt.Sprintf("%s-c%d-s%d", c.instanceID, st.clientID, st.seq),
		Seq:        st.seq,
		NodeID:     node,
		ClientID:   st.clientID,
		Generation: generation,
		Op:         op,
	}
}

func validateAssignment(client ClientID, node NodeID, tokenHash, egress string, ttl time.Duration, quota int64) (string, error) {
	if client == 0 {
		return "", ErrInvalidGrant
	}
	if strings.TrimSpace(string(node)) == "" {
		return "", ErrInvalidNode
	}
	if strings.TrimSpace(tokenHash) == "" {
		return "", ErrInvalidGrant
	}
	if quota < -1 {
		return "", ErrInvalidQuota
	}
	if ttl <= 0 {
		return "", ErrInvalidTTL
	}
	return ValidateEgress(egress)
}

func validateNodeResponseFlags(isolated, draining, settled bool, inflight int, ambiguous string, remaining int64) error {
	if remaining < -1 || inflight < 0 {
		return ErrInvalidSnapshot
	}
	if draining && !isolated {
		return ErrInvalidSnapshot
	}
	if draining && ambiguous != "" {
		return ErrInvalidSnapshot
	}
	if settled && (!isolated || draining || inflight != 0 || ambiguous != "") {
		return ErrInvalidSnapshot
	}
	if isolated && !settled && ambiguous == "" && inflight == 0 {
		// Such a state must have frozen into Settled already.
		return ErrInvalidSnapshot
	}
	return nil
}

func validateAckForCommand(cmd Command, ack Ack) error {
	if ack.CommandID != cmd.ID || ack.NodeID != cmd.NodeID || ack.ClientID != cmd.ClientID ||
		ack.Generation != cmd.Generation || ack.Seq != cmd.Seq || ack.Op != cmd.Op {
		return ErrInvalidSnapshot
	}
	if ack.Usage.BytesUp < 0 || ack.Usage.BytesDown < 0 {
		return ErrInvalidSnapshot
	}
	return validateNodeResponseFlags(ack.Isolated, ack.Draining, ack.Settled, ack.Inflight, ack.Ambiguous, ack.RemainingQuota)
}

func expectedFrozenRemainingQuota(startingQuota int64, usage Usage) (int64, error) {
	if startingQuota < -1 || usage.BytesUp < 0 || usage.BytesDown < 0 {
		return 0, ErrInvalidSnapshot
	}
	if usage.BytesDown > math.MaxInt64-usage.BytesUp {
		return 0, ErrInvalidSnapshot
	}
	if startingQuota == -1 {
		return -1, nil
	}
	remaining := startingQuota - (usage.BytesUp + usage.BytesDown)
	if remaining < 0 {
		remaining = 0
	}
	return remaining, nil
}

// effectiveMigrationQuota enforces that a migration never creates quota:// effectiveMigrationQuota enforces that a migration never creates quota:
// -1 means unlimited only when both the trusted old remaining quota and the
// target cap are unlimited; 0 is exhausted and never becomes unlimited.
func effectiveMigrationQuota(oldRemaining, targetCap int64) (int64, error) {
	if oldRemaining < -1 || targetCap < -1 {
		return 0, ErrInvalidQuota
	}
	if oldRemaining == 0 || targetCap == 0 {
		return 0, nil
	}
	if oldRemaining == -1 && targetCap == -1 {
		return -1, nil
	}
	if oldRemaining == -1 {
		return targetCap, nil
	}
	if targetCap == -1 {
		return oldRemaining, nil
	}
	if oldRemaining < targetCap {
		return oldRemaining, nil
	}
	return targetCap, nil
}

// Assign places a client onto its first node at generation 1. A transport
// failure is reconciled with Status: if the node did apply the grant the
// assignment is recorded; if it definitely did not, the placeholder is
// released; an unknown outcome stays reserved (fail closed) so a retry cannot
// activate a second owner.
func (c *Coordinator) Assign(ctx context.Context, client ClientID, node NodeID, tokenHash, egress string, ttl time.Duration, quota int64) (Ack, error) {
	egress, err := validateAssignment(client, node, tokenHash, egress, ttl, quota)
	if err != nil {
		return Ack{}, err
	}
	st := &clientState{clientID: client, opMu: sync.Mutex{}}
	st.opMu.Lock()
	c.mu.Lock()
	if _, exists := c.clients[client]; exists {
		c.mu.Unlock()
		st.opMu.Unlock()
		return Ack{}, ErrAlreadyAssigned
	}
	if _, exists := c.egressOwners[egress]; exists {
		c.mu.Unlock()
		st.opMu.Unlock()
		return Ack{}, ErrEgressInUse
	}
	c.clients[client] = st
	c.egressOwners[egress] = client
	cmd := c.newCommandLocked(st, node, OpActivate, 1)
	leaseUntil := c.now().Add(ttl).UnixNano()
	cmd.TokenHash = tokenHash
	cmd.Egress = egress
	cmd.LeaseUntil = leaseUntil
	cmd.RemainingQuota = quota
	c.mu.Unlock()

	ack, err := c.transport.Apply(ctx, node, cmd)
	if err != nil {
		var cmdErr *CommandError
		if errors.As(err, &cmdErr) {
			c.mu.Lock()
			c.dropAssignLocked(st, egress)
			c.mu.Unlock()
			st.opMu.Unlock()
			return Ack{}, err
		}
		status, statusErr := c.transport.Status(ctx, node, client)
		statusValid := statusErr == nil && status.NodeID == node && status.ClientID == client &&
			status.Present && status.Generation == 1 && status.Egress == egress &&
			validateNodeResponseFlags(status.Isolated, status.Draining, status.Settled, status.Inflight, status.Ambiguous, status.RemainingQuota) == nil &&
			!status.Isolated && !status.Draining && !status.Settled && status.Usage == (Usage{}) && status.RemainingQuota == quota
		if statusValid {
			c.mu.Lock()
			st.assigned = true
			st.owner = node
			st.generation = 1
			st.tokenHash = tokenHash
			st.egress = egress
			st.leaseUntil = leaseUntil
			st.quota = quota
			c.mu.Unlock()
			st.opMu.Unlock()
			return Ack{
				CommandID:      cmd.ID,
				NodeID:         node,
				ClientID:       client,
				Generation:     1,
				Seq:            cmd.Seq,
				Op:             OpActivate,
				LeaseUntil:     leaseUntil,
				RemainingQuota: quota,
			}, nil
		}
		if statusErr == nil && !status.Present && status.NodeID == node && status.ClientID == client {
			c.mu.Lock()
			c.dropAssignLocked(st, egress)
			c.mu.Unlock()
			st.opMu.Unlock()
			return Ack{}, err
		}
		// The node outcome is unknown: keep the placeholder reserved so a
		// retry cannot place the same client on another node.
		st.opMu.Unlock()
		return Ack{}, errCmd(CodeAssignUncertain, "assignment outcome unknown: %v", err)
	}
	if err := validateAckForCommand(cmd, ack); err != nil || ack.Isolated || ack.Draining || ack.Settled ||
		ack.Inflight != 0 || ack.Ambiguous != "" || ack.Usage != (Usage{}) || ack.RemainingQuota != quota || ack.LeaseUntil != leaseUntil {
		// The node outcome is not proven by a mismatched ack: keep the
		// client and egress reserved rather than releasing blindly.
		st.opMu.Unlock()
		return Ack{}, ErrUnexpectedAck
	}
	c.mu.Lock()
	st.assigned = true
	st.owner = node
	st.generation = 1
	st.tokenHash = tokenHash
	st.egress = egress
	st.leaseUntil = leaseUntil
	st.quota = quota
	c.mu.Unlock()
	st.opMu.Unlock()
	return ack, nil
}

func (c *Coordinator) dropAssignLocked(st *clientState, egress string) {
	if c.clients[st.clientID] == st {
		delete(c.clients, st.clientID)
	}
	if owner, ok := c.egressOwners[egress]; ok && owner == st.clientID {
		delete(c.egressOwners, egress)
	}
}

// EgressOwner reports the current exclusive reservation of a loopback egress
// address. A client owns its active egress and, while a migration is pending,
// both the old and target egress reservations.
func (c *Coordinator) EgressOwner(addr string) (ClientID, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	owner, ok := c.egressOwners[strings.TrimSpace(addr)]
	return owner, ok
}

// Renew extends the lease on the current owner with a fresh sequence number.
// It is rejected while a migration is pending so ownership cannot change
// underneath an in-flight switch.
func (c *Coordinator) Renew(ctx context.Context, client ClientID, ttl time.Duration) (time.Time, error) {
	if ttl <= 0 {
		return time.Time{}, ErrInvalidTTL
	}
	st, err := c.state(client)
	if err != nil {
		return time.Time{}, err
	}
	st.opMu.Lock()
	defer st.opMu.Unlock()
	c.mu.Lock()
	if !st.assigned {
		c.mu.Unlock()
		return time.Time{}, ErrUnknownClient
	}
	if st.migration != nil {
		c.mu.Unlock()
		return time.Time{}, ErrMigrationInProgress
	}
	owner := st.owner
	gen := st.generation
	cmd := c.newCommandLocked(st, owner, OpRenew, gen)
	leaseUntil := c.now().Add(ttl).UnixNano()
	cmd.LeaseUntil = leaseUntil
	c.mu.Unlock()

	ack, err := c.transport.Apply(ctx, owner, cmd)
	if err != nil {
		return time.Time{}, err
	}
	if err := validateAckForCommand(cmd, ack); err != nil || ack.Isolated || ack.Draining || ack.Settled {
		return time.Time{}, ErrInvalidSnapshot
	}
	c.mu.Lock()
	st.leaseUntil = leaseUntil
	c.mu.Unlock()
	return time.Unix(0, leaseUntil), nil
}

// Migrate starts a serialized migration for one client. A duplicate call while
// another operation is executing returns ErrMigrationInProgress immediately.
// A previously failed migration stays pending and is resumed explicitly with
// ResumeMigration, never by silently issuing a second activation.
func (c *Coordinator) Migrate(ctx context.Context, client ClientID, to NodeID, egress string, ttl time.Duration, quota int64) error {
	trimmed, err := ValidateEgress(egress)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(to)) == "" {
		return ErrInvalidNode
	}
	if quota < -1 {
		return ErrInvalidQuota
	}
	if ttl <= 0 {
		return ErrInvalidTTL
	}
	st, err := c.state(client)
	if err != nil {
		return err
	}
	if !st.opMu.TryLock() {
		return ErrMigrationInProgress
	}
	defer st.opMu.Unlock()

	c.mu.Lock()
	if !st.assigned {
		c.mu.Unlock()
		return ErrUnknownClient
	}
	if st.migration != nil {
		c.mu.Unlock()
		return ErrMigrationInProgress
	}
	if st.owner == to {
		c.mu.Unlock()
		return ErrAlreadyOwner
	}
	if owner, ok := c.egressOwners[trimmed]; ok && owner != client {
		_ = owner
		c.mu.Unlock()
		return ErrEgressInUse
	}
	// Reserve the target atomically with starting the migration. The old
	// egress reservation stays in place until the switch completes, so a
	// failed or unresolved migration keeps both reservations with the same
	// owner and cannot free either for another client.
	if _, ok := c.egressOwners[trimmed]; !ok {
		c.egressOwners[trimmed] = client
	}
	st.migration = &migrationState{
		from:      st.owner,
		to:        to,
		toEgress:  trimmed,
		ttl:       ttl,
		quota:     quota,
		oldGen:    st.generation,
		oldEgress: st.egress,
		tokenHash: st.tokenHash,
	}
	c.mu.Unlock()
	return c.advanceMigration(ctx, st)
}

// ResumeMigration continues a pending migration from its last safe step. It
// reconciles node status before issuing commands, so a delayed or lost
// acknowledgement neither replays an old instruction nor skips old usage
// confirmation.
func (c *Coordinator) ResumeMigration(ctx context.Context, client ClientID) error {
	st, err := c.state(client)
	if err != nil {
		return err
	}
	st.opMu.Lock()
	defer st.opMu.Unlock()
	c.mu.Lock()
	if !st.assigned {
		c.mu.Unlock()
		return ErrUnknownClient
	}
	if st.migration == nil {
		c.mu.Unlock()
		return ErrNoMigration
	}
	c.mu.Unlock()
	return c.advanceMigration(ctx, st)
}

func (c *Coordinator) advanceMigration(ctx context.Context, st *clientState) error {
	c.mu.Lock()
	if st.migration == nil {
		c.mu.Unlock()
		return ErrNoMigration
	}
	snap := *st.migration
	currentCap := st.quota
	clientID := st.clientID
	c.mu.Unlock()

	// Phase 1: isolate the old owner and observe its per-generation usage.
	if snap.isolated == nil {
		status, err := c.transport.Status(ctx, snap.from, clientID)
		if err != nil {
			return err
		}
		if status.NodeID != snap.from || status.ClientID != clientID {
			return ErrInvalidSnapshot
		}
		if !status.Present {
			// The old node cannot prove its state or hand over usage; never
			// activate a second owner in that situation.
			return ErrOldNodeUnconfirmed
		}
		if status.Generation != snap.oldGen {
			return ErrOwnershipConflict
		}
		if err := validateNodeResponseFlags(status.Isolated, status.Draining, status.Settled, status.Inflight, status.Ambiguous, status.RemainingQuota); err != nil {
			return err
		}
		if status.Usage.BytesUp < 0 || status.Usage.BytesDown < 0 {
			return ErrInvalidSnapshot
		}
		var usage Usage
		var remaining int64
		if status.Isolated {
			if status.Ambiguous != "" {
				return ErrOldUsageAmbiguous
			}
			if !status.Settled {
				return ErrOldDraining
			}
			usage = status.Usage
			remaining = status.RemainingQuota
		} else {
			c.mu.Lock()
			cmd := c.newCommandLocked(st, snap.from, OpIsolate, snap.oldGen)
			c.mu.Unlock()
			ack, err := c.transport.Apply(ctx, snap.from, cmd)
			if err != nil {
				return err
			}
			if err := validateAckForCommand(cmd, ack); err != nil {
				return err
			}
			if !ack.Isolated {
				return ErrInvalidSnapshot
			}
			if ack.Ambiguous != "" {
				return ErrOldUsageAmbiguous
			}
			if !ack.Settled {
				return ErrOldDraining
			}
			usage = ack.Usage
			remaining = ack.RemainingQuota
		}
		expectedRemaining, err := expectedFrozenRemainingQuota(currentCap, usage)
		if err != nil || remaining != expectedRemaining {
			return ErrInvalidSnapshot
		}
		c.mu.Lock()
		if st.migration != nil && st.migration.oldGen == snap.oldGen {
			observed := usage
			st.migration.isolated = &observed
			st.migration.oldQuota = remaining
			snap.isolated = &observed
			snap.oldQuota = remaining
			snap.settlementID = st.migration.settlementID
		}
		c.mu.Unlock()
		if snap.isolated == nil {
			return ErrNoMigration
		}
	}

	// Phase 2: only the accounting boundary may confirm old usage and unlock
	// the next generation.
	if snap.settlementID == "" {
		if c.confirmer == nil {
			return ErrNoUsageConfirmer
		}
		settlementID, err := c.confirmer.Confirm(ctx, SettlementRequest{
			ClientID:   clientID,
			NodeID:     snap.from,
			Generation: snap.oldGen,
			Usage:      *snap.isolated,
		})
		if err != nil {
			return err
		}
		if strings.TrimSpace(settlementID) == "" {
			return ErrSettlementUnconfirmed
		}
		c.mu.Lock()
		if st.migration != nil && st.migration.oldGen == snap.oldGen {
			st.migration.settlementID = settlementID
		}
		c.mu.Unlock()
		snap.settlementID = settlementID
	}

	// Phase 3: reconcile target state, then activate generation oldGen+1 with
	// the stricter of the final trusted remaining quota and the target cap.
	newGen := snap.oldGen + 1
	effectiveQuota, err := effectiveMigrationQuota(snap.oldQuota, snap.quota)
	if err != nil {
		return err
	}
	target, err := c.transport.Status(ctx, snap.to, clientID)
	if err != nil {
		return err
	}
	if target.NodeID != snap.to || target.ClientID != clientID {
		return ErrInvalidSnapshot
	}
	if target.Present {
		if err := validateNodeResponseFlags(target.Isolated, target.Draining, target.Settled, target.Inflight, target.Ambiguous, target.RemainingQuota); err != nil {
			return err
		}
		if target.Usage.BytesUp < 0 || target.Usage.BytesDown < 0 {
			return ErrInvalidSnapshot
		}
	}
	if target.Present && target.Generation > newGen {
		return ErrOwnershipConflict
	}
	if target.Present && target.Generation <= snap.oldGen && !target.Isolated {
		// The target is already serving an old generation without having been
		// isolated; never paper over a stale active owner.
		return ErrOwnershipConflict
	}
	if target.Present && target.Generation == snap.oldGen && target.Isolated && !target.Settled {
		if target.Ambiguous != "" {
			return ErrOldUsageAmbiguous
		}
		return ErrOldDraining
	}
	var leaseUntil int64
	if target.Present && target.Generation == newGen {
		if target.Isolated || target.Draining || target.Settled || target.Egress != snap.toEgress {
			return ErrOwnershipConflict
		}
		expectedTargetRemaining, err := expectedFrozenRemainingQuota(effectiveQuota, target.Usage)
		if err != nil || target.RemainingQuota != expectedTargetRemaining {
			return ErrInvalidSnapshot
		}
		leaseUntil = target.LeaseUntil
	} else {
		c.mu.Lock()
		cmd := c.newCommandLocked(st, snap.to, OpActivate, newGen)
		cmd.TokenHash = snap.tokenHash
		cmd.Egress = snap.toEgress
		cmd.RemainingQuota = effectiveQuota
		leaseUntil = c.now().Add(snap.ttl).UnixNano()
		cmd.LeaseUntil = leaseUntil
		c.mu.Unlock()
		ack, err := c.transport.Apply(ctx, snap.to, cmd)
		if err != nil {
			return err
		}
		if err := validateAckForCommand(cmd, ack); err != nil {
			return err
		}
		if ack.Isolated || ack.Draining || ack.Settled || ack.Inflight != 0 || ack.Ambiguous != "" ||
			ack.Usage != (Usage{}) || ack.RemainingQuota != effectiveQuota || ack.LeaseUntil != leaseUntil {
			return ErrInvalidSnapshot
		}
	}

	c.mu.Lock()
	if st.migration != nil && st.migration.oldGen == snap.oldGen {
		owner, ok := c.egressOwners[snap.toEgress]
		if !ok || owner != clientID {
			c.mu.Unlock()
			return ErrEgressInUse
		}
		oldEgress := st.migration.oldEgress
		if oldEgress != snap.toEgress {
			if owner, ok := c.egressOwners[oldEgress]; ok && owner == clientID {
				delete(c.egressOwners, oldEgress)
			}
		}
		st.owner = snap.to
		st.generation = newGen
		st.egress = snap.toEgress
		st.leaseUntil = leaseUntil
		st.quota = effectiveQuota
		st.migration = nil
	}
	c.mu.Unlock()
	return nil
}

// Ownership returns the current authoritative assignment.
func (c *Coordinator) Ownership(clientID ClientID) (Ownership, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.clients[clientID]
	if st == nil {
		return Ownership{}, false
	}
	return Ownership{
		ClientID:            clientID,
		Assigned:            st.assigned,
		Owner:               st.owner,
		Generation:          st.generation,
		Egress:              st.egress,
		LeaseUntil:          st.leaseUntil,
		MigrationInProgress: st.migration != nil,
	}, true
}

// Entry implements EntryResolver for the local sample: an already
// authenticated stable client ID is sent to its current owner's entry. A
// migrating client still resolves to the old isolated owner (which rejects new
// requests) until activation completes, so the sample never routes to both.
func (c *Coordinator) Entry(clientID ClientID) (NodeID, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.clients[clientID]
	if st == nil || !st.assigned {
		return "", "", ErrUnknownClient
	}
	addr := c.entryAddrs[st.owner]
	if addr == "" {
		return "", "", ErrNoEntry
	}
	return st.owner, addr, nil
}
