package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

const (
	outboundPageDefaultLimit   = 50
	outboundPageMaxLimit       = 100
	outboundPageMaxBatchRows   = 200
	outboundPageMaxTermsPerRow = 32
	outboundSelectionMaxRows   = 100000
)

type OutboundPageFilter struct {
	Q     string `json:"q,omitempty"`
	Batch string `json:"batch,omitempty"`
}

type OutboundPageRequest struct {
	Limit  int
	Page   int
	Cursor string
	Sort   string
	Order  string
	Rev    string
	Filter OutboundPageFilter
}

// OutboundListRow is the bounded projection sent for list pages and
// selections. It deliberately carries only display fields: credentials and
// protocol options are loaded on demand from OutboundDetail.
type OutboundListRow struct {
	ID         uint   `json:"id"`
	Type       string `json:"type"`
	Tag        string `json:"tag"`
	Server     string `json:"server,omitempty"`
	ServerPort any    `json:"server_port,omitempty"`
	TLS        *bool  `json:"tls,omitempty"`
}

type OutboundPageCounts struct {
	Total              int64 `json:"total"`
	Testable           int64 `json:"testable"`
	Selectable         int64 `json:"selectable"`
	FilteredTestable   int64 `json:"filteredTestable"`
	FilteredSelectable int64 `json:"filteredSelectable"`
}

type OutboundPageResponse struct {
	Items      []OutboundListRow  `json:"items"`
	Total      int64              `json:"total"`
	NextCursor string             `json:"nextCursor"`
	Counts     OutboundPageCounts `json:"counts"`
	Revision   string             `json:"revision"`
	Unchanged  bool               `json:"unchanged,omitempty"`
}

type OutboundSelectionRequest struct {
	Scope string `json:"scope"`
	Q     string `json:"q,omitempty"`
	Batch string `json:"batch,omitempty"`
}

type OutboundSelectionResponse struct {
	Scope    string            `json:"scope"`
	Items    []OutboundListRow `json:"items"`
	Total    int64             `json:"total"`
	Revision string            `json:"revision"`
}

type outboundNormalizedFilter struct {
	Q     string     `json:"q,omitempty"`
	Batch [][]string `json:"batch,omitempty"`
}

type outboundSQLFields struct {
	server     string
	port       string
	tlsPresent string
	tlsEnabled string
}

type outboundSortSpec struct {
	name string
	expr string
	kind string
}

type outboundPageCursor struct {
	Version int    `json:"v"`
	Sort    string `json:"s"`
	Order   string `json:"o"`
	Filter  string `json:"f"`
	Key     string `json:"k"`
	ID      uint   `json:"i"`
}

type outboundPageDBRow struct {
	ID         uint           `gorm:"column:id"`
	Type       string         `gorm:"column:type"`
	Tag        string         `gorm:"column:tag"`
	Server     sql.NullString `gorm:"column:server"`
	ServerPort sql.NullString `gorm:"column:server_port"`
	TLS        sql.NullInt64  `gorm:"column:tls"`
	SortKey    sql.NullString `gorm:"column:sort_key"`
}

type outboundCountRow struct {
	Total      int64 `gorm:"column:total"`
	Testable   int64 `gorm:"column:testable"`
	Selectable int64 `gorm:"column:selectable"`
}

func parseOutboundBatchLines(input string) ([][]string, *ClientResourceError) {
	normalized := strings.ReplaceAll(input, "\r\n", "\n")
	seen := make(map[string]bool)
	rows := make([][]string, 0)
	for _, line := range strings.Split(normalized, "\n") {
		terms := strings.Fields(strings.ToLower(strings.TrimSpace(line)))
		if len(terms) == 0 {
			continue
		}
		if len(terms) > outboundPageMaxTermsPerRow {
			return nil, clientFieldErr("INVALID_FILTER", "batch", fmt.Sprintf("each batch row may contain at most %d terms", outboundPageMaxTermsPerRow))
		}
		key := strings.Join(terms, " ")
		if seen[key] {
			continue
		}
		seen[key] = true
		rows = append(rows, terms)
		if len(rows) > outboundPageMaxBatchRows {
			return nil, clientFieldErr("INVALID_FILTER", "batch", fmt.Sprintf("batch search may contain at most %d rows", outboundPageMaxBatchRows))
		}
	}
	return rows, nil
}

