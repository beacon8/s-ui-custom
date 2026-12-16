package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// clientResourceNow is a clock seam for selection/export TTL tests; production
// uses time.Now.
var clientResourceNow = time.Now

const (
	clientSelectionMaxTotalIDs = 500000
	clientExportDefaultLimit   = 100
	clientExportMaxLimit       = 100
	clientExportVerifySmall    = 2000
	clientExportMaxExplicitIDs = 100
)

type ClientSelectionResult struct {
	SelectionID string `json:"selectionId"`
	Count       int    `json:"count"`
	ExpiresAt   int64  `json:"expiresAt"`
}

type clientSelectionSnapshot struct {
	id                  string
	actorID             uint
	ids                 []uint
	idSet               map[uint]struct{}
	filterHash          string
	createdAt           int64
	expiresAt           int64
	createdChange       int64
	verifiedChange      int64
	verifiedExcludeHash string
	verifiedOK          bool
	mu                  sync.Mutex
}

type clientSelectionStore struct {
	mu         sync.Mutex
	byID       map[string]*clientSelectionSnapshot
	totalIDs   int
	generation uint64
}

var clientSelections = &clientSelectionStore{byID: map[string]*clientSelectionSnapshot{}}

// InvalidateClientSelections drops all frozen snapshots. Restore/DB-switch
// hooks must call this so a pre-restore selection can never target different
// client rows after rows are replaced.
func InvalidateClientSelections() {
	clientSelections.mu.Lock()
	clientSelections.byID = map[string]*clientSelectionSnapshot{}
	clientSelections.totalIDs = 0
	clientExportSessions.byID = map[string]*clientExportSession{}
	clientExportSessions.secret = newClientExportCursorSecret()
	clientSelections.generation++
	clientSelections.mu.Unlock()
	invalidateClientRuntimeSnapshots()
}

func (s *clientSelectionStore) currentGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation
}

// withClientSelectionSnapshotRead runs fn in one consistent read snapshot on
// the production database handle: PostgreSQL uses REPEATABLE READ read-only;
// SQLite borrows a production pooled connection, explicitly issues BEGIN
// (deferred default, preserving one WAL snapshot without taking the panel
// write lock) and rolls back once. No new file path or database is opened.
func withClientSelectionSnapshotRead(db *gorm.DB, fn func(tx *gorm.DB) error) (err error) {
	if db.Dialector.Name() == "postgres" {
		tx := db.Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if tx.Error != nil {
			return tx.Error
		}
		defer func() {
			rbErr := tx.Rollback().Error
			if r := recover(); r != nil {
				panic(r)
			}
			if err == nil && rbErr != nil {
				err = rbErr
			}
		}()
		err = fn(tx)
		return err
	}
	ctx := context.Background()
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	defer func() {
		_, rbErr := conn.ExecContext(ctx, "ROLLBACK")
		if r := recover(); r != nil {
			panic(r)
		}
		if err == nil && rbErr != nil {
			err = rbErr
		}
	}()
	snap := db.Session(&gorm.Session{NewDB: true, Context: ctx})
	snap.Statement.ConnPool = conn
	snap.Config.ConnPool = conn
	err = fn(snap)
	return err
}

// clientSelectionAfterGroupChunk is a test seam invoked after each group chunk
// query inside the selection freeze snapshot.
var clientSelectionAfterGroupChunk func(chunkIndex int)

