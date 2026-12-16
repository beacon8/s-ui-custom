package service

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

const (
	clientRuntimeSnapshotTTL      = 300
	clientRuntimeSnapshotLimitMsg = "runtime snapshot capacity reached; refresh or wait for older snapshots to expire"
)

// Package vars (production defaults; tests may lower temporarily) bound stored
// runtime snapshots without touching the independent selection store.
var (
	clientRuntimeSnapshotMaxPer = 8
	clientRuntimeSnapshotMaxAll = 64
	clientRuntimeSnapshotMaxIDs = 500000
)

func isClientRuntimeSort(sort string) bool {
	switch strings.ToLower(strings.TrimSpace(sort)) {
	case "online", "connections", "ips", "speed":
		return true
	}
	return false
}

func clientRuntimeSnapshotStale() *ClientResourceError {
	return clientErr("RUNTIME_SNAPSHOT_STALE", "runtime snapshot is stale or belongs to another query; refresh the first page")
}

type clientRuntimeSnapshotEntry struct {
	ID      uint
	Runtime *ClientRuntime
	SortKey string
}

type clientRuntimeSnapshot struct {
	id              string
	actorID         uint
	generation      uint64
	trackerInstance string
	authRevision    uint64
	filterHash      string
	sort            string
	order           string
	limit           int
	entries         []clientRuntimeSnapshotEntry
	total           int
	counts          ClientOverviewCounts
	changeID        int64
	sampledAt       int64
	createdAt       int64
	expiresAt       int64
	seq             uint64
}

type clientRuntimeSnapshotStore struct {
	mu           sync.Mutex
	byID         map[string]*clientRuntimeSnapshot
	totalEntries int
	nextSeq      uint64
}

var clientRuntimeSnapshots = &clientRuntimeSnapshotStore{byID: map[string]*clientRuntimeSnapshot{}}

func invalidateClientRuntimeSnapshots() {
	clientRuntimeSnapshots.mu.Lock()
	clientRuntimeSnapshots.byID = map[string]*clientRuntimeSnapshot{}
	clientRuntimeSnapshots.totalEntries = 0
	clientRuntimeSnapshots.nextSeq = 0
	clientRuntimeSnapshots.mu.Unlock()
}

func (s *clientRuntimeSnapshotStore) pruneExpiredLocked(now int64) {
	for id, snap := range s.byID {
		if snap.expiresAt <= now {
			s.totalEntries -= len(snap.entries)
			delete(s.byID, id)
		}
	}
}

func (s *clientRuntimeSnapshotStore) lookup(actorID uint, token string, now int64) (*clientRuntimeSnapshot, *ClientResourceError) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, clientRuntimeSnapshotStale()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(now)
	snap, ok := s.byID[token]
	if !ok || snap.expiresAt <= now || snap.actorID != actorID {
		return nil, clientRuntimeSnapshotStale()
	}
	if clientSelections.currentGeneration() != snap.generation {
		return nil, clientRuntimeSnapshotStale()
	}
	return snap, nil
}

func (s *clientRuntimeSnapshotStore) evictOldestActorLocked(actorID uint) bool {
	var victimID string
	var victim *clientRuntimeSnapshot
	for id, snap := range s.byID {
		if snap.actorID != actorID {
			continue
		}
		if victim == nil || snap.seq < victim.seq {
			victimID, victim = id, snap
		}
	}
	if victim == nil {
		return false
	}
	s.totalEntries -= len(victim.entries)
	delete(s.byID, victimID)
	return true
}

