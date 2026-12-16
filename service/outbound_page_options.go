package service

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

const (
	outboundOnlineMaxIDs        = 100
	outboundOptionsDefaultLimit = 50
	outboundOptionsMaxLimit     = 100
	outboundOptionsMaxSelect    = 100
)

// OutboundOnlineRequest asks whether the rows visible on the current page are
// online. Only these ids are read; the response is not the full online list.
type OutboundOnlineRequest struct {
	IDs []uint `json:"ids"`
}

type OutboundOnlineResponse struct {
	Online []uint `json:"online"`
}

// OutboundOptionRow is the credential-free tag projection used by outbound
// editors and detour selectors. Endpoints are included with their own kind.
type OutboundOptionRow struct {
	ID   uint   `json:"id"`
	Kind string `json:"kind"`
	Type string `json:"type"`
	Tag  string `json:"tag"`
}

type OutboundOptionsRequest struct {
	Kind      string
	Q         string
	Limit     int
	Cursor    string
	IDs       []uint
	Tags      []string
	Listening bool
}

type OutboundOptionsResponse struct {
	Items      []OutboundOptionRow `json:"items"`
	NextCursor string              `json:"nextCursor"`
}

type outboundOptionCursor struct {
	Version   int    `json:"v"`
	Kind      string `json:"k"`
	Filter    string `json:"f"`
	LastKind  string `json:"lk"`
	LastID    uint   `json:"li"`
	Listening bool   `json:"lp,omitempty"`
}

type outboundOptionDBRow struct {
	Id   uint   `gorm:"column:id"`
	Type string `gorm:"column:type"`
	Tag  string `gorm:"column:tag"`
}

// OutboundOnlines answers online state for at most one bounded page of ids.
// It deliberately does not call GetOnlines (which copies every online tag and
// merges every connected user) and never enumerates users or all outbounds.
func (o *OutboundService) OutboundOnlines(req OutboundOnlineRequest) (*OutboundOnlineResponse, *ClientResourceError) {
	if len(req.IDs) == 0 {
		return &OutboundOnlineResponse{Online: []uint{}}, nil
	}
	if len(req.IDs) > outboundOnlineMaxIDs {
		return nil, clientFieldErr("INVALID_IDS", "ids", fmt.Sprintf("at most %d ids may be requested", outboundOnlineMaxIDs))
	}
	seen := make(map[uint]bool, len(req.IDs))
	ids := make([]uint, 0, len(req.IDs))
	for _, id := range req.IDs {
		if id == 0 {
			return nil, clientFieldErr("INVALID_IDS", "ids", "ids must be positive integers")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	db := database.GetDB()
	var rows []struct {
		Id  uint
		Tag string
	}
	if err := db.Model(&model.Outbound{}).Select("id, tag").Where("id IN ?", ids).Scan(&rows).Error; err != nil {
		return nil, clientDBError("outbound online ids", err)
	}
	byID := make(map[uint]string, len(rows))
	for _, row := range rows {
		byID[row.Id] = row.Tag
	}
	var index map[string]struct{}
	if len(rows) > 0 {
		// The immutable tag index is published with the online snapshot; only
		// a pointer capture happens under statsMu, then at most one map lookup
		// per requested page id happens outside it.
		statsMu.Lock()
		snapshot := onlineResources
		statsMu.Unlock()
		if snapshot != nil {
			index = snapshot.outboundIndex
		}
	}
	return &OutboundOnlineResponse{Online: outboundOnlineIDs(ids, byID, index)}, nil
}

// outboundOnlineIDs keeps the per-poll work proportional to the bounded page:
// one map lookup per requested id in the published immutable tag set.
func outboundOnlineIDs(ids []uint, byID map[uint]string, index map[string]struct{}) []uint {
	online := make([]uint, 0, len(ids))
	for _, id := range ids {
		tag, ok := byID[id]
		if !ok {
			continue
		}
		if _, on := index[tag]; on {
			online = append(online, id)
		}
	}
	return online
}

func parseOutboundOptionsKind(raw string) (string, *ClientResourceError) {
	kind := strings.ToLower(strings.TrimSpace(raw))
	if kind == "" {
		kind = "all"
	}
	if kind != "all" && kind != "outbound" && kind != "endpoint" {
		return "", clientFieldErr("INVALID_FILTER", "kind", "kind must be outbound, endpoint or all")
	}
	return kind, nil
}

func outboundOptionsFilterFingerprint(q string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(q))))
	return hex.EncodeToString(sum[:8])
}

