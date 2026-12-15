package service

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"

	"gorm.io/gorm"
)

const (
	clientExportCursorVersion      = 2
	clientExportContinuationIdle   = 300
	clientExportMaxDuration        = 7200
	clientExportSessionMaxPerActor = 16
	clientExportSessionMaxAll      = 128
)

type clientExportSession struct {
	ID             string
	ActorID        uint
	TargetHash     string
	ExcludeHash    string
	Snapshot       *clientSelectionSnapshot
	ExplicitIDs    []uint
	StartedAt      int64
	LastProgressAt int64
	HighestAnchor  uint
}

type clientExportCursor struct {
	Version     int    `json:"v"`
	SessionID   string `json:"sid"`
	ActorID     uint   `json:"a"`
	Target      string `json:"t"`
	ExcludeHash string `json:"e"`
	Anchor      uint   `json:"l"`
	Sig         string `json:"sig"`
}

type clientExportSessionStore struct {
	mu     sync.Mutex
	byID   map[string]*clientExportSession
	secret []byte
}

func newClientExportSessionStore() *clientExportSessionStore {
	st := &clientExportSessionStore{byID: map[string]*clientExportSession{}}
	st.secret = newClientExportCursorSecret()
	return st
}

func newClientExportCursorSecret() []byte {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		// A missing random source must not silently make cursors forgeable.
		panic("client export cursor secret: " + err.Error())
	}
	return key
}

var clientExportSessions = newClientExportSessionStore()

func (st *clientExportSessionStore) invalidateAll() {
	st.mu.Lock()
	st.byID = map[string]*clientExportSession{}
	st.secret = newClientExportCursorSecret()
	st.mu.Unlock()
}

// hasSnapshot reports whether an active export continuation still references
// this frozen snapshot; expired snapshots must stay alive only for that
// bounded read-only purpose.
func (st *clientExportSessionStore) hasSnapshot(selectionID string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, sess := range st.byID {
		if sess.Snapshot != nil && sess.Snapshot.id == selectionID {
			return true
		}
	}
	return false
}

func (st *clientExportSessionStore) pruneLocked(now int64) []*clientSelectionSnapshot {
	var released []*clientSelectionSnapshot
	for id, sess := range st.byID {
		if now-sess.LastProgressAt >= clientExportContinuationIdle || now-sess.StartedAt >= clientExportMaxDuration {
			if sess.Snapshot != nil {
				released = append(released, sess.Snapshot)
			}
			delete(st.byID, id)
		}
	}
	return released
}

func (st *clientExportSessionStore) create(sess *clientExportSession, now int64) *ClientResourceError {
	st.mu.Lock()
	released := st.pruneLocked(now)
	if len(st.byID) >= clientExportSessionMaxAll {
		st.mu.Unlock()
		releaseSelectionSnapshots(released, now)
		return &ClientResourceError{Code: "EXPORT_SESSION_LIMIT", Message: "too many active export continuations; finish or wait for older ones to expire"}
	}
	perActor := 0
	for _, existing := range st.byID {
		if existing.ActorID == sess.ActorID {
			perActor++
		}
	}
	if perActor >= clientExportSessionMaxPerActor {
		st.mu.Unlock()
		releaseSelectionSnapshots(released, now)
		return &ClientResourceError{Code: "EXPORT_SESSION_LIMIT", Message: "too many active export continuations for this administrator"}
	}
	st.byID[sess.ID] = sess
	st.mu.Unlock()
	releaseSelectionSnapshots(released, now)
	return nil
}

func (st *clientExportSessionStore) lookup(id string, actorID uint, now int64) (*clientExportSession, *ClientResourceError) {
	st.mu.Lock()
	sess, ok := st.byID[id]
	if !ok {
		released := st.pruneLocked(now)
		st.mu.Unlock()
		releaseSelectionSnapshots(released, now)
		return nil, clientFieldErr("INVALID_CURSOR", "cursor", "cursor is not valid or was invalidated; restart export from the first page")
	}
	if now-sess.LastProgressAt >= clientExportContinuationIdle || now-sess.StartedAt >= clientExportMaxDuration {
		delete(st.byID, id)
		var snap *clientSelectionSnapshot
		if sess.Snapshot != nil {
			snap = sess.Snapshot
		}
		released := st.pruneLocked(now)
		st.mu.Unlock()
		if snap != nil {
			released = append(released, snap)
		}
		releaseSelectionSnapshots(released, now)
		return nil, clientFieldErr("SELECTION_EXPIRED", "cursor", "export continuation expired; restart export with a fresh selection")
	}
	if sess.ActorID != actorID {
		st.mu.Unlock()
		return nil, clientFieldErr("SELECTION_FORBIDDEN", "target.selectionId", "export continuation belongs to another administrator")
	}
	copied := *sess
	st.mu.Unlock()
	return &copied, nil
}