func freezeClientSelectionIDs(db *gorm.DB, filter ClientPageFilter, nowMs int64) ([]uint, *ClientResourceError) {
	if len(filter.Groups) == 0 {
		var ids []uint
		q := clientPageBaseQuery(db, filter, nowMs)
		if err := q.Order("clients.id ASC").Limit(clientSelectionMaxIDs+1).Pluck("clients.id", &ids).Error; err != nil {
			return nil, clientDBError("selection freeze", err)
		}
		if len(ids) > clientSelectionMaxIDs {
			return nil, &ClientResourceError{Code: "SELECTION_TOO_LARGE", Message: fmt.Sprintf("selection matches more than %d clients; narrow the filter", clientSelectionMaxIDs), Field: "filter"}
		}
		return ids, nil
	}
	baseFilter := filter
	baseFilter.Groups = nil
	seen := make(map[uint]struct{})
	chunkIndex := 0
	for start := 0; start < len(filter.Groups); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(filter.Groups) {
			end = len(filter.Groups)
		}
		chunk := filter.Groups[start:end]
		var chunkIDs []uint
		q := clientPageBaseQuery(db, baseFilter, nowMs).Where("COALESCE(clients.\"group\", '') IN ?", chunk)
		if err := q.Order("clients.id ASC").Limit(clientSelectionMaxIDs+1).Pluck("clients.id", &chunkIDs).Error; err != nil {
			return nil, clientDBError("selection freeze groups", err)
		}
		for _, id := range chunkIDs {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				if len(seen) > clientSelectionMaxIDs {
					return nil, &ClientResourceError{Code: "SELECTION_TOO_LARGE", Message: fmt.Sprintf("selection matches more than %d clients; narrow the filter", clientSelectionMaxIDs), Field: "filter"}
				}
			}
		}
		if clientSelectionAfterGroupChunk != nil {
			clientSelectionAfterGroupChunk(chunkIndex)
		}
		chunkIndex++
	}
	ids := make([]uint, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, nil
}

func (s *clientSelectionStore) create(actorID uint, filter ClientPageFilter, _ string, generation uint64) (*ClientSelectionResult, *ClientResourceError) {
	db := database.GetDB()
	norm, ce := normalizeClientPageFilter(filter)
	if ce != nil {
		return nil, ce
	}
	if norm.State == "online" {
		return nil, clientFieldErr("DEPENDENCY_UNAVAILABLE", "filter.state", "online filtering requires the session index (09), which is not connected on this branch")
	}
	nowMs := clientResourceNow().UnixMilli()
	var ids []uint
	var changeID int64
	err := withClientSelectionSnapshotRead(db, func(rtx *gorm.DB) error {
		var ce *ClientResourceError
		ids, ce = freezeClientSelectionIDs(rtx, norm, nowMs)
		if ce != nil {
			return ce
		}
		rev, err := currentClientChangesID(rtx)
		if err != nil {
			return clientDBError("selection revision", err)
		}
		changeID = rev
		return nil
	})
	if err != nil {
		if ce, ok := err.(*ClientResourceError); ok {
			return nil, ce
		}
		return nil, clientDBError("selection snapshot", err)
	}
	idSet := make(map[uint]struct{}, len(ids))
	for _, id := range ids {
		idSet[id] = struct{}{}
	}
	var rawID [24]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return nil, clientErr("INTERNAL", "unable to create selection id")
	}
	selectionID := "sel_" + base64.RawURLEncoding.EncodeToString(rawID[:])
	now := clientResourceNow().Unix()
	snap := &clientSelectionSnapshot{
		id: selectionID, actorID: actorID, ids: ids, idSet: idSet,
		filterHash: clientFilterFingerprint(norm),
		createdAt:  now, expiresAt: now + clientSelectionTTL, createdChange: changeID,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != generation {
		return nil, clientFieldErr("SELECTION_EXPIRED", "filter", "selection was invalidated before publication; confirm the selection again")
	}
	s.pruneExpiredLocked(now)
	perActor := 0
	for _, existing := range s.byID {
		if existing.actorID == actorID {
			perActor++
		}
	}
	if perActor >= clientSelectionMaxPer {
		return nil, &ClientResourceError{Code: "SELECTION_LIMIT", Message: "too many active selections for this administrator; confirm or wait for older snapshots to expire"}
	}
	if len(s.byID) >= clientSelectionMaxAll || s.totalIDs+len(ids) > clientSelectionMaxTotalIDs {
		return nil, &ClientResourceError{Code: "SELECTION_LIMIT", Message: "selection snapshot capacity reached; wait for older snapshots to expire"}
	}
	s.byID[selectionID] = snap
	s.totalIDs += len(ids)
	return &ClientSelectionResult{SelectionID: selectionID, Count: len(ids), ExpiresAt: snap.expiresAt}, nil
}