func encodeOutboundOptionCursor(c outboundOptionCursor) string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeOutboundOptionCursor(raw string) (*outboundOptionCursor, *ClientResourceError) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, clientFieldErr("INVALID_CURSOR", "cursor", "invalid cursor")
	}
	var cursor outboundOptionCursor
	if err := json.Unmarshal(decoded, &cursor); err != nil || cursor.Version != 1 || cursor.LastID == 0 ||
		(cursor.LastKind != "outbound" && cursor.LastKind != "endpoint") {
		return nil, clientFieldErr("INVALID_CURSOR", "cursor", "invalid cursor")
	}
	return &cursor, nil
}

// Filter before projection and pagination so listener options and backfill share the same eligibility.
// Older option JSON may store the port as a decimal string.
func listeningEndpointOptions(query *gorm.DB) *gorm.DB {
	if query.Dialector.Name() == "postgres" {
		const port = `(NULLIF(convert_from(options, 'UTF8'), '')::jsonb -> 'listen_port')`
		const portText = `BTRIM(NULLIF(convert_from(options, 'UTF8'), '')::jsonb ->> 'listen_port')`
		return query.Where(`(jsonb_typeof(` + port + `) = 'number' AND ` + port + ` > '0'::jsonb) OR (jsonb_typeof(` + port + `) = 'string' AND ` + portText + ` ~ '^[0-9]+$' AND REPLACE(` + portText + `, '0', '') <> '')`)
	}
	const text = `CAST(options AS TEXT)`
	const port = `json_extract(` + text + `, '$.listen_port')`
	const portText = `TRIM(` + port + `)`
	return query.Where(`CASE WHEN json_valid(` + text + `) THEN (json_type(` + text + `, '$.listen_port') IN ('integer', 'real') AND ` + port + ` > 0) OR (json_type(` + text + `, '$.listen_port') = 'text' AND ` + portText + ` NOT GLOB '*[^0-9]*' AND REPLACE(` + portText + `, '0', '') <> '') END`)
}

func outboundOptionRows(q string, kind string, listening bool, cursor *outboundOptionCursor, limit int) ([]OutboundOptionRow, bool, *ClientResourceError) {
	db := database.GetDB()
	q = strings.ToLower(strings.TrimSpace(q))
	fetch := func(tableKind string, rowsModel any, afterID uint) ([]outboundOptionDBRow, *ClientResourceError) {
		var rows []outboundOptionDBRow
		query := db.Model(rowsModel).Select("id, type, tag")
		if listening {
			query = listeningEndpointOptions(query)
		}
		if q != "" {
			query = query.Where("LOWER(COALESCE(tag, '')) LIKE ? ESCAPE '!'", "%"+escapeClientLike(q)+"%")
		}
		if afterID > 0 {
			query = query.Where("id > ?", afterID)
		}
		if err := query.Order("id ASC").Limit(limit + 1).Scan(&rows).Error; err != nil {
			return nil, clientDBError(tableKind+" options", err)
		}
		return rows, nil
	}
	toRows := func(kindName string, dbRows []outboundOptionDBRow) []OutboundOptionRow {
		rows := make([]OutboundOptionRow, 0, len(dbRows))
		for _, row := range dbRows {
			rows = append(rows, OutboundOptionRow{ID: row.Id, Kind: kindName, Type: row.Type, Tag: row.Tag})
		}
		return rows
	}
	var outboundRows, endpointRows []OutboundOptionRow
	switch kind {
	case "outbound":
		after := uint(0)
		if cursor != nil && cursor.LastKind == "outbound" {
			after = cursor.LastID
		}
		rows, ce := fetch("outbound", &model.Outbound{}, after)
		if ce != nil {
			return nil, false, ce
		}
		outboundRows = toRows("outbound", rows)
	case "endpoint":
		after := uint(0)
		if cursor != nil && cursor.LastKind == "endpoint" {
			after = cursor.LastID
		}
		rows, ce := fetch("endpoint", &model.Endpoint{}, after)
		if ce != nil {
			return nil, false, ce
		}
		endpointRows = toRows("endpoint", rows)
	default: // all: outbounds first, then endpoints
		if cursor == nil || cursor.LastKind == "outbound" {
			after := uint(0)
			if cursor != nil {
				after = cursor.LastID
			}
			rows, ce := fetch("outbound", &model.Outbound{}, after)
			if ce != nil {
				return nil, false, ce
			}
			outboundRows = toRows("outbound", rows)
		}
		if cursor == nil || cursor.LastKind == "outbound" || cursor.LastKind == "endpoint" {
			after := uint(0)
			if cursor != nil && cursor.LastKind == "endpoint" {
				after = cursor.LastID
			}
			rows, ce := fetch("endpoint", &model.Endpoint{}, after)
			if ce != nil {
				return nil, false, ce
			}
			endpointRows = toRows("endpoint", rows)
		}
	}
	combined := append(outboundRows, endpointRows...)
	hasMore := len(combined) > limit
	if hasMore {
		combined = combined[:limit]
	}
	return combined, hasMore, nil
}