func normalizeOutboundPageFilter(raw OutboundPageFilter) (outboundNormalizedFilter, *ClientResourceError) {
	q := strings.TrimSpace(raw.Q)
	rows, ce := parseOutboundBatchLines(raw.Batch)
	if ce != nil {
		return outboundNormalizedFilter{}, ce
	}
	if q != "" && len(rows) > 0 {
		return outboundNormalizedFilter{}, clientFieldErr("INVALID_FILTER", "batch", "q and batch are mutually exclusive")
	}
	return outboundNormalizedFilter{Q: q, Batch: rows}, nil
}

func outboundFilterFingerprint(filter outboundNormalizedFilter) string {
	raw, _ := json.Marshal(filter)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func outboundPageSQLFields(db *gorm.DB) outboundSQLFields {
	if db.Dialector.Name() == "postgres" {
		jsonValue := func(key string) string {
			return "COALESCE(convert_from(outbounds.options, 'UTF8')::jsonb ->> '" + key + "', '')"
		}
		return outboundSQLFields{
			server:     jsonValue("server"),
			port:       jsonValue("server_port"),
			tlsPresent: "(convert_from(outbounds.options, 'UTF8')::jsonb ? 'tls')",
			tlsEnabled: "COALESCE(LOWER(convert_from(outbounds.options, 'UTF8')::jsonb -> 'tls' ->> 'enabled'), '') IN ('true', '1')",
		}
	}
	jsonValue := func(key string) string {
		return "COALESCE(CAST(json_extract(CAST(outbounds.options AS TEXT), '$." + key + "') AS TEXT), '')"
	}
	return outboundSQLFields{
		server:     jsonValue("server"),
		port:       jsonValue("server_port"),
		tlsPresent: "(json_type(CAST(outbounds.options AS TEXT), '$.tls') IS NOT NULL)",
		tlsEnabled: "COALESCE(json_extract(CAST(outbounds.options AS TEXT), '$.tls.enabled'), '') IN (1, 'true')",
	}
}

func outboundPageTLSExpr(fields outboundSQLFields) string {
	return "CASE WHEN " + fields.tlsPresent + " THEN CASE WHEN " + fields.tlsEnabled + " THEN 1 ELSE 0 END ELSE NULL END"
}

func outboundPageTermsCondition(terms []string, fields outboundSQLFields) (string, []any) {
	cols := []string{
		"LOWER(COALESCE(outbounds.tag, ''))",
		"LOWER(" + fields.server + ")",
		"LOWER(" + fields.port + ")",
	}
	termConds := make([]string, 0, len(terms))
	args := make([]any, 0, len(terms)*len(cols))
	for _, term := range terms {
		pattern := "%" + escapeClientLike(term) + "%"
		parts := make([]string, 0, len(cols))
		for _, col := range cols {
			parts = append(parts, col+" LIKE ? ESCAPE '!'")
			args = append(args, pattern)
		}
		termConds = append(termConds, "("+strings.Join(parts, " OR ")+")")
	}
	return strings.Join(termConds, " AND "), args
}

func applyOutboundPageFilter(q *gorm.DB, filter outboundNormalizedFilter, fields outboundSQLFields) *gorm.DB {
	if len(filter.Batch) > 0 {
		rowConds := make([]string, 0, len(filter.Batch))
		args := make([]any, 0)
		for _, row := range filter.Batch {
			cond, rowArgs := outboundPageTermsCondition(row, fields)
			rowConds = append(rowConds, "("+cond+")")
			args = append(args, rowArgs...)
		}
		return q.Where("("+strings.Join(rowConds, " OR ")+")", args...)
	}
	if strings.TrimSpace(filter.Q) != "" {
		terms := strings.Fields(strings.ToLower(filter.Q))
		cond, args := outboundPageTermsCondition(terms, fields)
		if cond != "" {
			return q.Where("("+cond+")", args...)
		}
	}
	return q
}

func queryOutboundCounts(db *gorm.DB, filter *outboundNormalizedFilter, fields outboundSQLFields) (outboundCountRow, *ClientResourceError) {
	q := db.Model(&model.Outbound{})
	if filter != nil {
		q = applyOutboundPageFilter(q, *filter, fields)
	}
	var row outboundCountRow
	err := q.Select(`COUNT(*) AS total,
		COALESCE(SUM(CASE WHEN LOWER(COALESCE(outbounds.type, '')) <> 'block' THEN 1 ELSE 0 END), 0) AS testable,
		COALESCE(SUM(CASE WHEN LOWER(COALESCE(outbounds.type, '')) IN ('socks', 'http') THEN 1 ELSE 0 END), 0) AS selectable`).
		Scan(&row).Error
	if err != nil {
		return outboundCountRow{}, clientDBError("outbound counts", err)
	}
	return row, nil
}

func outboundPageSortSpec(db *gorm.DB, fields outboundSQLFields, sort, order string) (outboundSortSpec, string, *ClientResourceError) {
	sort = strings.ToLower(strings.TrimSpace(sort))
	if sort == "" {
		sort = "id"
	}
	order = strings.ToLower(strings.TrimSpace(order))
	if order == "" {
		order = "asc"
	}
	if order != "asc" && order != "desc" {
		return outboundSortSpec{}, "", clientFieldErr("INVALID_SORT", "order", "order must be asc or desc")
	}
	switch sort {
	case "id":
		return outboundSortSpec{name: "id", expr: "outbounds.id", kind: "int"}, order, nil
	case "tag":
		return outboundSortSpec{name: "tag", expr: "LOWER(COALESCE(outbounds.tag, ''))", kind: "text"}, order, nil
	case "type":
		return outboundSortSpec{name: "type", expr: "LOWER(COALESCE(outbounds.type, ''))", kind: "text"}, order, nil
	case "server":
		return outboundSortSpec{name: "server", expr: "LOWER(" + fields.server + ")", kind: "text"}, order, nil
	case "server_port":
		if db.Dialector.Name() == "postgres" {
			raw := "TRIM(" + fields.port + ")"
			expr := "CASE WHEN " + raw + " ~ '^[0-9]+$' THEN CAST(" + raw + " AS BIGINT) ELSE 0 END"
			return outboundSortSpec{name: "server_port", expr: expr, kind: "int"}, order, nil
		}
		expr := "COALESCE(CAST(NULLIF(TRIM(" + fields.port + "), '') AS INTEGER), 0)"
		return outboundSortSpec{name: "server_port", expr: expr, kind: "int"}, order, nil
	default:
		return outboundSortSpec{}, "", clientFieldErr("INVALID_SORT", "sort", "sort must be one of id, tag, type, server, server_port")
	}
}

func encodeOutboundPageCursor(cursor outboundPageCursor) string {
	raw, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeOutboundPageCursor(raw string) (*outboundPageCursor, *ClientResourceError) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, clientFieldErr("INVALID_CURSOR", "cursor", "invalid cursor")
	}
	var cursor outboundPageCursor
	if err := json.Unmarshal(decoded, &cursor); err != nil || cursor.Version != 1 || cursor.ID == 0 {
		return nil, clientFieldErr("INVALID_CURSOR", "cursor", "invalid cursor")
	}
	return &cursor, nil
}