// createFrozen publishes a selection whose stable IDs were already frozen by a
// valid runtime page snapshot; it performs no full-table scan and checks the
// restore generation before publication.
func (s *clientSelectionStore) createFrozen(actorID uint, filter ClientPageFilter, ids []uint, changeID int64, generation uint64) (*ClientSelectionResult, *ClientResourceError) {
	idSet := make(map[uint]struct{}, len(ids))
	copied := make([]uint, 0, len(ids))
	for _, id := range ids {
		if id == 0 {
			continue
		}
		if _, exists := idSet[id]; exists {
			continue
		}
		idSet[id] = struct{}{}
		copied = append(copied, id)
	}
	sort.Slice(copied, func(i, j int) bool { return copied[i] < copied[j] })
	var rawID [24]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return nil, clientErr("INTERNAL", "unable to create selection id")
	}
	selectionID := "sel_" + base64.RawURLEncoding.EncodeToString(rawID[:])
	now := clientResourceNow().Unix()
	snap := &clientSelectionSnapshot{
		id: selectionID, actorID: actorID, ids: copied, idSet: idSet,
		filterHash: clientFilterFingerprint(filter),
		createdAt:  now, expiresAt: now + clientSelectionTTL, createdChange: changeID,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != generation {
		return nil, clientRuntimeSnapshotStale()
	}
	s.pruneExpiredLocked(now)
	perActor := 0
	for _, existing := range s.byID {
		if existing.actorID == actorID {
			perActor++
		}
	}
	if perActor >= clientSelectionMaxPer {
		return nil, &ClientResourceError{Code: "SELECTION_LIMIT", Message: "too many active selections for this administrator; confirm or wait for older snapshots to expire"}
	}
	if len(s.byID) >= clientSelectionMaxAll || s.totalIDs+len(copied) > clientSelectionMaxTotalIDs {
		return nil, &ClientResourceError{Code: "SELECTION_LIMIT", Message: "selection snapshot capacity reached; wait for older snapshots to expire"}
	}
	s.byID[selectionID] = snap
	s.totalIDs += len(copied)
	return &ClientSelectionResult{SelectionID: selectionID, Count: len(copied), ExpiresAt: snap.expiresAt}, nil
}

func (s *clientSelectionStore) lookup(actorID uint, selectionID string) (*clientSelectionSnapshot, *ClientResourceError) {
	selectionID = strings.TrimSpace(selectionID)
	if selectionID == "" {
		return nil, clientFieldErr("INVALID_TARGET", "target.selectionId", "selectionId is required")
	}
	now := clientResourceNow().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, ok := s.byID[selectionID]
	if !ok {
		s.pruneExpiredLocked(now)
		return nil, &ClientResourceError{Code: "SELECTION_NOT_FOUND", Message: "selection snapshot was not found, expired or lost after restart; confirm the selection again", Field: "target.selectionId"}
	}
	if snap.expiresAt <= now {
		s.pruneExpiredLocked(now)
		if current, still := s.byID[selectionID]; still && current == snap && !clientExportSessions.snapshotInUseLocked(selectionID) {
			s.totalIDs -= len(snap.ids)
			delete(s.byID, selectionID)
		}
		return nil, &ClientResourceError{Code: "SELECTION_EXPIRED", Message: "selection snapshot expired; confirm the selection again", Field: "target.selectionId"}
	}
	s.pruneExpiredLocked(now)
	if snap.actorID != actorID {
		return nil, &ClientResourceError{Code: "SELECTION_FORBIDDEN", Message: "selection snapshot belongs to another administrator", Field: "target.selectionId"}
	}
	return snap, nil
}