func outboundOptionsBackfill(kind string, listening bool, ids []uint, tags []string) ([]OutboundOptionRow, *ClientResourceError) {
	if len(ids) > outboundOptionsMaxSelect {
		return nil, clientFieldErr("INVALID_IDS", "ids", fmt.Sprintf("at most %d ids may be requested", outboundOptionsMaxSelect))
	}
	if len(tags) > outboundOptionsMaxSelect {
		return nil, clientFieldErr("INVALID_FILTER", "tags", fmt.Sprintf("at most %d tags may be requested", outboundOptionsMaxSelect))
	}
	normalizedIDs := make([]uint, 0, len(ids))
	seenIDs := make(map[uint]bool, len(ids))
	for _, id := range ids {
		if id == 0 {
			return nil, clientFieldErr("INVALID_IDS", "ids", "ids must be positive integers")
		}
		if seenIDs[id] {
			continue
		}
		seenIDs[id] = true
		normalizedIDs = append(normalizedIDs, id)
	}
	normalizedTags := make([]string, 0, len(tags))
	seenTags := make(map[string]bool, len(tags))
	for _, raw := range tags {
		tag := strings.TrimSpace(raw)
		if tag == "" {
			continue
		}
		if seenTags[tag] {
			continue
		}
		seenTags[tag] = true
		normalizedTags = append(normalizedTags, tag)
	}
	items := make([]OutboundOptionRow, 0, len(normalizedIDs)+len(normalizedTags))
	if len(normalizedIDs) == 0 && len(normalizedTags) == 0 {
		return items, nil
	}
	db := database.GetDB()
	type collected struct {
		byID  map[uint]OutboundOptionRow
		byTag map[string][]OutboundOptionRow
	}
	load := func(kindName string, model any) (*collected, *ClientResourceError) {
		res := &collected{byID: map[uint]OutboundOptionRow{}, byTag: map[string][]OutboundOptionRow{}}
		if len(normalizedIDs) == 0 && len(normalizedTags) == 0 {
			return res, nil
		}
		var rows []outboundOptionDBRow
		query := db.Model(model).Select("id, type, tag")
		if listening {
			query = listeningEndpointOptions(query)
		}
		switch {
		case len(normalizedIDs) > 0 && len(normalizedTags) > 0:
			query = query.Where("id IN ? OR tag IN ?", normalizedIDs, normalizedTags)
		case len(normalizedIDs) > 0:
			query = query.Where("id IN ?", normalizedIDs)
		default:
			query = query.Where("tag IN ?", normalizedTags)
		}
		if err := query.Order("id ASC").Scan(&rows).Error; err != nil {
			return nil, clientDBError(kindName+" option backfill", err)
		}
		for _, row := range rows {
			item := OutboundOptionRow{ID: row.Id, Kind: kindName, Type: row.Type, Tag: row.Tag}
			res.byID[row.Id] = item
			res.byTag[row.Tag] = append(res.byTag[row.Tag], item)
		}
		return res, nil
	}
	var outbounds, endpoints *collected
	var ce *ClientResourceError
	if kind != "endpoint" {
		outbounds, ce = load("outbound", &model.Outbound{})
		if ce != nil {
			return nil, ce
		}
	}
	if kind != "outbound" {
		endpoints, ce = load("endpoint", &model.Endpoint{})
		if ce != nil {
			return nil, ce
		}
	}
	seenRows := make(map[string]bool)
	appendRow := func(row OutboundOptionRow) {
		key := row.Kind + ":" + fmt.Sprint(row.ID)
		if seenRows[key] {
			return
		}
		seenRows[key] = true
		items = append(items, row)
	}
	for _, id := range normalizedIDs {
		if outbounds != nil {
			if row, ok := outbounds.byID[id]; ok {
				appendRow(row)
			}
		}
		if endpoints != nil {
			if row, ok := endpoints.byID[id]; ok {
				appendRow(row)
			}
		}
	}
	for _, tag := range normalizedTags {
		if outbounds != nil {
			for _, row := range outbounds.byTag[tag] {
				appendRow(row)
			}
		}
		if endpoints != nil {
			for _, row := range endpoints.byTag[tag] {
				appendRow(row)
			}
		}
	}
	return items, nil
}