func outboundPageBaseRevision(db *gorm.DB) (string, *ClientResourceError) {
	var maxChange int64
	if err := db.Model(&model.Changes{}).Select("COALESCE(MAX(id), 0)").Scan(&maxChange).Error; err != nil {
		return "", clientDBError("outbound revision changes", err)
	}
	var maxID int64
	if err := db.Model(&model.Outbound{}).Select("COALESCE(MAX(id), 0)").Scan(&maxID).Error; err != nil {
		return "", clientDBError("outbound revision max id", err)
	}
	var count int64
	if err := db.Model(&model.Outbound{}).Count(&count).Error; err != nil {
		return "", clientDBError("outbound revision count", err)
	}
	return fmt.Sprintf("o:%d:%d:%d", maxChange, maxID, count), nil
}

func outboundPageRevisionToken(base, sort, order, filterFp string, limit, page int, cursor string) string {
	if cursor != "" {
		page = 0
	}
	return fmt.Sprintf("%s:%s:%s:%s:%d:%d:%s", base, sort, order, filterFp, limit, page, cursor)
}

func outboundRowsFromDB(dbRows []outboundPageDBRow) []OutboundListRow {
	rows := make([]OutboundListRow, 0, len(dbRows))
	for _, r := range dbRows {
		row := OutboundListRow{ID: r.ID, Type: r.Type, Tag: r.Tag}
		if r.Server.Valid && r.Server.String != "" {
			row.Server = r.Server.String
		}
		if r.ServerPort.Valid && strings.TrimSpace(r.ServerPort.String) != "" {
			raw := strings.TrimSpace(r.ServerPort.String)
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
				row.ServerPort = n
			} else {
				row.ServerPort = raw
			}
		}
		if r.TLS.Valid {
			enabled := r.TLS.Int64 != 0
			row.TLS = &enabled
		}
		rows = append(rows, row)
	}
	return rows
}