func (s *ClientResourceService) CreateClientSelection(raw json.RawMessage, actor string) (*ClientSelectionResult, *ClientResourceError) {
	generation := clientSelections.currentGeneration()
	fields, ce := parseClientObject(raw)
	if ce != nil {
		return nil, ce
	}
	runtimeSnapshotToken := ""
	for key := range fields {
		switch key {
		case "filter":
		case "runtimeSnapshot":
			if ce := rejectNullField("runtimeSnapshot", fields[key]); ce != nil {
				return nil, ce
			}
			var token string
			if err := json.Unmarshal(fields[key], &token); err != nil || strings.TrimSpace(token) == "" {
				return nil, clientFieldErr("BAD_REQUEST", "runtimeSnapshot", "runtimeSnapshot must be a non-empty string")
			}
			runtimeSnapshotToken = strings.TrimSpace(token)
		default:
			return nil, clientFieldErr("BAD_REQUEST", key, "only filter and runtimeSnapshot are accepted; pagination and sorting are not part of selection")
		}
	}
	rawFilter, ok := fields["filter"]
	if !ok {
		return nil, clientFieldErr("BAD_REQUEST", "filter", "filter is required")
	}
	if ce := rejectNullField("filter", rawFilter); ce != nil {
		return nil, ce
	}
	trimmed := bytes.TrimSpace(rawFilter)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, clientFieldErr("BAD_REQUEST", "filter", "filter must be an object")
	}
	var fmap map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fmap); err != nil {
		return nil, clientFieldErr("BAD_REQUEST", "filter", "filter must be an object")
	}
	var filter ClientPageFilter
	hasGroup := false
	hasGroups := false
	for key, val := range fmap {
		switch key {
		case "groups":
			if ce := rejectNullField("filter.groups", val); ce != nil {
				return nil, ce
			}
			trimmed := bytes.TrimSpace(val)
			if len(trimmed) == 0 || trimmed[0] != '[' {
				return nil, clientFieldErr("INVALID_FILTER", "filter.groups", "filter.groups must be a non-empty array of unique strings")
			}
			var rawItems []json.RawMessage
			if err := json.Unmarshal(trimmed, &rawItems); err != nil || len(rawItems) == 0 {
				return nil, clientFieldErr("INVALID_FILTER", "filter.groups", "filter.groups must be a non-empty array of unique strings")
			}
			seen := make(map[string]bool, len(rawItems))
			groups := make([]string, 0, len(rawItems))
			for _, item := range rawItems {
				if ce := rejectNullField("filter.groups", item); ce != nil {
					return nil, ce
				}
				var g string
				if err := json.Unmarshal(item, &g); err != nil {
					return nil, clientFieldErr("INVALID_FILTER", "filter.groups", "filter.groups elements must be strings")
				}
				if seen[g] {
					return nil, clientFieldErr("INVALID_FILTER", "filter.groups", "filter.groups must not contain duplicates")
				}
				seen[g] = true
				groups = append(groups, g)
			}
			filter.Groups = groups
			hasGroups = true
		case "q", "match", "text", "state", "usage":
			if ce := rejectNullField("filter."+key, val); ce != nil {
				return nil, ce
			}
			var s string
			if err := json.Unmarshal(val, &s); err != nil {
				return nil, clientFieldErr("INVALID_FILTER", "filter."+key, "filter values must be strings")
			}
			switch key {
			case "q":
				filter.Q = s
			case "match":
				filter.Match = s
			case "text":
				filter.Text = s
			case "state":
				filter.State = s
			case "usage":
				filter.Usage = s
			}
		case "group":
			if ce := rejectNullField("filter.group", val); ce != nil {
				return nil, ce
			}
			var s string
			if err := json.Unmarshal(val, &s); err != nil {
				return nil, clientFieldErr("INVALID_FILTER", "filter.group", "filter.group must be a string")
			}
			filter.Group = &s
			hasGroup = true
		default:
			return nil, clientFieldErr("INVALID_FILTER", "filter."+key, "only page filter conditions are accepted in selection")
		}
	}
	if hasGroup && hasGroups {
		return nil, clientFieldErr("INVALID_FILTER", "filter.groups", "filter.group and filter.groups are mutually exclusive")
	}
	if ce := func() *ClientResourceError {
		_, ce := normalizeClientPageFilter(filter)
		return ce
	}(); ce != nil {
		return nil, ce
	}
	if runtimeSnapshotToken != "" || strings.EqualFold(strings.TrimSpace(filter.State), "online") {
		db := database.GetDB()
		actorID, _, ce := clientResourceActor(db, actor)
		if ce != nil {
			return nil, ce
		}
		if runtimeSnapshotToken == "" {
			if _, ok := acquireClientRuntimeIdentityView(); !ok {
				return nil, clientFieldErr("DEPENDENCY_UNAVAILABLE", "filter.state", "online filtering requires a running stable core session index")
			}
			return nil, clientRuntimeSnapshotStale()
		}
		norm, ce := normalizeClientPageFilter(filter)
		if ce != nil {
			return nil, ce
		}
		now := clientResourceNow().Unix()
		snap, ce := clientRuntimeSnapshots.lookup(actorID, runtimeSnapshotToken, now)
		if ce != nil {
			return nil, ce
		}
		if snap.filterHash != clientFilterFingerprint(norm) {
			return nil, clientRuntimeSnapshotStale()
		}
		view, ok := acquireClientRuntimeIdentityView()
		if !ok || !view.stillValid() || view.tracker.RuntimeInstanceID() != snap.trackerInstance || view.snapshot.Revision() != snap.authRevision {
			return nil, clientRuntimeSnapshotStale()
		}
		ids := make([]uint, 0, len(snap.entries))
		for _, entry := range snap.entries {
			ids = append(ids, entry.ID)
		}
		return clientSelections.createFrozen(actorID, norm, ids, snap.changeID, generation)
	}
	db := database.GetDB()
	actorID, canonicalActor, ce := clientResourceActor(db, actor)
	if ce != nil {
		return nil, ce
	}
	return clientSelections.create(actorID, filter, canonicalActor, generation)
}