// OutboundOptions exposes bounded, credential-free tag options (including
// endpoints) for on-demand search, paging and selected-value backfill. It
// reads only id/type/tag; options and ext never leave the database.
func (o *OutboundService) OutboundOptions(req OutboundOptionsRequest) (*OutboundOptionsResponse, *ClientResourceError) {
	kind, ce := parseOutboundOptionsKind(req.Kind)
	if ce != nil {
		return nil, ce
	}
	if req.Listening && kind != "endpoint" {
		return nil, clientFieldErr("INVALID_FILTER", "listening", "listening requires kind=endpoint")
	}
	if len(req.IDs) > 0 || len(req.Tags) > 0 {
		items, ce := outboundOptionsBackfill(kind, req.Listening, req.IDs, req.Tags)
		if ce != nil {
			return nil, ce
		}
		return &OutboundOptionsResponse{Items: items, NextCursor: ""}, nil
	}
	limit := req.Limit
	if limit == 0 {
		limit = outboundOptionsDefaultLimit
	}
	if limit < 1 || limit > outboundOptionsMaxLimit {
		return nil, clientFieldErr("INVALID_PAGINATION", "limit", fmt.Sprintf("limit must be between 1 and %d", outboundOptionsMaxLimit))
	}
	fingerprint := outboundOptionsFilterFingerprint(req.Q)
	var cursor *outboundOptionCursor
	if req.Cursor != "" {
		cursor, ce = decodeOutboundOptionCursor(req.Cursor)
		if ce != nil {
			return nil, ce
		}
		if cursor.Kind != kind || cursor.Filter != fingerprint || cursor.Listening != req.Listening {
			return nil, clientErr("CURSOR_MISMATCH", "cursor belongs to another options query; restart from the first page")
		}
		if (kind == "outbound" && cursor.LastKind != "outbound") || (kind == "endpoint" && cursor.LastKind != "endpoint") {
			return nil, clientErr("CURSOR_MISMATCH", "cursor belongs to another options query; restart from the first page")
		}
	}
	items, hasMore, ce := outboundOptionRows(req.Q, kind, req.Listening, cursor, limit)
	if ce != nil {
		return nil, ce
	}
	next := ""
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		next = encodeOutboundOptionCursor(outboundOptionCursor{
			Version: 1, Kind: kind, Filter: fingerprint,
			LastKind: last.Kind, LastID: last.ID, Listening: req.Listening,
		})
	}
	return &OutboundOptionsResponse{Items: items, NextCursor: next}, nil
}