func (s *clientRuntimeSnapshotStore) put(snap *clientRuntimeSnapshot, now int64) (string, *ClientResourceError) {
	var rawID [24]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return "", clientErr("INTERNAL", "unable to create runtime snapshot id")
	}
	token := "rts_" + base64.RawURLEncoding.EncodeToString(rawID[:])
	snap.id = token
	s.mu.Lock()
	defer s.mu.Unlock()
	if clientSelections.currentGeneration() != snap.generation {
		return "", clientRuntimeSnapshotStale()
	}
	if len(snap.entries) > clientRuntimeSnapshotMaxIDs {
		return "", &ClientResourceError{Code: "RUNTIME_SNAPSHOT_LIMIT", Message: clientRuntimeSnapshotLimitMsg}
	}
	for {
		s.pruneExpiredLocked(now)
		perActor := 0
		for _, existing := range s.byID {
			if existing.actorID == snap.actorID {
				perActor++
			}
		}
		if perActor < clientRuntimeSnapshotMaxPer && len(s.byID) < clientRuntimeSnapshotMaxAll && s.totalEntries+len(snap.entries) <= clientRuntimeSnapshotMaxIDs {
			break
		}
		if !s.evictOldestActorLocked(snap.actorID) {
			return "", &ClientResourceError{Code: "RUNTIME_SNAPSHOT_LIMIT", Message: clientRuntimeSnapshotLimitMsg}
		}
	}
	s.nextSeq++
	snap.seq = s.nextSeq
	s.byID[token] = snap
	s.totalEntries += len(snap.entries)
	return token, nil
}

func clientRuntimeActorID(db *gorm.DB, actor string) (uint, *ClientResourceError) {
	if strings.TrimSpace(actor) == "" {
		return 0, nil
	}
	id, _, ce := clientResourceActor(db, actor)
	return id, ce
}

func cloneClientRuntimeValue(rt *ClientRuntime) *ClientRuntime {
	if rt == nil {
		return nil
	}
	copied := *rt
	if rt.UpBps != nil {
		v := *rt.UpBps
		copied.UpBps = &v
	}
	if rt.DownBps != nil {
		v := *rt.DownBps
		copied.DownBps = &v
	}
	return &copied
}

type clientRuntimeSnapshotRow struct {
	ID      uint           `gorm:"column:id"`
	Name    string         `gorm:"column:name"`
	SortKey sql.NullString `gorm:"column:sort_key"`
}

type clientRuntimeCandidate struct {
	id      uint
	name    string
	runtime *ClientRuntime
	sortKey string
}

func clientRuntimeSortValue(rt *ClientRuntime, sortName string) (float64, bool) {
	if rt == nil {
		return 0, false
	}
	switch sortName {
	case "online":
		if rt.Online {
			return 1, true
		}
		return 0, true
	case "connections":
		return float64(rt.Connections), true
	case "ips":
		return float64(rt.IPs), true
	case "speed":
		if rt.UpBps == nil || rt.DownBps == nil {
			return 0, false
		}
		return *rt.UpBps + *rt.DownBps, true
	}
	return 0, false
}