// ---- target parsing and resolution --------------------------------------

type clientTargetSpec struct {
	Raw       json.RawMessage
	HasIDs    bool
	IDs       []uint
	HasSel    bool
	Selection string
	Excludes  []uint
	Canonical any
}

func parseClientTarget(raw json.RawMessage) (*clientTargetSpec, *ClientResourceError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, clientFieldErr("INVALID_TARGET", "target", "target is required")
	}
	if trimmed[0] != '{' {
		return nil, clientFieldErr("INVALID_TARGET", "target", "target must be an object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, clientFieldErr("INVALID_TARGET", "target", "target must be an object")
	}
	spec := &clientTargetSpec{Raw: raw}
	for key, val := range fields {
		switch key {
		case "ids":
			if ce := rejectNullField("target.ids", val); ce != nil {
				return nil, ce
			}
			ids, ce := parseClientIDArray("target.ids", val)
			if ce != nil {
				return nil, ce
			}
			if len(ids) == 0 {
				return nil, clientFieldErr("INVALID_TARGET", "target.ids", "target.ids must not be empty")
			}
			spec.HasIDs = true
			spec.IDs = ids
		case "selectionId":
			if ce := rejectNullField("target.selectionId", val); ce != nil {
				return nil, ce
			}
			var s string
			if err := json.Unmarshal(val, &s); err != nil || strings.TrimSpace(s) == "" {
				return nil, clientFieldErr("INVALID_TARGET", "target.selectionId", "target.selectionId must be a non-empty string")
			}
			spec.HasSel = true
			spec.Selection = strings.TrimSpace(s)
		case "excludeIds":
			if ce := rejectNullField("target.excludeIds", val); ce != nil {
				return nil, ce
			}
			ids, ce := parseClientIDArray("target.excludeIds", val)
			if ce != nil {
				return nil, ce
			}
			spec.Excludes = ids
		default:
			return nil, clientFieldErr("INVALID_TARGET", "target."+key, "unknown target field")
		}
	}
	if spec.HasIDs && spec.HasSel {
		return nil, clientFieldErr("INVALID_TARGET", "target", "target.ids and target.selectionId are mutually exclusive")
	}
	if !spec.HasIDs && !spec.HasSel {
		return nil, clientFieldErr("INVALID_TARGET", "target", "target must contain ids or selectionId")
	}
	if spec.HasIDs && len(spec.Excludes) > 0 {
		return nil, clientFieldErr("INVALID_TARGET", "target.excludeIds", "excludeIds is only valid with a selection snapshot")
	}
	canonical, err := canonicalClientJSON(trimmed)
	if err != nil {
		return nil, clientFieldErr("INVALID_TARGET", "target", "target is not valid JSON")
	}
	spec.Canonical = canonical
	return spec, nil
}

