// Package sharding is a minimal, self-contained two-node control and
// forwarding sample for the S-UI 100k sharding work. It deliberately stays
// outside the production server, database, router, and subscription code.
package sharding

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"time"
)

// ClientID is the stable client identity already used by the managed client
// tables. Names and client-supplied request headers are never ownership keys.
type ClientID uint64

// NodeID identifies one shard node.
type NodeID string

// Op is a coordinator-to-node command. Commands are applied by one node only.
type Op string

const (
	OpActivate Op = "activate"
	OpIsolate  Op = "isolate"
	OpRenew    Op = "renew"
)

// Grant is the minimal per-client authorization delivered to the owning node.
// It contains no database DSN, admin credential, or other clients' data.
type Grant struct {
	ClientID       ClientID `json:"clientId"`
	Generation     uint64   `json:"generation"`
	TokenHash      string   `json:"tokenHash"`
	Egress         string   `json:"egress"`
	LeaseUntil     int64    `json:"leaseUntil"`
	RemainingQuota int64    `json:"remainingQuota"` // -1 means unlimited in this sample
}

// Command is one authenticated control-plane instruction for a single client.
// Seq and ID are strictly monotonic per coordinator instance and are checked
// by the node to reject stale instructions, duplicates, and replays.
type Command struct {
	ID             string   `json:"id"`
	Seq            uint64   `json:"seq"`
	NodeID         NodeID   `json:"nodeId"`
	ClientID       ClientID `json:"clientId"`
	Generation     uint64   `json:"generation"`
	Op             Op       `json:"op"`
	TokenHash      string   `json:"tokenHash,omitempty"`
	Egress         string   `json:"egress,omitempty"`
	LeaseUntil     int64    `json:"leaseUntil,omitempty"`
	RemainingQuota int64    `json:"remainingQuota,omitempty"`
}

// Usage is the local per-node, per-generation forwarding counter. It is a
// sample observation handed to UsageConfirmer; it is not a billing ledger.
type Usage struct {
	Requests  uint64 `json:"requests"`
	BytesUp   int64  `json:"bytesUp"`
	BytesDown int64  `json:"bytesDown"`
}

// Ack confirms that a command was applied by the addressed node.
type Ack struct {
	CommandID      string   `json:"commandId"`
	NodeID         NodeID   `json:"nodeId"`
	ClientID       ClientID `json:"clientId"`
	Generation     uint64   `json:"generation"`
	Seq            uint64   `json:"seq"`
	Op             Op       `json:"op"`
	Isolated       bool     `json:"isolated"`
	Draining       bool     `json:"draining"`
	Settled        bool     `json:"settled"`
	Inflight       int      `json:"inflight"`
	Ambiguous      string   `json:"ambiguous,omitempty"`
	LeaseUntil     int64    `json:"leaseUntil"`
	RemainingQuota int64    `json:"remainingQuota"`
	Usage          Usage    `json:"usage"`
}

// NodeStatus is the authenticated status readback used to reconcile delayed
// or lost acknowledgements.
type NodeStatus struct {
	NodeID         NodeID   `json:"nodeId"`
	ClientID       ClientID `json:"clientId"`
	Present        bool     `json:"present"`
	Generation     uint64   `json:"generation"`
	Isolated       bool     `json:"isolated"`
	Draining       bool     `json:"draining"`
	Settled        bool     `json:"settled"`
	Inflight       int      `json:"inflight"`
	Ambiguous      string   `json:"ambiguous,omitempty"`
	Egress         string   `json:"egress"`
	LeaseUntil     int64    `json:"leaseUntil"`
	RemainingQuota int64    `json:"remainingQuota"`
	Usage          Usage    `json:"usage"`
}

// StatusRequest is the signed body of a status query.
type StatusRequest struct {
	NodeID   NodeID   `json:"nodeId"`
	ClientID ClientID `json:"clientId"`
}

