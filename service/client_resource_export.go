package service

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"

	"gorm.io/gorm"
)

const (
	clientExportCursorVersion      = 2
	clientExportContinuationIdle   = 300
	clientExportMaxDuration        = 7200
	clientExportSessionMaxPerActor = 16
	clientExportSessionMaxAll      = 128
)

// clientExportBeforeSessionHook is a test seam between page construction and
// session/cursor finalization (used to interleave invalidation without sleeps).
var clientExportBeforeSessionHook func()

type clientExportSession struct {
	ID             string
	ActorID        uint
	TargetHash     string
	ExcludeHash    string
	Snapshot       *clientSelectionSnapshot
	ExplicitIDs    []uint
	StartedAt      int64
	LastProgressAt int64
	Limit          int
	HighestAnchor  uint
	Completed      bool
	CompletedAt    int64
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

// clientExportSessions shares clientSelections.mu: selection snapshots and
// their bounded read-only continuation sessions are one lifecycle generation,
// so expiry, capacity reclamation and invalidation are atomic under one lock.
type clientExportSessionStore struct {
	byID   map[string]*clientExportSession
	secret []byte
}

func newClientExportSessionStore() *clientExportSessionStore {
	return &clientExportSessionStore{
		byID:   map[string]*clientExportSession{},
		secret: newClientExportCursorSecret(),
	}
}

func newClientExportCursorSecret() []byte {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("client export cursor secret: " + err.Error())
	}
	return key
}

var clientExportSessions = newClientExportSessionStore()

func (st *clientExportSessionStore) snapshotInUseLocked(selectionID string) bool {
	for _, sess := range st.byID {
		if sess.Snapshot != nil && sess.Snapshot.id == selectionID {
			return true
		}
	}
	return false
}

func exportSessionExpired(sess *clientExportSession, now int64) bool {
	return now-sess.LastProgressAt >= clientExportContinuationIdle || now-sess.StartedAt >= clientExportMaxDuration
}

func (s *clientSelectionStore) pruneExpiredLocked(now int64) {
	for id, sess := range clientExportSessions.byID {
		if exportSessionExpired(sess, now) {
			delete(clientExportSessions.byID, id)
		}
	}
	for id, snap := range s.byID {
		if snap.expiresAt <= now && !clientExportSessions.snapshotInUseLocked(id) {
			s.totalIDs -= len(snap.ids)
			delete(s.byID, id)
		}
	}
	if s.totalIDs < 0 {
		s.totalIDs = 0
	}
}

func (s *clientSelectionStore) releaseSnapshotIfUnusedLocked(snap *clientSelectionSnapshot, now int64) {
	if snap == nil {
		return
	}
	current, ok := s.byID[snap.id]
	if !ok || current != snap {
		return
	}
	if snap.expiresAt <= now && !clientExportSessions.snapshotInUseLocked(snap.id) {
		s.totalIDs -= len(snap.ids)
		delete(s.byID, snap.id)
		if s.totalIDs < 0 {
			s.totalIDs = 0
		}
	}
}

func (s *clientSelectionStore) oldestCompletedSessionLocked(actorID uint, onlyActor bool) *clientExportSession {
	var victim *clientExportSession
	for _, sess := range clientExportSessions.byID {
		if !sess.Completed {
			continue
		}
		if onlyActor && sess.ActorID != actorID {
			continue
		}
		if victim == nil || sess.CompletedAt < victim.CompletedAt || (sess.CompletedAt == victim.CompletedAt && sess.ID < victim.ID) {
			victim = sess
		}
	}
	return victim
}

func (s *clientSelectionStore) createExportSessionLocked(sess *clientExportSession, now int64) *ClientResourceError {
	s.pruneExpiredLocked(now)
	if sess.Snapshot != nil {
		current, ok := s.byID[sess.Snapshot.id]
		if !ok || current != sess.Snapshot || sess.Snapshot.expiresAt <= now {
			return clientFieldErr("SELECTION_EXPIRED", "target.selectionId", "selection is no longer valid; restart export from the first page")
		}
	}
	for {
		perActor, total := 0, len(clientExportSessions.byID)
		for _, existing := range clientExportSessions.byID {
			if existing.ActorID == sess.ActorID {
				perActor++
			}
		}
		if total < clientExportSessionMaxAll && perActor < clientExportSessionMaxPerActor {
			break
		}
		var victim *clientExportSession
		if perActor >= clientExportSessionMaxPerActor {
			victim = s.oldestCompletedSessionLocked(sess.ActorID, true)
		}
		if victim == nil && total >= clientExportSessionMaxAll {
			victim = s.oldestCompletedSessionLocked(sess.ActorID, false)
		}
		if victim == nil {
			return &ClientResourceError{Code: "EXPORT_SESSION_LIMIT", Message: "too many active export continuations; finish or wait for older ones to expire"}
		}
		delete(clientExportSessions.byID, victim.ID)
		s.releaseSnapshotIfUnusedLocked(victim.Snapshot, now)
	}
	clientExportSessions.byID[sess.ID] = sess
	return nil
}