func runtimeSortKeyString(rt *ClientRuntime, sortName string) string {
	if v, ok := clientRuntimeSortValue(rt, sortName); ok {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func (s *ClientResourceService) clientRuntimePage(db *gorm.DB, req ClientPageRequest, filter ClientPageFilter, sortName, order string, limit int) (*ClientPageResponse, *ClientResourceError) {
	if order != "asc" && order != "desc" {
		return nil, clientFieldErr("INVALID_SORT", "order", "order must be asc or desc")
	}
	if req.Cursor != "" {
		return nil, clientFieldErr("INVALID_PAGINATION", "cursor", "runtime queries use page and runtimeSnapshot")
	}
	if req.Page < 0 {
		return nil, clientFieldErr("INVALID_PAGINATION", "page", "page must be at least 1")
	}
	page := req.Page
	if page == 0 {
		page = 1
	}
	staticSort := !isClientRuntimeSort(sortName)
	var spec clientSortSpec
	if staticSort {
		var ce *ClientResourceError
		spec, ce = clientPageSortSpec(db, sortName, order)
		if ce != nil {
			return nil, ce
		}
		sortName = spec.name
	} else if sortName != strings.ToLower(strings.TrimSpace(sortName)) {
		sortName = strings.ToLower(strings.TrimSpace(sortName))
	}
	actorID, ce := clientRuntimeActorID(db, req.Actor)
	if ce != nil {
		return nil, ce
	}
	filterHash := clientFilterFingerprint(filter)
	token := strings.TrimSpace(req.RuntimeSnapshot)
	now := clientResourceNow()
	nowUnix := now.Unix()
	nowMs := now.UnixMilli()
	if token != "" {
		snap, ce := clientRuntimeSnapshots.lookup(actorID, token, nowUnix)
		if ce != nil {
			return nil, ce
		}
		if snap.filterHash != filterHash || snap.sort != sortName || snap.order != order || snap.limit != limit {
			return nil, clientRuntimeSnapshotStale()
		}
		view, ok := acquireClientRuntimeIdentityView()
		if !ok || !view.stillValid() || view.tracker.RuntimeInstanceID() != snap.trackerInstance || view.snapshot.Revision() != snap.authRevision {
			return nil, clientRuntimeSnapshotStale()
		}
		resp, ce := renderClientRuntimeSnapshotPage(db, snap, page, limit, token)
		if ce != nil {
			return nil, ce
		}
		if !view.stillValid() || view.tracker.RuntimeInstanceID() != snap.trackerInstance || view.snapshot.Revision() != snap.authRevision || clientSelections.currentGeneration() != snap.generation {
			return nil, clientRuntimeSnapshotStale()
		}
		return resp, nil
	}

	generation := clientSelections.currentGeneration()
	view, ok := acquireClientRuntimeIdentityView()
	if !ok || !view.stillValid() {
		return nil, clientFieldErr("DEPENDENCY_UNAVAILABLE", "state", "runtime query requires a running stable core session index")
	}
	trackerInstance := view.tracker.RuntimeInstanceID()
	authRevision := view.snapshot.Revision()
	if trackerInstance == "" {
		return nil, clientFieldErr("DEPENDENCY_UNAVAILABLE", "state", "runtime query requires a running stable core session index")
	}
	queryFilter := filter
	if queryFilter.State == "online" {
		queryFilter.State = "all"
	}
	var rows []clientRuntimeSnapshotRow
	var counts ClientOverviewCounts
	var changeID int64
	err := withClientSelectionSnapshotRead(db, func(rtx *gorm.DB) error {
		q := clientPageBaseQuery(rtx, queryFilter, nowMs)
		if spec.name == "address" {
			var unbound int64
			if err := clientPageBaseQuery(rtx, queryFilter, nowMs).Where("NOT EXISTS (SELECT 1 FROM client_egress_bindings ceb0 WHERE ceb0.client_id = clients.id)").Count(&unbound).Error; err != nil {
				return clientDBError("runtime address sort precheck", err)
			}
			if unbound > 0 {
				return clientFieldErr("DEPENDENCY_UNAVAILABLE", "sort", "address sorting with mixed or manual routes is not available on this branch; only exclusively bound result sets can be sorted by address")
			}
			q = q.Joins("JOIN client_egress_bindings ceb ON ceb.client_id = clients.id JOIN outbounds ob ON ob.id = ceb.outbound_id")
		}
		sel := "clients.id, COALESCE(clients.name, '') AS name"
		if staticSort {
			sel += ", (" + spec.expr + ") AS sort_key"
			direction := "ASC"
			if order == "desc" {
				direction = "DESC"
			}
			q = q.Order(spec.expr + " " + direction + ", clients.id ASC")
		} else {
			q = q.Order("clients.id ASC")
		}
		if err := q.Select(sel).Limit(clientRuntimeSnapshotMaxIDs + 1).Scan(&rows).Error; err != nil {
			return clientDBError("runtime snapshot rows", err)
		}
		if len(rows) > clientRuntimeSnapshotMaxIDs {
			return &ClientResourceError{Code: "RUNTIME_SNAPSHOT_LIMIT", Message: clientRuntimeSnapshotLimitMsg}
		}
		c, ce := clientPageOverviewCounts(rtx, nowMs)
		if ce != nil {
			return ce
		}
		counts = c
		rev, err := currentClientChangesID(rtx)
		if err != nil {
			return clientDBError("runtime snapshot revision", err)
		}
		changeID = rev
		return nil
	})
	if err != nil {
		if ce, ok := err.(*ClientResourceError); ok {
			return nil, ce
		}
		return nil, clientDBError("runtime snapshot read", err)
	}
	if !view.stillValid() || view.tracker.RuntimeInstanceID() != trackerInstance || view.snapshot.Revision() != authRevision || clientSelections.currentGeneration() != generation {
		return nil, clientFieldErr("DEPENDENCY_UNAVAILABLE", "state", "runtime snapshot authorization changed while reading")
	}
	ids := make([]uint64, 0, len(rows))
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, uint64(row.ID))
		names = append(names, row.Name)
	}
	summary := view.tracker.ClientRuntimeSummarySnapshot(ids, names...)
	if !view.stillValid() || view.tracker.RuntimeInstanceID() != trackerInstance || view.snapshot.Revision() != authRevision || clientSelections.currentGeneration() != generation || !summary.Running || summary.Instance == "" || summary.Instance != trackerInstance {
		return nil, clientFieldErr("DEPENDENCY_UNAVAILABLE", "state", "runtime snapshot authorization changed while reading")
	}
	summaryByID := make(map[uint]core.ClientRuntime, len(summary.Clients))
	for _, entry := range summary.Clients {
		summaryByID[uint(entry.ClientID)] = entry
	}
	candidates := make([]clientRuntimeCandidate, 0, len(rows))
	for _, row := range rows {
		rt := clientRuntimeValueFromSummary(view, summary, summaryByID, row.ID, row.Name)
		if filter.State == "online" && (rt == nil || !rt.Online) {
			continue
		}
		sortKey := ""
		if staticSort {
			sortKey = normalizeClientSortKey(spec.kind, row.SortKey.String)
		} else {
			sortKey = runtimeSortKeyString(rt, sortName)
		}
		candidates = append(candidates, clientRuntimeCandidate{id: row.ID, name: row.Name, runtime: rt, sortKey: sortKey})
	}
	if !staticSort {
		sort.SliceStable(candidates, func(i, j int) bool {
			vi, oki := clientRuntimeSortValue(candidates[i].runtime, sortName)
			vj, okj := clientRuntimeSortValue(candidates[j].runtime, sortName)
			if oki != okj {
				return oki
			}
			if oki && vi != vj {
				if order == "desc" {
					return vi > vj
				}
				return vi < vj
			}
			return candidates[i].id < candidates[j].id
		})
	}
	entries := make([]clientRuntimeSnapshotEntry, 0, len(candidates))
	for _, candidate := range candidates {
		entries = append(entries, clientRuntimeSnapshotEntry{ID: candidate.id, Runtime: candidate.runtime, SortKey: candidate.sortKey})
	}
	snap := &clientRuntimeSnapshot{
		actorID:         actorID,
		generation:      generation,
		trackerInstance: trackerInstance,
		authRevision:    authRevision,
		filterHash:      filterHash,
		sort:            sortName,
		order:           order,
		limit:           limit,
		entries:         entries,
		total:           len(entries),
		counts:          counts,
		changeID:        changeID,
		sampledAt:       nowMs,
		createdAt:       nowUnix,
		expiresAt:       nowUnix + clientRuntimeSnapshotTTL,
	}
	newToken, ce := clientRuntimeSnapshots.put(snap, nowUnix)
	if ce != nil {
		return nil, ce
	}
	return renderClientRuntimeSnapshotPage(db, snap, page, limit, newToken)
}