// CommandError is both the local rejection type and the control-channel error
// body. Code is stable for tests and callers.
type CommandError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *CommandError) Error() string { return e.Code + ": " + e.Message }

func errCmd(code, format string, args ...any) *CommandError {
	return &CommandError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Error codes shared by coordinator, node, and tests.
const (
	CodeMissingEgress          = "missing_egress"
	CodeInvalidEgress          = "invalid_egress"
	CodeInvalidGrant           = "invalid_grant"
	CodeInvalidNode            = "invalid_node"
	CodeInvalidTTL             = "invalid_ttl"
	CodeInvalidQuota           = "invalid_quota"
	CodeInvalidCommand         = "invalid_command"
	CodeUnknownClient          = "unknown_client"
	CodeAlreadyAssigned        = "already_assigned"
	CodeAlreadyOwner           = "already_owner"
	CodeAssignUncertain        = "assign_uncertain"
	CodeMigrationInProgress    = "migration_in_progress"
	CodeNoMigration            = "no_migration"
	CodeNoUsageConfirmer       = "no_usage_confirmer"
	CodeSettlementUnconfirmed  = "settlement_unconfirmed"
	CodeSettlementConflict     = "settlement_conflict"
	CodeSettlementProofInvalid = "settlement_proof_invalid"
	CodeOldNodeUnconfirmed     = "old_node_unconfirmed"
	CodeOldDraining            = "old_node_draining"
	CodeOldUsageAmbiguous      = "old_usage_ambiguous"
	CodeOldUsageUnsettled      = "old_usage_unsettled"
	CodeEgressInUse            = "egress_in_use"
	CodeInvalidSnapshot        = "invalid_snapshot"
	CodeOwnershipConflict      = "ownership_conflict"
	CodeUnexpectedAck          = "unexpected_ack"
	CodeNoEntry                = "no_entry"
	CodeWrongOwner             = "wrong_owner"
	CodeReplay                 = "replay"
	CodeStaleCommand           = "stale_command"
	CodeStaleGeneration        = "stale_generation"
	CodeGenerationMismatch     = "generation_mismatch"
	CodeExpiredLease           = "expired_lease"
	CodeInvalidOp              = "invalid_op"
	CodeCredentialCollision    = "credential_collision"
	CodeClientIsolated         = "client_isolated"
	CodeUnauthorized           = "unauthorized"
	CodeAuthReplay             = "auth_replay"
	CodeControlRejected        = "control_rejected"
)

var (
	ErrMissingEgress          = &CommandError{Code: CodeMissingEgress, Message: "egress is required"}
	ErrInvalidEgress          = &CommandError{Code: CodeInvalidEgress, Message: "egress must be host:port"}
	ErrInvalidGrant           = &CommandError{Code: CodeInvalidGrant, Message: "invalid grant"}
	ErrInvalidNode            = &CommandError{Code: CodeInvalidNode, Message: "node id is required"}
	ErrInvalidTTL             = &CommandError{Code: CodeInvalidTTL, Message: "lease ttl must be positive"}
	ErrInvalidQuota           = &CommandError{Code: CodeInvalidQuota, Message: "quota must be -1 or greater"}
	ErrUnknownClient          = &CommandError{Code: CodeUnknownClient, Message: "client is not assigned"}
	ErrAlreadyAssigned        = &CommandError{Code: CodeAlreadyAssigned, Message: "client is already assigned"}
	ErrAlreadyOwner           = &CommandError{Code: CodeAlreadyOwner, Message: "target node is already the current owner"}
	ErrMigrationInProgress    = &CommandError{Code: CodeMigrationInProgress, Message: "a migration is already in progress for this client"}
	ErrNoMigration            = &CommandError{Code: CodeNoMigration, Message: "no pending migration for this client"}
	ErrNoUsageConfirmer       = &CommandError{Code: CodeNoUsageConfirmer, Message: "usage confirmer is not configured"}
	ErrSettlementUnconfirmed  = &CommandError{Code: CodeSettlementUnconfirmed, Message: "old usage was not confirmed"}
	ErrSettlementConflict     = &CommandError{Code: CodeSettlementConflict, Message: "settlement request conflicts with an already confirmed generation"}
	ErrSettlementProofInvalid = &CommandError{Code: CodeSettlementProofInvalid, Message: "committed settlement proof is incomplete or mismatched"}
	ErrOldNodeUnconfirmed     = &CommandError{Code: CodeOldNodeUnconfirmed, Message: "old node cannot confirm isolation and usage"}
	ErrOldDraining            = &CommandError{Code: CodeOldDraining, Message: "old node is still draining in-flight requests"}
	ErrOldUsageAmbiguous      = &CommandError{Code: CodeOldUsageAmbiguous, Message: "old generation accounting is ambiguous; switch blocked"}
	ErrEgressInUse            = &CommandError{Code: CodeEgressInUse, Message: "egress is already reserved by another client"}
	ErrInvalidSnapshot        = &CommandError{Code: CodeInvalidSnapshot, Message: "node snapshot/ack fields do not match the frozen request or state"}
	ErrOwnershipConflict      = &CommandError{Code: CodeOwnershipConflict, Message: "node ownership state conflicts with coordinator"}
	ErrUnexpectedAck          = &CommandError{Code: CodeUnexpectedAck, Message: "node acknowledgement does not match command"}
	ErrNoEntry                = &CommandError{Code: CodeNoEntry, Message: "no entry address registered for owner node"}
)

// CredentialHash is the one-way client credential form given to a node. The
// node never needs the raw subscription or client secret database.
func CredentialHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ValidateEgress normalizes whitespace and requires a host:port endpoint.
func ValidateEgress(addr string) (string, error) {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return "", ErrMissingEgress
	}
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil || host == "" || port == "" {
		return "", ErrInvalidEgress
	}
	return trimmed, nil
}