func (st *clientExportSessionStore) signCursorLocked(c clientExportCursor) (string, *ClientResourceError) {
	c.Version = clientExportCursorVersion
	c.Sig = ""
	raw, err := json.Marshal(c)
	if err != nil {
		return "", clientErr("INTERNAL", "unable to encode export cursor")
	}
	mac := hmac.New(sha256.New, st.secret)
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
	clientSelections.mu.Lock()
	key := append([]byte(nil), clientExportSessions.secret...)
	clientSelections.mu.Unlock()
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

func (s *clientSelectionStore) lookupExportSession(id string, actorID uint, generation uint64) (*clientExportSession, *ClientResourceError) {
	now := clientResourceNow().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != generation {
		s.pruneExpiredLocked(now)
		return nil, clientFieldErr("INVALID_CURSOR", "cursor", "cursor was invalidated; restart export from the first page")
	}
	sess, ok := clientExportSessions.byID[id]
	if !ok {
		s.pruneExpiredLocked(now)
		return nil, clientFieldErr("INVALID_CURSOR", "cursor", "cursor is not valid or was invalidated; restart export from the first page")
	}
	if exportSessionExpired(sess, now) {
		delete(clientExportSessions.byID, id)
		s.pruneExpiredLocked(now)
		return nil, clientFieldErr("SELECTION_EXPIRED", "cursor", "export continuation expired; restart export with a fresh selection")
	}
	if sess.ActorID != actorID {
		return nil, clientFieldErr("SELECTION_FORBIDDEN", "target.selectionId", "export continuation belongs to another administrator")
	}
	copied := *sess
	return &copied, nil
}

func (s *clientSelectionStore) createAndSignFirstExportSession(sess *clientExportSession, newAnchor uint, generation uint64) (string, *ClientResourceError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := clientResourceNow().Unix()
	if s.generation != generation {
		return "", clientFieldErr("SELECTION_EXPIRED", "target", "export request was invalidated before publication; restart export from the first page")
	}
	if ce := s.createExportSessionLocked(sess, now); ce != nil {
		if ce.Code != "EXPORT_SESSION_LIMIT" {
			return "", ce
		}
		if reused, rce := s.reuseFirstPageSessionLocked(sess, newAnchor, now); rce != nil {
			return "", rce
		} else if reused != "" {
			return reused, nil
		}
		return "", ce
	}
	signed, ce := clientExportSessions.signCursorLocked(clientExportCursor{
		SessionID: sess.ID, ActorID: sess.ActorID, Target: sess.TargetHash,
		ExcludeHash: sess.ExcludeHash, Anchor: newAnchor,
	})
	if ce != nil {
		delete(clientExportSessions.byID, sess.ID)
		s.releaseSnapshotIfUnusedLocked(sess.Snapshot, now)
		return "", ce
	}
	return signed, nil
}

func (s *clientSelectionStore) reuseFirstPageSessionLocked(spec *clientExportSession, newAnchor uint, now int64) (string, *ClientResourceError) {
	s.pruneExpiredLocked(now)
	var candidate *clientExportSession
	for _, sess := range clientExportSessions.byID {
		if sess.Completed || sess.ActorID != spec.ActorID || sess.TargetHash != spec.TargetHash ||
			sess.ExcludeHash != spec.ExcludeHash || sess.Limit != spec.Limit {
			continue
		}
		if sess.Snapshot != spec.Snapshot {
			continue
		}
		if sess.HighestAnchor < newAnchor {
			continue
		}
		if candidate == nil || sess.StartedAt < candidate.StartedAt || (sess.StartedAt == candidate.StartedAt && sess.ID < candidate.ID) {
			candidate = sess
		}
	}
	if candidate == nil {
		return "", nil
	}
	// Reusing a first-page preview must not extend the existing session's idle
	// or absolute deadline and must not mutate its progress anchor.
	return clientExportSessions.signCursorLocked(clientExportCursor{
		SessionID: candidate.ID, ActorID: candidate.ActorID, Target: candidate.TargetHash,
		ExcludeHash: candidate.ExcludeHash, Anchor: newAnchor,
	})
}

func (s *clientSelectionStore) advanceAndSignExportSession(session *clientExportSession, actorID uint, newAnchor uint, generation uint64) (string, *ClientResourceError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := clientResourceNow().Unix()
	if s.generation != generation {
		s.pruneExpiredLocked(now)
		return "", clientFieldErr("INVALID_CURSOR", "cursor", "cursor was invalidated; restart export from the first page")
	}
	current, ok := clientExportSessions.byID[session.ID]
	if !ok {
		s.pruneExpiredLocked(now)
		return "", clientFieldErr("INVALID_CURSOR", "cursor", "cursor session is no longer active; restart export from the first page")
	}
	if exportSessionExpired(current, now) {
		delete(clientExportSessions.byID, current.ID)
		s.pruneExpiredLocked(now)
		return "", clientFieldErr("SELECTION_EXPIRED", "cursor", "export continuation expired; restart export with a fresh selection")
	}
	if current.ActorID != actorID {
		return "", clientFieldErr("SELECTION_FORBIDDEN", "target", "cursor belongs to another administrator")
	}
	if newAnchor > current.HighestAnchor {
		current.HighestAnchor = newAnchor
		current.LastProgressAt = now
		current.Completed = false
		current.CompletedAt = 0
	}
	return clientExportSessions.signCursorLocked(clientExportCursor{
		SessionID: current.ID, ActorID: current.ActorID, Target: current.TargetHash,
		ExcludeHash: current.ExcludeHash, Anchor: newAnchor,
	})
}

func (s *clientSelectionStore) completeExportSession(session *clientExportSession, actorID uint, generation uint64) *ClientResourceError {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := clientResourceNow().Unix()
	if s.generation != generation {
		s.pruneExpiredLocked(now)
		return clientFieldErr("INVALID_CURSOR", "cursor", "cursor was invalidated; restart export from the first page")
	}
	current, ok := clientExportSessions.byID[session.ID]
	if !ok {
		s.pruneExpiredLocked(now)
		return clientFieldErr("INVALID_CURSOR", "cursor", "cursor session is no longer active; restart export from the first page")
	}
	if exportSessionExpired(current, now) {
		delete(clientExportSessions.byID, current.ID)
		s.pruneExpiredLocked(now)
		return clientFieldErr("SELECTION_EXPIRED", "cursor", "export continuation expired; restart export with a fresh selection")
	}
	if current.ActorID != actorID {
		return clientFieldErr("SELECTION_FORBIDDEN", "target", "cursor belongs to another administrator")
	}
	if !current.Completed {
		current.Completed = true
		current.CompletedAt = now
	}
	return nil
}

func (s *clientSelectionStore) verifyExportGenerationAndSnapshot(generation uint64, snap *clientSelectionSnapshot) *ClientResourceError {
	now := clientResourceNow().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != generation {
		return clientFieldErr("SELECTION_EXPIRED", "target", "export request was invalidated before completion; restart export from the first page")
	}
	if snap == nil {
		return nil
	}
	current, ok := s.byID[snap.id]
	if !ok || current != snap || snap.expiresAt <= now {
		return clientFieldErr("SELECTION_EXPIRED", "target.selectionId", "selection is no longer valid; restart export from the first page")
	}
	return nil
}

func collectClientExportPage(resolved *resolvedClientTarget, afterID uint, limit int) ([]uint, bool) {
	pageIDs := make([]uint, 0, limit)
	hasMore := false
	if resolved.Snapshot == nil {
		ids := resolved.Explicit
		start := sort.Search(len(ids), func(i int) bool { return ids[i] > afterID })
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
	start := sort.Search(len(ids), func(i int) bool { return ids[i] > afterID })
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

func resolveClientTargetFromSession(actorID uint, targetHash string, spec *clientTargetSpec, sess *clientExportSession) (*resolvedClientTarget, *ClientResourceError) {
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
		if targetHash != sess.TargetHash {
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
	if targetHash != sess.TargetHash {
		return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another target; restart export from the first page")
	}
	if !spec.HasIDs || len(spec.Excludes) > 0 {
		return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another target; restart export from the first page")
	}
	ids := append([]uint(nil), spec.IDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if len(ids) != len(sess.ExplicitIDs) {
		return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another target; restart export from the first page")
	}
	for i := range ids {
		if ids[i] != sess.ExplicitIDs[i] {
			return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another target; restart export from the first page")
		}
	}
	return &resolvedClientTarget{Explicit: ids, Total: len(ids), Spec: spec, actorID: actorID}, nil
}