func clientRuntimeValueFromSummary(view *clientRuntimeIdentityView, summary core.ClientRuntimeSnapshot, byID map[uint]core.ClientRuntime, id uint, name string) *ClientRuntime {
	if id == 0 || name == "" {
		return nil
	}
	authorizedID, ok := view.snapshot.Lookup(name)
	if !ok || authorizedID != uint64(id) {
		return nil
	}
	entry, ok := byID[id]
	if !ok || entry.Ambiguous {
		return nil
	}
	if !summary.ActivityKnown && entry.Connections == 0 {
		return nil
	}
	upBps, downBps := clientRuntimeRates(summary, entry)
	return &ClientRuntime{
		Online:      entry.Online,
		Connections: entry.Connections,
		IPs:         entry.IPCount,
		UpBps:       upBps,
		DownBps:     downBps,
	}
}

func renderClientRuntimeSnapshotPage(db *gorm.DB, snap *clientRuntimeSnapshot, page, limit int, token string) (*ClientPageResponse, *ClientResourceError) {
	offset := 0
	if page > 1 {
		if int64(page-1) > math.MaxInt64/int64(limit) {
			return nil, clientFieldErr("INVALID_PAGINATION", "page", "page is too large")
		}
		offset64 := int64(page-1) * int64(limit)
		if offset64 >= int64(len(snap.entries)) {
			return &ClientPageResponse{
				Items:           []ClientListRow{},
				Total:           int64(snap.total),
				NextCursor:      "",
				SampledAt:       snap.sampledAt,
				RuntimeSnapshot: token,
				Counts:          snap.counts,
			}, nil
		}
		offset = int(offset64)
	}
	end := offset + limit
	if end > len(snap.entries) {
		end = len(snap.entries)
	}
	pageEntries := snap.entries[offset:end]
	ids := make([]uint, 0, len(pageEntries))
	runtimeMap := make(map[uint]*ClientRuntime, len(pageEntries))
	for _, entry := range pageEntries {
		ids = append(ids, entry.ID)
		if entry.Runtime != nil {
			runtimeMap[entry.ID] = cloneClientRuntimeValue(entry.Runtime)
		}
	}
	var orderedRows []clientPageDBRow
	if len(ids) > 0 {
		var rows []clientPageDBRow
		if err := db.Model(&model.Client{}).Select(clientPageSelectColumns).Where("clients.id IN ?", ids).Scan(&rows).Error; err != nil {
			return nil, clientDBError("runtime snapshot page rows", err)
		}
		if len(rows) != len(ids) {
			return nil, clientRuntimeSnapshotStale()
		}
		byID := make(map[uint]clientPageDBRow, len(rows))
		for _, row := range rows {
			byID[row.Id] = row
		}
		orderedRows = make([]clientPageDBRow, 0, len(ids))
		for _, id := range ids {
			row, ok := byID[id]
			if !ok {
				return nil, clientRuntimeSnapshotStale()
			}
			orderedRows = append(orderedRows, row)
		}
	}
	rows, _, _, ce := projectClientRowsUsing(db, orderedRows, runtimeMap, snap.sampledAt, snap.sampledAt)
	if ce != nil {
		return nil, ce
	}
	nextCursor := ""
	if end < len(snap.entries) && len(pageEntries) > 0 {
		last := pageEntries[len(pageEntries)-1]
		nextCursor = encodeClientPageCursor(clientPageCursor{
			Version: 1,
			Filter:  snap.filterHash,
			Sort:    snap.sort,
			Order:   snap.order,
			Key:     last.SortKey,
			ID:      last.ID,
			AtMs:    snap.sampledAt,
		})
	}
	return &ClientPageResponse{
		Items:           rows,
		Total:           int64(snap.total),
		NextCursor:      nextCursor,
		SampledAt:       snap.sampledAt,
		RuntimeSnapshot: token,
		Counts:          snap.counts,
	}, nil
}