// OutboundPage returns one bounded server-side page of outbound display rows.
// The legacy full-list APIs stay untouched; this endpoint never reads the full
// table into memory and never returns protocol options or credentials.
func (o *OutboundService) OutboundPage(req OutboundPageRequest) (*OutboundPageResponse, *ClientResourceError) {
	db := database.GetDB()
	filter, ce := normalizeOutboundPageFilter(req.Filter)
	if ce != nil {
		return nil, ce
	}
	limit := req.Limit
	if limit == 0 {
		limit = outboundPageDefaultLimit
	}
	if limit < 1 || limit > outboundPageMaxLimit {
		return nil, clientFieldErr("INVALID_PAGINATION", "limit", fmt.Sprintf("limit must be between 1 and %d", outboundPageMaxLimit))
	}
	if req.Page < 0 {
		return nil, clientFieldErr("INVALID_PAGINATION", "page", "page must be an integer of at least 1")
	}
	if req.Cursor != "" && req.Page > 0 {
		return nil, clientFieldErr("INVALID_PAGINATION", "page", "page and cursor are mutually exclusive")
	}
	page := req.Page
	if page == 0 {
		page = 1
	}
	fields := outboundPageSQLFields(db)
	spec, order, ce := outboundPageSortSpec(db, fields, req.Sort, req.Order)
	if ce != nil {
		return nil, ce
	}
	filterFp := outboundFilterFingerprint(filter)
	var cursor *outboundPageCursor
	if req.Cursor != "" {
		cursor, ce = decodeOutboundPageCursor(req.Cursor)
		if ce != nil {
			return nil, ce
		}
		if cursor.Sort != spec.name || cursor.Order != order || cursor.Filter != filterFp {
			return nil, clientErr("CURSOR_MISMATCH", "cursor belongs to another sort or filter; restart from the first page")
		}
	}
	baseRev, ce := outboundPageBaseRevision(db)
	if ce != nil {
		return nil, ce
	}
	revToken := outboundPageRevisionToken(baseRev, spec.name, order, filterFp, limit, page, req.Cursor)
	if strings.TrimSpace(req.Rev) != "" && req.Rev == revToken {
		return &OutboundPageResponse{
			Items:     []OutboundListRow{},
			Revision:  revToken,
			Unchanged: true,
		}, nil
	}

	filteredCounts, ce := queryOutboundCounts(db, &filter, fields)
	if ce != nil {
		return nil, ce
	}
	var unfilteredCounts outboundCountRow
	if len(filter.Q) == 0 && len(filter.Batch) == 0 {
		unfilteredCounts = filteredCounts
	} else {
		unfilteredCounts, ce = queryOutboundCounts(db, nil, fields)
		if ce != nil {
			return nil, ce
		}
	}
	counts := OutboundPageCounts{
		Total:              unfilteredCounts.Total,
		Testable:           unfilteredCounts.Testable,
		Selectable:         unfilteredCounts.Selectable,
		FilteredTestable:   filteredCounts.Testable,
		FilteredSelectable: filteredCounts.Selectable,
	}

	q := applyOutboundPageFilter(db.Model(&model.Outbound{}), filter, fields)
	if cursor != nil {
		var keyArg any
		if spec.kind == "int" {
			n, err := strconv.ParseInt(cursor.Key, 10, 64)
			if err != nil {
				return nil, clientFieldErr("INVALID_CURSOR", "cursor", "invalid cursor")
			}
			keyArg = n
		} else {
			keyArg = cursor.Key
		}
		op := ">"
		if order == "desc" {
			op = "<"
		}
		cond := fmt.Sprintf("(%s %s ? OR (%s = ? AND outbounds.id > ?))", spec.expr, op, spec.expr)
		q = q.Where(cond, keyArg, keyArg, cursor.ID)
	} else if page > 1 {
		if int64(page-1) > math.MaxInt64/int64(limit) {
			return nil, clientFieldErr("INVALID_PAGINATION", "page", "page is too large")
		}
		offset64 := int64(page-1) * int64(limit)
		if offset64 >= filteredCounts.Total {
			return &OutboundPageResponse{
				Items:      []OutboundListRow{},
				Total:      filteredCounts.Total,
				NextCursor: "",
				Counts:     counts,
				Revision:   revToken,
			}, nil
		}
		q = q.Offset(int(offset64))
	}

	selectColumns := fmt.Sprintf(
		"outbounds.id AS id, COALESCE(outbounds.type, '') AS type, COALESCE(outbounds.tag, '') AS tag, "+
			"%s AS server, %s AS server_port, %s AS tls, CAST((%s) AS TEXT) AS sort_key",
		fields.server, fields.port, outboundPageTLSExpr(fields), spec.expr,
	)
	direction := "ASC"
	if order == "desc" {
		direction = "DESC"
	}
	q = q.Select(selectColumns).Order(spec.expr + " " + direction + ", outbounds.id ASC")
	var dbRows []outboundPageDBRow
	if err := q.Limit(limit + 1).Scan(&dbRows).Error; err != nil {
		return nil, clientDBError("outbound page query", err)
	}
	hasMore := len(dbRows) > limit
	if hasMore {
		dbRows = dbRows[:limit]
	}
	nextCursor := ""
	if hasMore && len(dbRows) > 0 {
		last := dbRows[len(dbRows)-1]
		nextCursor = encodeOutboundPageCursor(outboundPageCursor{
			Version: 1,
			Sort:    spec.name,
			Order:   order,
			Filter:  filterFp,
			Key:     last.SortKey.String,
			ID:      last.ID,
		})
	}
	rows := outboundRowsFromDB(dbRows)
	return &OutboundPageResponse{
		Items:      rows,
		Total:      filteredCounts.Total,
		NextCursor: nextCursor,
		Counts:     counts,
		Revision:   revToken,
	}, nil
}