func (st *clientExportSessionStore) advance(id string, newAnchor uint, now int64) *ClientResourceError {
	st.mu.Lock()
	defer st.mu.Unlock()
	sess, ok := st.byID[id]
	if !ok {
		return clientFieldErr("INVALID_CURSOR", "cursor", "cursor session is no longer active; restart export from the first page")
	}
	if newAnchor > sess.HighestAnchor {
		sess.HighestAnchor = newAnchor
		sess.LastProgressAt = now
	}
	return nil
}

func (st *clientExportSessionStore) remove(id string, now int64) {
	st.mu.Lock()
	sess, ok := st.byID[id]
	var snap *clientSelectionSnapshot
	if ok {
		if sess.Snapshot != nil {
			snap = sess.Snapshot
		}
		delete(st.byID, id)
	}
	released := st.pruneLocked(now)
	st.mu.Unlock()
	if snap != nil {
		released = append(released, snap)
	}
	releaseSelectionSnapshots(released, now)
}

func (st *clientExportSessionStore) signCursor(c clientExportCursor) (string, *ClientResourceError) {
	st.mu.Lock()
	key := append([]byte(nil), st.secret...)
	st.mu.Unlock()
	c.Version = clientExportCursorVersion
	c.Sig = ""
	raw, err := json.Marshal(c)
	if err != nil {
		return "", clientErr("INTERNAL", "unable to encode export cursor")
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(raw)
	c.Sig = hex.EncodeToString(mac.Sum(nil))
	encoded, err := json.Marshal(c)
	if err != nil {
		return "", clientErr("INTERNAL", "unable to encode export cursor")
	}
	return base64.RawURLEncoding.EncodeToString(encoded), nil
}

func (st *clientExportSessionStore) parseCursor(rawCursor string) (clientExportCursor, *ClientResourceError) {
	var cur clientExportCursor
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(rawCursor))
	if err != nil {
		return cur, clientFieldErr("INVALID_CURSOR", "cursor", "cursor is not valid; restart export from the first page")
	}
	if err := json.Unmarshal(decoded, &cur); err != nil {
		return cur, clientFieldErr("INVALID_CURSOR", "cursor", "cursor is not valid; restart export from the first page")
	}
	if cur.Version != clientExportCursorVersion || cur.SessionID == "" || cur.ActorID == 0 || cur.Target == "" || cur.Anchor == 0 || cur.Sig == "" {
		return cur, clientFieldErr("INVALID_CURSOR", "cursor", "cursor is not valid; restart export from the first page")
	}
	provided, err := hex.DecodeString(cur.Sig)
	if err != nil {
		return cur, clientFieldErr("INVALID_CURSOR", "cursor", "cursor is not valid; restart export from the first page")
	}
	st.mu.Lock()
	key := append([]byte(nil), st.secret...)
	st.mu.Unlock()
	verify := cur
	verify.Sig = ""
	payload, _ := json.Marshal(verify)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(payload)
	expected := mac.Sum(nil)
	if len(provided) != len(expected) || subtle.ConstantTimeCompare(provided, expected) != 1 {
		return cur, clientFieldErr("INVALID_CURSOR", "cursor", "cursor signature is not valid; restart export from the first page")
	}
	return cur, nil
}

func newClientExportSessionID() (string, *ClientResourceError) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", clientErr("INTERNAL", "unable to allocate export session id")
	}
	return "exp_" + base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func releaseSelectionSnapshots(snaps []*clientSelectionSnapshot, now int64) {
	seen := make(map[string]bool, len(snaps))
	for _, snap := range snaps {
		if snap == nil || seen[snap.id] {
			continue
		}
		seen[snap.id] = true
		clientSelections.releaseIfExpired(snap, now)
	}
}