func parseClientIDArray(field string, raw json.RawMessage) ([]uint, *ClientResourceError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, clientFieldErr("INVALID_TARGET", field, field+" must be an array of positive integers")
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawItems); err != nil {
		return nil, clientFieldErr("INVALID_TARGET", field, field+" must be an array of positive integers")
	}
	seen := map[uint]bool{}
	out := make([]uint, 0, len(rawItems))
	for _, item := range rawItems {
		id, ce := parseClientUintField(field, item)
		if ce != nil {
			return nil, clientFieldErr("INVALID_TARGET", field, field+" must contain positive integers")
		}
		if seen[id] {
			return nil, clientFieldErr("INVALID_TARGET", field, field+" must not contain duplicate ids")
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

type resolvedClientTarget struct {
	Explicit    []uint
	Snapshot    *clientSelectionSnapshot
	Exclude     map[uint]struct{}
	ExcludeHash string
	Total       int
	Spec        *clientTargetSpec
	actorID     uint
}

func resolveClientTarget(db *gorm.DB, actorID uint, spec *clientTargetSpec, requireNonEmpty bool) (*resolvedClientTarget, *ClientResourceError) {
	res := &resolvedClientTarget{Spec: spec, actorID: actorID}
	if spec.HasIDs {
		ids := append([]uint(nil), spec.IDs...)
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		res.Explicit = ids
		res.Total = len(ids)
		if requireNonEmpty && res.Total == 0 {
			return nil, clientErr("EMPTY_TARGET", "target matched no clients")
		}
		return res, nil
	}
	snap, ce := clientSelections.lookup(actorID, spec.Selection)
	if ce != nil {
		return nil, ce
	}
	exclude := make(map[uint]struct{}, len(spec.Excludes))
	for _, id := range spec.Excludes {
		if _, ok := snap.idSet[id]; !ok {
			return nil, &ClientResourceError{Code: "EXCLUDE_OUT_OF_RANGE", Message: "excludeIds contains an id outside the frozen selection", Field: "target.excludeIds", IDs: boundedIDs([]uint{id}, 20)}
		}
		exclude[id] = struct{}{}
	}
	total := len(snap.ids) - len(exclude)
	res.Snapshot = snap
	res.Exclude = exclude
	res.ExcludeHash = clientExclusionHash(exclude)
	res.Total = total
	if requireNonEmpty && total == 0 {
		return nil, clientErr("EMPTY_TARGET", "target matched no clients after exclusions")
	}
	return res, nil
}

func boundedIDs(ids []uint, max int) []uint {
	if len(ids) <= max {
		return append([]uint(nil), ids...)
	}
	return append([]uint(nil), ids[:max]...)
}

func verifyClientIDListExistence(db *gorm.DB, ids []uint, field string) *ClientResourceError {
	if len(ids) == 0 {
		return nil
	}
	missing := make([]uint, 0, 8)
	missingCount := 0
	for start := 0; start < len(ids); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		var found []uint
		if err := db.Model(&model.Client{}).Where("id IN ?", chunk).Pluck("id", &found).Error; err != nil {
			return clientDBError("target existence", err)
		}
		foundSet := make(map[uint]bool, len(found))
		for _, id := range found {
			foundSet[id] = true
		}
		for _, id := range chunk {
			if !foundSet[id] {
				missingCount++
				if len(missing) < 20 {
					missing = append(missing, id)
				}
			}
		}
	}
	if missingCount > 0 {
		if field == "" {
			field = "target"
		}
		return &ClientResourceError{
			Code: "TARGET_MISSING", Field: field,
			Message: fmt.Sprintf("%d target client(s) no longer exist; confirm the selection again", missingCount),
			IDs:     missing,
			Details: map[string]any{"missingCount": missingCount, "sampleIds": missing},
		}
	}
	return nil
}

func clientExclusionHash(exclude map[uint]struct{}) string {
	if len(exclude) == 0 {
		return ""
	}
	ids := make([]uint, 0, len(exclude))
	for id := range exclude {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	raw, _ := json.Marshal(ids)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func effectiveSelectionIDs(snap *clientSelectionSnapshot, exclude map[uint]struct{}) []uint {
	out := make([]uint, 0, len(snap.ids)-len(exclude))
	for _, id := range snap.ids {
		if _, skip := exclude[id]; skip {
			continue
		}
		out = append(out, id)
	}
	return out
}

// allIDs returns the sorted effective ids for a batch execution (one copy, not
// per page).
func (t *resolvedClientTarget) allIDs() []uint {
	if t.Snapshot == nil {
		return t.Explicit
	}
	out := make([]uint, 0, t.Total)
	for _, id := range t.Snapshot.ids {
		if _, skip := t.Exclude[id]; skip {
			continue
		}
		out = append(out, id)
	}
	return out
}

func (t *resolvedClientTarget) targetHash(actorID uint) string {
	return clientRequestHash("target", actorID, "", t.Spec.Canonical, nil)
}

// ---- export ---------------------------------------------------------------

type ClientExportItem struct {
	ID              uint            `json:"id"`
	Name            string          `json:"name"`
	Links           json.RawMessage `json:"links"`
	OutboundAddress OutboundAddress `json:"outboundAddress"`
}

type ClientExportResponse struct {
	Items      []ClientExportItem `json:"items"`
	Total      int                `json:"total"`
	NextCursor string             `json:"nextCursor"`
}

func (s *ClientResourceService) ClientExport(raw json.RawMessage, actor, hostname string) (*ClientExportResponse, *ClientResourceError) {
	generation := clientSelections.currentGeneration()
	fields, ce := parseClientObject(raw)
	if ce != nil {
		return nil, ce
	}
	for key := range fields {
		if key != "target" && key != "limit" && key != "cursor" {
			return nil, clientFieldErr("BAD_REQUEST", key, "unknown export request field")
		}
	}
	limit := clientExportDefaultLimit
	if rawLimit, ok := fields["limit"]; ok {
		n, ce := parseClientIntField("limit", rawLimit, 32)
		if ce != nil {
			return nil, ce
		}
		if n < 1 || n > clientExportMaxLimit {
			return nil, clientFieldErr("INVALID_PAGINATION", "limit", "limit must be between 1 and 100")
		}
		limit = int(n)
	}
	rawTarget, ok := fields["target"]
	if !ok {
		return nil, clientFieldErr("INVALID_TARGET", "target", "target is required")
	}
	spec, ce := parseClientTarget(rawTarget)
	if ce != nil {
		return nil, ce
	}
	if spec.HasIDs && len(spec.IDs) > clientExportMaxExplicitIDs {
		return nil, clientFieldErr("EXPORT_LIMIT", "target.ids", "explicit export target ids may contain at most 100 ids per request")
	}
	db := database.GetDB()
	actorID, _, ce := clientResourceActor(db, actor)
	if ce != nil {
		return nil, ce
	}
	hash := clientRequestHash("target", actorID, "", spec.Canonical, nil)
	cursorRaw := ""
	if rawCursor, ok := fields["cursor"]; ok {
		if ce := rejectNullField("cursor", rawCursor); ce != nil {
			return nil, ce
		}
		var cur string
		if err := json.Unmarshal(rawCursor, &cur); err != nil {
			return nil, clientFieldErr("INVALID_CURSOR", "cursor", "cursor must be a string")
		}
		cursorRaw = strings.TrimSpace(cur)
	}
	now := clientResourceNow().Unix()
	var resolved *resolvedClientTarget
	var session *clientExportSession
	var cursorAnchor uint
	continuation := cursorRaw != ""
	if continuation {
		cur, ce := clientExportSessions.parseCursor(cursorRaw)
		if ce != nil {
			return nil, ce
		}
		if cur.ActorID != actorID {
			return nil, clientFieldErr("SELECTION_FORBIDDEN", "target", "cursor belongs to another administrator")
		}
		if spec.HasIDs && cur.Target != hash {
			return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another target; restart export from the first page")
		}
		session, ce = clientSelections.lookupExportSession(cur.SessionID, actorID, generation)
		if ce != nil {
			return nil, ce
		}
		if cur.Target != session.TargetHash || cur.ExcludeHash != session.ExcludeHash {
			return nil, clientFieldErr("CURSOR_MISMATCH", "target", "cursor belongs to another target or exclusion set; restart export from the first page")
		}
		resolved, ce = resolveClientTargetFromSession(actorID, hash, spec, session)
		if ce != nil {
			return nil, ce
		}
		if cur.Anchor > session.HighestAnchor {
			return nil, clientFieldErr("CURSOR_MISMATCH", "cursor", "cursor anchor is ahead of the issued page; restart export from the first page")
		}
		cursorAnchor = cur.Anchor
	} else {
		resolved, ce = resolveClientTarget(db, actorID, spec, false)
		if ce != nil {
			return nil, ce
		}
	}
	if ce := verifyClientExportTarget(db, resolved); ce != nil {
		return nil, ce
	}
	pageIDs, hasMore := collectClientExportPage(resolved, cursorAnchor, limit)
	items := make([]ClientExportItem, 0, len(pageIDs))
	nextCursor := ""
	if len(pageIDs) > 0 {
		items, ce = buildClientExportItems(db, pageIDs, hostname)
		if ce != nil {
			return nil, ce
		}
		if len(items) != len(pageIDs) {
			return nil, clientErr("TARGET_MISSING", "a target client disappeared during export; confirm the selection again")
		}
	}
	if clientExportBeforeSessionHook != nil {
		clientExportBeforeSessionHook()
	}
	if hasMore {
		newAnchor := pageIDs[len(pageIDs)-1]
		if continuation {
			if newAnchor <= cursorAnchor {
				return nil, clientFieldErr("CURSOR_MISMATCH", "cursor", "cursor anchor did not advance")
			}
			signed, ce := clientSelections.advanceAndSignExportSession(session, actorID, newAnchor, generation)
			if ce != nil {
				return nil, ce
			}
			nextCursor = signed
		} else {
			sessionID, ce := newClientExportSessionID()
			if ce != nil {
				return nil, ce
			}
			sess := &clientExportSession{
				ID: sessionID, ActorID: actorID, TargetHash: hash, ExcludeHash: resolved.ExcludeHash,
				Snapshot: resolved.Snapshot, StartedAt: now, LastProgressAt: now, Limit: limit, HighestAnchor: newAnchor,
			}
			if resolved.Snapshot == nil {
				sess.ExplicitIDs = append([]uint(nil), resolved.Explicit...)
			}
			signed, ce := clientSelections.createAndSignFirstExportSession(sess, newAnchor, generation)
			if ce != nil {
				return nil, ce
			}
			nextCursor = signed
		}
	} else if continuation {
		if ce := clientSelections.completeExportSession(session, actorID, generation); ce != nil {
			return nil, ce
		}
	} else {
		if ce := clientSelections.verifyExportGenerationAndSnapshot(generation, resolved.Snapshot); ce != nil {
			return nil, ce
		}
	}
	return &ClientExportResponse{Items: items, Total: resolved.Total, NextCursor: nextCursor}, nil
}

func currentClientChangesID(db *gorm.DB) (int64, error) {
	var maxID int64
	err := db.Model(&model.Changes{}).Select("COALESCE(MAX(id), 0)").Scan(&maxID).Error
	return maxID, err
}

func buildClientExportItems(db *gorm.DB, pageIDs []uint, hostname string) ([]ClientExportItem, *ClientResourceError) {
	if len(pageIDs) == 0 {
		return []ClientExportItem{}, nil
	}
	byID := make(map[uint]*model.Client, len(pageIDs))
	for start := 0; start < len(pageIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(pageIDs) {
			end = len(pageIDs)
		}
		var rows []model.Client
		if err := db.Select("id", "name", "config", "remark").Where("id IN ?", pageIDs[start:end]).Find(&rows).Error; err != nil {
			return nil, clientDBError("export clients", err)
		}
		for i := range rows {
			row := rows[i]
			byID[row.Id] = &row
		}
	}
	missing := make([]uint, 0)
	for _, id := range pageIDs {
		if _, ok := byID[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return nil, &ClientResourceError{Code: "TARGET_MISSING", Message: "a target client no longer exists; confirm the selection again", Field: "target", IDs: boundedIDs(missing, 20)}
	}
	inboundsByClient, err := loadInboundsByIDs(db, pageIDs, false)
	if err != nil {
		return nil, clientDBError("export inbounds", err)
	}
	bindings, err := GetBindingByClientIDs(db, pageIDs)
	if err != nil {
		return nil, clientDBError("export bindings", err)
	}
	serverRows := make([]clientPageDBRow, 0, len(pageIDs))
	for _, id := range pageIDs {
		serverRows = append(serverRows, clientPageDBRow{Id: id, Name: byID[id].Name})
	}
	addresses, ce := loadPageOutboundAddresses(db, pageIDs, serverRows, bindings)
	if ce != nil {
		return nil, ce
	}
	remarkPrefix := (&SettingService{}).SubRemarkPrefix(db)
	fallbackHost := hostname
	if fallbackHost == "" {
		fallbackHost = projectionFallbackHostname(db)
	}
	items := make([]ClientExportItem, 0, len(pageIDs))
	for _, id := range pageIDs {
		row := byID[id]
		links := localLinksForClient(row, inboundsByClient[id], fallbackHost, remarkPrefix)
		if links == nil {
			links = []map[string]string{}
		}
		encoded, err := json.Marshal(links)
		if err != nil {
			return nil, clientDBError("export links", err)
		}
		addr, ok := addresses[id]
		if !ok {
			addr = OutboundAddress{Status: OutboundAddressStatusUnbound, Reason: "unbound", RuleIndex: -1}
		}
		items = append(items, ClientExportItem{ID: id, Name: row.Name, Links: encoded, OutboundAddress: addr})
	}
	return items, nil
}