// OutboundSelection freezes the matching set for an explicit operation in one
// bounded read. Rows inserted later cannot silently join an already applied
// selection because the caller keeps the returned rows.
func (o *OutboundService) OutboundSelection(req OutboundSelectionRequest) (*OutboundSelectionResponse, *ClientResourceError) {
	db := database.GetDB()
	scope := strings.ToLower(strings.TrimSpace(req.Scope))
	if scope != "selectable" && scope != "testable" {
		return nil, clientFieldErr("INVALID_FILTER", "scope", "scope must be selectable or testable")
	}
	filter, ce := normalizeOutboundPageFilter(OutboundPageFilter{Q: req.Q, Batch: req.Batch})
	if ce != nil {
		return nil, ce
	}
	fields := outboundPageSQLFields(db)
	baseRev, ce := outboundPageBaseRevision(db)
	if ce != nil {
		return nil, ce
	}
	q := applyOutboundPageFilter(db.Model(&model.Outbound{}), filter, fields)
	if scope == "selectable" {
		q = q.Where("LOWER(COALESCE(outbounds.type, '')) IN ('socks', 'http')")
	} else {
		q = q.Where("LOWER(COALESCE(outbounds.type, '')) <> 'block'")
	}
	var total int64
	if err := q.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return nil, clientDBError("outbound selection count", err)
	}
	if total > outboundSelectionMaxRows {
		return nil, clientErr("SELECTION_TOO_LARGE", fmt.Sprintf("selection matches %d outbounds; narrow the filter to at most %d", total, outboundSelectionMaxRows))
	}
	selectColumns := fmt.Sprintf(
		"outbounds.id AS id, COALESCE(outbounds.type, '') AS type, COALESCE(outbounds.tag, '') AS tag, "+
			"%s AS server, %s AS server_port, %s AS tls",
		fields.server, fields.port, outboundPageTLSExpr(fields),
	)
	var dbRows []outboundPageDBRow
	if err := q.Select(selectColumns).Order("outbounds.id ASC").Limit(outboundSelectionMaxRows).Scan(&dbRows).Error; err != nil {
		return nil, clientDBError("outbound selection query", err)
	}
	return &OutboundSelectionResponse{
		Scope:    scope,
		Items:    outboundRowsFromDB(dbRows),
		Total:    total,
		Revision: baseRev + ":" + scope + ":" + outboundFilterFingerprint(filter),
	}, nil
}

// OutboundDetail loads one outbound with all of its options on demand for the
// edit dialog. It is authenticated through the same router middleware as the
// page endpoint and is never called during list polling.
func (o *OutboundService) OutboundDetail(id uint) (map[string]interface{}, *ClientResourceError) {
	if id == 0 {
		return nil, clientFieldErr("INVALID_ID", "id", "id must be a positive integer")
	}
	db := database.GetDB()
	var outbound model.Outbound
	if err := db.Model(&model.Outbound{}).Where("id = ?", id).First(&outbound).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, clientErr("NOT_FOUND", "outbound not found")
		}
		return nil, clientDBError("outbound detail", err)
	}
	outData := map[string]interface{}{
		"id":   outbound.Id,
		"type": outbound.Type,
		"tag":  outbound.Tag,
	}
	if outbound.Options != nil {
		var restFields map[string]json.RawMessage
		if err := json.Unmarshal(outbound.Options, &restFields); err != nil {
			return nil, clientErr("INVALID_DATA", "outbound options are invalid")
		}
		for k, v := range restFields {
			outData[k] = v
		}
	}
	return outData, nil
}