func collectClientExportPage(resolved *resolvedClientTarget, afterID uint, limit int) ([]uint, bool) {
	pageIDs := make([]uint, 0, limit)
	hasMore := false
	if resolved.Snapshot == nil {
		ids := resolved.Explicit
		start := sortSearchAfter(ids, afterID)
		for i := start; i < len(ids); i++ {
			if len(pageIDs) == limit {
				hasMore = true
				break
			}
			pageIDs = append(pageIDs, ids[i])
		}
		return pageIDs, hasMore
	}
	ids := resolved.Snapshot.ids
	start := sortSearchAfter(ids, afterID)
	for i := start; i < len(ids); i++ {
		id := ids[i]
		if _, skip := resolved.Exclude[id]; skip {
			continue
		}
		if len(pageIDs) == limit {
			hasMore = true
			break
		}
		pageIDs = append(pageIDs, id)
	}
	return pageIDs, hasMore
}

func sortSearchAfter(ids []uint, after uint) int {
	// Binary search by uint IDs without allocating a copy.
	lo, hi := 0, len(ids)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if ids[mid] <= after {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func verifyClientExportTarget(db *gorm.DB, resolved *resolvedClientTarget) *ClientResourceError {
	if resolved.Snapshot == nil {
		return verifyClientIDListExistence(db, resolved.Explicit, "target")
	}
	snap := resolved.Snapshot
	currentChange, err := currentClientChangesID(db)
	if err != nil {
		return clientDBError("export revision", err)
	}
	needVerify := resolved.Total <= clientExportVerifySmall
	snap.mu.Lock()
	if !snap.verifiedOK || snap.verifiedChange != currentChange || snap.verifiedExcludeHash != resolved.ExcludeHash {
		needVerify = true
	}
	snap.mu.Unlock()
	if needVerify {
		effective := effectiveSelectionIDs(snap, resolved.Exclude)
		if ce := verifyClientIDListExistence(db, effective, "target.selectionId"); ce != nil {
			return ce
		}
		snap.mu.Lock()
		snap.verifiedOK = true
		snap.verifiedChange = currentChange
		snap.verifiedExcludeHash = resolved.ExcludeHash
		snap.mu.Unlock()
	}
	return nil
}

func resolveClientTargetFromSession(st *gorm.DB, actorID uint, spec *clientTargetSpec, sess *clientExportSession) (*resolvedClientTarget, *ClientResourceError) {
	if sess.Snapshot != nil {
		if !spec.HasSel || spec.Selection != sess.Snapshot.id {
			return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another frozen selection; restart export from the first page")
		}
		snap := sess.Snapshot
		exclude := make(map[uint]struct{}, len(spec.Excludes))
		for _, id := range spec.Excludes {
			if _, ok := snap.idSet[id]; !ok {
				return nil, &ClientResourceError{Code: "EXCLUDE_OUT_OF_RANGE", Message: "excludeIds contains an id outside the frozen selection", Field: "target.excludeIds", IDs: boundedIDs([]uint{id}, 20)}
			}
			exclude[id] = struct{}{}
		}
		hash := clientRequestHash("target", actorID, "", spec.Canonical, nil)
		if hash != sess.TargetHash {
			return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another target; restart export from the first page")
		}
		excludeHash := clientExclusionHash(exclude)
		if excludeHash != sess.ExcludeHash {
			return nil, clientFieldErr("CURSOR_MISMATCH", "target.excludeIds", "cursor belongs to another exclusion set; restart export from the first page")
		}
		return &resolvedClientTarget{
			Snapshot: snap, Exclude: exclude, ExcludeHash: excludeHash,
			Total: len(snap.ids) - len(exclude), Spec: spec, actorID: actorID,
		}, nil
	}
	hash := clientRequestHash("target", actorID, "", spec.Canonical, nil)
	if hash != sess.TargetHash {
		return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another target; restart export from the first page")
	}
	if !spec.HasIDs || len(spec.Excludes) > 0 {
		return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another target; restart export from the first page")
	}
	ids := append([]uint(nil), spec.IDs...)
	sortUintSlice(ids)
	if clientRequestHash("target", actorID, "", spec.Canonical, nil) != sess.TargetHash || len(ids) != len(sess.ExplicitIDs) {
		return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another target; restart export from the first page")
	}
	for i := range ids {
		if ids[i] != sess.ExplicitIDs[i] {
			return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another target; restart export from the first page")
		}
	}
	return &resolvedClientTarget{Explicit: ids, Total: len(ids), Spec: spec, actorID: actorID}, nil
}

func sortUintSlice(ids []uint) {
	// simple insertion sort; explicit export targets are bounded to <=100 ids.
	for i := 1; i < len(ids); i++ {
		v := ids[i]
		j := i - 1
		for j >= 0 && ids[j] > v {
			ids[j+1] = ids[j]
			j--
		}
		ids[j+1] = v
	}
}