// Control request signing: HMAC-SHA256 over method, path, target node, time,
// nonce, and body hash. Only the standard library is used.
const (
	controlNodeHeader      = "X-Shard-Node"
	controlTimestampHeader = "X-Shard-Timestamp"
	controlNonceHeader     = "X-Shard-Nonce"
	controlSignatureHeader = "X-Shard-Signature"
	controlMaxSkew         = 30 * time.Second
)

func signControlRequest(secret []byte, method, path, nodeID, timestamp, nonce string, body []byte) string {
	bodySum := sha256.Sum256(body)
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "%s\n%s\n%s\n%s\n%s\n%x", method, path, nodeID, timestamp, nonce, bodySum)
	return hex.EncodeToString(mac.Sum(nil))
}

// NodeTransport is the coordinator's authenticated control-channel boundary.
// HTTPControlClient is the real loopback implementation; tests wrap it to
// inject disconnect, delay, and acknowledgement loss.
type NodeTransport interface {
	Apply(ctx context.Context, nodeID NodeID, cmd Command) (Ack, error)
	Status(ctx context.Context, nodeID NodeID, clientID ClientID) (NodeStatus, error)
}

// SettlementRequest asks the accounting path to durably confirm the old
// generation's observed usage before the next generation may activate.
type SettlementRequest struct {
	ClientID   ClientID
	NodeID     NodeID
	Generation uint64
	Usage      Usage
}

// UsageConfirmer is the explicit boundary for the not-yet-wired accounting
// path. A production adapter must idempotently commit the old generation's
// usage (keyed by client, node, and generation) and return a non-empty receipt
// only after that commit. The sample tests use a simulated in-memory double;
// it does not claim a real accounting settlement.
type UsageConfirmer interface {
	Confirm(ctx context.Context, req SettlementRequest) (string, error)
}

// EntryResolver maps an already authenticated stable client ID to its current
// owner's entry. Production subscription/ingress code must keep stable URLs
// and authenticate before choosing the owner; source-IP hashing and random L4
// balancing are not ownership.
type EntryResolver interface {
	Entry(clientID ClientID) (NodeID, string, error)
}
