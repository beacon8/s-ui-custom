package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

const (
	clientPageDefaultLimit = 50
	clientPageMaxLimit     = 100
	clientRuntimeMaxIDs    = 100
	clientSelectionMaxIDs  = 100000
	clientSelectionTTL     = 300 // seconds
	clientSelectionMaxPer  = 8
	clientSelectionMaxAll  = 64
)

// ClientPageFilter is the frozen filter contract shared by page and selection.
type ClientPageFilter struct {
	Q      string   `json:"q,omitempty"`
	Match  string   `json:"match,omitempty"`
	Text   string   `json:"text,omitempty"`
	Group  *string  `json:"group,omitempty"`
	Groups []string `json:"groups,omitempty"`
	State  string   `json:"state,omitempty"`
	Usage  string   `json:"usage,omitempty"`
}

type ClientPageRequest struct {
	Limit           int
	Page            int
	Cursor          string
	Sort            string
	Order           string
	Filter          ClientPageFilter
	RuntimeSnapshot string
	Actor           string
}

type ClientRuntime struct {
	Online      bool     `json:"online"`
	Connections int      `json:"connections"`
	IPs         int      `json:"ips"`
	UpBps       *float64 `json:"upBps"`
	DownBps     *float64 `json:"downBps"`
}

type ClientRuntimeRow struct {
	ID        uint           `json:"id"`
	Runtime   *ClientRuntime `json:"runtime"`
	Up        int64          `json:"up"`
	Down      int64          `json:"down"`
	TotalUp   int64          `json:"totalUp"`
	TotalDown int64          `json:"totalDown"`
	OnlineAt  int64          `json:"onlineAt"`
}

type ClientRuntimeResponse struct {
	SampledAt int64              `json:"sampledAt"`
	Items     []ClientRuntimeRow `json:"items"`
}

type ClientOverviewCounts struct {
	Expired  int64 `json:"expired"`
	Expiring int64 `json:"expiring"`
	Quota    int64 `json:"quota"`
}

type ClientListRow struct {
	ID                        uint            `json:"id"`
	Enable                    bool            `json:"enable"`
	Name                      string          `json:"name"`
	Group                     string          `json:"group"`
	Desc                      string          `json:"desc"`
	Remark                    string          `json:"remark"`
	Inbounds                  []uint          `json:"inbounds"`
	Volume                    int64           `json:"volume"`
	Expiry                    int64           `json:"expiry"`
	Up                        int64           `json:"up"`
	Down                      int64           `json:"down"`
	TotalUp                   int64           `json:"totalUp"`
	TotalDown                 int64           `json:"totalDown"`
	CreatedAt                 int64           `json:"createdAt"`
	OnlineAt                  int64           `json:"onlineAt"`
	MaxConns                  int             `json:"maxConns"`
	IPLimit                   int             `json:"ipLimit"`
	UpMbps                    int             `json:"upMbps"`
	DownMbps                  int             `json:"downMbps"`
	DelayStart                bool            `json:"delayStart"`
	AutoReset                 bool            `json:"autoReset"`
	ResetDays                 int             `json:"resetDays"`
	NextReset                 int64           `json:"nextReset"`
	DynamicDownEnabled        bool            `json:"dynamicDownEnabled"`
	DynamicDownThresholdMbps  int             `json:"dynamicDownThresholdMbps"`
	DynamicDownTriggerSeconds int             `json:"dynamicDownTriggerSeconds"`
	DynamicDownLimitMbps      int             `json:"dynamicDownLimitMbps"`
	DynamicDownLimitSeconds   int             `json:"dynamicDownLimitSeconds"`
	DynamicDownActive         bool            `json:"dynamicDownActive"`
	DynamicDownRemaining      int64           `json:"dynamicDownRemaining"`
	EffectiveDownMbps         int             `json:"effectiveDownMbps"`
	OutboundID                *uint           `json:"outboundId"`
	OutboundAddress           OutboundAddress `json:"outboundAddress"`
	Runtime                   *ClientRuntime  `json:"runtime"`
}

type ClientPageResponse struct {
	Items           []ClientListRow      `json:"items"`
	Total           int64                `json:"total"`
	NextCursor      string               `json:"nextCursor"`
	SampledAt       int64                `json:"sampledAt"`
	RuntimeSnapshot string               `json:"runtimeSnapshot,omitempty"`
	Counts          ClientOverviewCounts `json:"counts"`
}

type ClientBootstrap struct {
	Revision      string `json:"revision"`
	Maintenance   bool   `json:"maintenance"`
	LastLog       string `json:"lastLog,omitempty"`
	SubURI        string `json:"subURI"`
	EnableTraffic bool   `json:"enableTraffic"`
	OS            string `json:"os"`
}

type ClientOption struct {
	Value any    `json:"value"`
	Label string `json:"label"`
}

type ClientOptionsResponse struct {
	Items      []ClientOption `json:"items"`
	NextCursor string         `json:"nextCursor"`
}

type ClientDetail struct {
	*model.Client
	OutboundID *uint `json:"outboundId"`
}

type clientPageCursor struct {
	Version int    `json:"v"`
	Filter  string `json:"f"`
	Sort    string `json:"s"`
	Order   string `json:"o"`
	Key     string `json:"k"`
	ID      uint   `json:"id"`
	AtMs    int64  `json:"at"`
}

type clientSortSpec struct {
	name string
	expr string
	kind string // string | int
}

const clientPageUsageExpr = "COALESCE((cu.total_up - cu.base_up) + (cu.total_down - cu.base_down), COALESCE(clients.up, 0) + COALESCE(clients.down, 0))"

// onlineAt is authoritative in client_usage when a row exists; the legacy
// clients.online_at column is only a fallback for pre-backfill fixtures.
const clientPageOnlineAtExpr = "COALESCE(cu.online_at, COALESCE(clients.online_at, 0))"

func normalizeClientPageFilter(f ClientPageFilter) (ClientPageFilter, *ClientResourceError) {
	out := ClientPageFilter{
		Q:     strings.TrimSpace(f.Q),
		Text:  strings.TrimSpace(f.Text),
		Match: strings.ToLower(strings.TrimSpace(f.Match)),
		State: strings.ToLower(strings.TrimSpace(f.State)),
		Usage: strings.ToLower(strings.TrimSpace(f.Usage)),
	}
	if out.Match == "" {
		out.Match = "contains"
	}
	if out.State == "" {
		out.State = "all"
	}
	if out.Usage == "" {
		out.Usage = "all"
	}
	if out.Match != "contains" && out.Match != "prefix" && out.Match != "exact" {
		return out, clientFieldErr("INVALID_FILTER", "match", "match must be contains, prefix or exact")
	}
	switch out.State {
	case "all", "disable", "expired", "expiring7", "online":
	default:
		return out, clientFieldErr("INVALID_FILTER", "state", "state must be all, disable, expired, expiring7 or online")
	}
	switch out.Usage {
	case "all", "expired", "expiring", "quota":
	default:
		return out, clientFieldErr("INVALID_FILTER", "usage", "usage must be all, expired, expiring or quota")
	}
	if f.Group != nil {
		g := *f.Group
		out.Group = &g
	}
	if f.Groups != nil {
		if len(f.Groups) == 0 {
			return out, clientFieldErr("INVALID_FILTER", "groups", "groups must be a non-empty array of unique strings")
		}
		seen := make(map[string]bool, len(f.Groups))
		groups := make([]string, 0, len(f.Groups))
		for _, g := range f.Groups {
			if seen[g] {
				return out, clientFieldErr("INVALID_FILTER", "groups", "groups must not contain duplicates")
			}
			seen[g] = true
			groups = append(groups, g)
		}
		if out.Group != nil {
			return out, clientFieldErr("INVALID_FILTER", "groups", "group and groups are mutually exclusive")
		}
		out.Groups = groups
	}
	return out, nil
}

func clientFilterFingerprint(f ClientPageFilter) string {
	raw, _ := json.Marshal(f)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func escapeClientLike(value string) string {
	value = strings.ToLower(value)
	r := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")
	return r.Replace(value)
}

func clientPageBaseQuery(db *gorm.DB, filter ClientPageFilter, anchorMs int64) *gorm.DB {
	q := db.Model(&model.Client{}).Joins("LEFT JOIN client_usage cu ON cu.client_id = clients.id")
	nowSec := anchorMs / 1000
	weekEndSec := (anchorMs + 7*86400*1000) / 1000
	switch filter.State {
	case "disable":
		q = q.Where("clients.enable = ?", false)
	case "expired":
		q = q.Where("clients.expiry > 0 AND clients.expiry <= ?", nowSec)
	case "expiring7":
		q = q.Where("clients.expiry > 0 AND clients.expiry > ? AND clients.expiry <= ?", nowSec, weekEndSec)
	}
	switch filter.Usage {
	case "expired":
		q = q.Where("clients.expiry > 0 AND clients.expiry <= ?", nowSec)
	case "expiring":
		q = q.Where("clients.expiry > 0 AND clients.expiry > ? AND clients.expiry <= ?", nowSec, weekEndSec)
	case "quota":
		q = q.Where("clients.volume > 0 AND CAST(" + clientPageUsageExpr + " AS FLOAT) >= CAST(clients.volume AS FLOAT) * 0.9")
	}
	if filter.Q != "" {
		lower := strings.ToLower(filter.Q)
		cols := []string{
			"LOWER(COALESCE(clients.name, ''))",
			"LOWER(COALESCE(clients.\"group\", ''))",
			"LOWER(COALESCE(clients.\"desc\", ''))",
			"LOWER(COALESCE(clients.remark, ''))",
		}
		var parts []string
		var args []any
		for _, col := range cols {
			if filter.Match == "exact" {
				parts = append(parts, col+" = ?")
				args = append(args, lower)
			} else {
				pattern := escapeClientLike(filter.Q) + "%"
				if filter.Match == "contains" {
					pattern = "%" + pattern
				}
				parts = append(parts, col+" LIKE ? ESCAPE '!'")
				args = append(args, pattern)
			}
		}
		q = q.Where("("+strings.Join(parts, " OR ")+")", args...)
	}
	if filter.Text != "" {
		pattern := "%" + escapeClientLike(filter.Text) + "%"
		q = q.Where("(LOWER(COALESCE(clients.name, '')) LIKE ? ESCAPE '!' OR LOWER(COALESCE(clients.\"desc\", '')) LIKE ? ESCAPE '!' OR LOWER(COALESCE(clients.remark, '')) LIKE ? ESCAPE '!')", pattern, pattern, pattern)
	}
	if filter.Group != nil {
		q = q.Where("COALESCE(clients.\"group\", '') = ?", *filter.Group)
	}
	return q
}

func clientPageAddressExpr(db *gorm.DB) string {
	if db.Dialector.Name() == "postgres" {
		return "CASE WHEN LOWER(ob.type) NOT IN ('direct','block','selector','urltest') AND TRIM(COALESCE(convert_from(ob.options, 'UTF8')::jsonb ->> 'server', '')) <> '' THEN TRIM(convert_from(ob.options, 'UTF8')::jsonb ->> 'server') ELSE '' END"
	}
	return "CASE WHEN LOWER(ob.type) NOT IN ('direct','block','selector','urltest') AND TRIM(COALESCE(json_extract(CAST(ob.options AS TEXT), '$.server'), '')) <> '' THEN TRIM(json_extract(CAST(ob.options AS TEXT), '$.server')) ELSE '' END"
}

func clientPageSortSpec(db *gorm.DB, sort, order string) (clientSortSpec, *ClientResourceError) {
	sort = strings.ToLower(strings.TrimSpace(sort))
	if sort == "" {
		sort = "id"
	}
	if order == "" {
		order = "asc"
	}
	order = strings.ToLower(order)
	if order != "asc" && order != "desc" {
		return clientSortSpec{}, clientFieldErr("INVALID_SORT", "order", "order must be asc or desc")
	}
	switch sort {
	case "id":
		return clientSortSpec{name: sort, expr: "clients.id", kind: "int"}, nil
	case "enable":
		return clientSortSpec{name: sort, expr: "CASE WHEN clients.enable THEN 1 ELSE 0 END", kind: "int"}, nil
	case "name":
		return clientSortSpec{name: sort, expr: "LOWER(COALESCE(clients.name, ''))", kind: "string"}, nil
	case "group":
		return clientSortSpec{name: sort, expr: "LOWER(COALESCE(clients.\"group\", ''))", kind: "string"}, nil
	case "desc":
		return clientSortSpec{name: sort, expr: "LOWER(COALESCE(clients.\"desc\", ''))", kind: "string"}, nil
	case "expiry":
		return clientSortSpec{name: sort, expr: "clients.expiry", kind: "int"}, nil
	case "onlineat":
		return clientSortSpec{name: "onlineAt", expr: clientPageOnlineAtExpr, kind: "int"}, nil
	case "volume":
		return clientSortSpec{name: sort, expr: clientPageUsageExpr, kind: "int"}, nil
	case "inbounds":
		return clientSortSpec{name: sort, expr: "(SELECT COUNT(*) FROM client_inbounds ci WHERE ci.client_id = clients.id)", kind: "int"}, nil
	case "address":
		return clientSortSpec{name: sort, expr: clientPageAddressExpr(db), kind: "string"}, nil
	case "online", "connections", "ips", "speed":
		return clientSortSpec{}, clientFieldErr("DEPENDENCY_UNAVAILABLE", "sort", "runtime sort requires the session index (09), which is not connected on this branch")
	default:
		return clientSortSpec{}, clientFieldErr("INVALID_SORT", "sort", "unsupported sort key")
	}
}

func encodeClientPageCursor(c clientPageCursor) string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeClientPageCursor(value string) (clientPageCursor, *ClientResourceError) {
	var c clientPageCursor
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return c, clientErr("INVALID_CURSOR", "cursor is not valid; restart from the first page")
	}
	if err := json.Unmarshal(raw, &c); err != nil || c.Version != 1 {
		return c, clientErr("INVALID_CURSOR", "cursor is not valid; restart from the first page")
	}
	if c.ID == 0 || c.AtMs <= 0 || c.Filter == "" || c.Sort == "" {
		return c, clientErr("INVALID_CURSOR", "cursor is not valid; restart from the first page")
	}
	return c, nil
}

func normalizeClientSortKey(kind string, value any) string {
	switch kind {
	case "int":
		switch v := value.(type) {
		case int64:
			return strconv.FormatInt(v, 10)
		case int32:
			return strconv.FormatInt(int64(v), 10)
		case int:
			return strconv.Itoa(v)
		case uint64:
			return strconv.FormatUint(v, 10)
		case bool:
			if v {
				return "1"
			}
			return "0"
		case float64:
			return strconv.FormatInt(int64(v), 10)
		case []byte:
			return strings.TrimSpace(string(v))
		case string:
			return strings.TrimSpace(v)
		default:
			return "0"
		}
	default:
		switch v := value.(type) {
		case string:
			return v
		case []byte:
			return string(v)
		case nil:
			return ""
		default:
			return fmt.Sprint(v)
		}
	}
}

func clientSortKeyArg(kind, key string) (any, *ClientResourceError) {
	if kind == "int" {
		n, err := strconv.ParseInt(strings.TrimSpace(key), 10, 64)
		if err != nil {
			return nil, clientErr("INVALID_CURSOR", "cursor sort value is not valid; restart from the first page")
		}
		return n, nil
	}
	return key, nil
}

type clientPageDBRow struct {
	Id                        uint           `gorm:"column:id"`
	Enable                    bool           `gorm:"column:enable"`
	Name                      string         `gorm:"column:name"`
	Desc                      string         `gorm:"column:desc"`
	Group                     string         `gorm:"column:group"`
	Remark                    string         `gorm:"column:remark"`
	Volume                    int64          `gorm:"column:volume"`
	Expiry                    int64          `gorm:"column:expiry"`
	Up                        int64          `gorm:"column:up"`
	Down                      int64          `gorm:"column:down"`
	TotalUp                   int64          `gorm:"column:total_up"`
	TotalDown                 int64          `gorm:"column:total_down"`
	CreatedAt                 int64          `gorm:"column:created_at"`
	OnlineAt                  int64          `gorm:"column:online_at"`
	MaxConns                  int            `gorm:"column:max_conns"`
	IPLimit                   int            `gorm:"column:ip_limit"`
	UpMbps                    int            `gorm:"column:up_mbps"`
	DownMbps                  int            `gorm:"column:down_mbps"`
	DelayStart                bool           `gorm:"column:delay_start"`
	AutoReset                 bool           `gorm:"column:auto_reset"`
	ResetDays                 int            `gorm:"column:reset_days"`
	NextReset                 int64          `gorm:"column:next_reset"`
	DynamicDownEnabled        bool           `gorm:"column:dynamic_down_enabled"`
	DynamicDownThresholdMbps  int            `gorm:"column:dynamic_down_threshold_mbps"`
	DynamicDownTriggerSeconds int            `gorm:"column:dynamic_down_trigger_seconds"`
	DynamicDownLimitMbps      int            `gorm:"column:dynamic_down_limit_mbps"`
	DynamicDownLimitSeconds   int            `gorm:"column:dynamic_down_limit_seconds"`
	SortKey                   sql.NullString `gorm:"column:sort_key"`
}

const clientPageSelectColumns = `clients.id, clients.enable, COALESCE(clients.name, '') AS name,
	COALESCE(clients."desc", '') AS "desc", COALESCE(clients."group", '') AS "group",
	COALESCE(clients.remark, '') AS remark, clients.volume, clients.expiry,
	COALESCE(clients.up, 0) AS up, COALESCE(clients.down, 0) AS down,
	COALESCE(clients.total_up, 0) AS total_up, COALESCE(clients.total_down, 0) AS total_down,
	COALESCE(clients.created_at, 0) AS created_at, COALESCE(clients.online_at, 0) AS online_at,
	COALESCE(clients.max_conns, 0) AS max_conns, COALESCE(clients.ip_limit, 0) AS ip_limit,
	COALESCE(clients.up_mbps, 0) AS up_mbps, COALESCE(clients.down_mbps, 0) AS down_mbps,
	COALESCE(clients.delay_start, false) AS delay_start, COALESCE(clients.auto_reset, false) AS auto_reset,
	COALESCE(clients.reset_days, 0) AS reset_days, COALESCE(clients.next_reset, 0) AS next_reset,
	COALESCE(clients.dynamic_down_enabled, false) AS dynamic_down_enabled,
	COALESCE(clients.dynamic_down_threshold_mbps, 0) AS dynamic_down_threshold_mbps,
	COALESCE(clients.dynamic_down_trigger_seconds, 0) AS dynamic_down_trigger_seconds,
	COALESCE(clients.dynamic_down_limit_mbps, 0) AS dynamic_down_limit_mbps,
	COALESCE(clients.dynamic_down_limit_seconds, 0) AS dynamic_down_limit_seconds`

func clientPageOverviewCounts(db *gorm.DB, nowMs int64) (ClientOverviewCounts, *ClientResourceError) {
	nowSec := nowMs / 1000
	weekEndSec := (nowMs + 7*86400*1000) / 1000
	var row struct {
		Expired  int64 `gorm:"column:expired"`
		Expiring int64 `gorm:"column:expiring"`
		Quota    int64 `gorm:"column:quota"`
	}
	sel := `COALESCE(SUM(CASE WHEN clients.expiry > 0 AND clients.expiry <= ? THEN 1 ELSE 0 END), 0) AS expired,
		COALESCE(SUM(CASE WHEN clients.expiry > 0 AND clients.expiry > ? AND clients.expiry <= ? THEN 1 ELSE 0 END), 0) AS expiring,
		COALESCE(SUM(CASE WHEN clients.volume > 0 AND CAST(` + clientPageUsageExpr + ` AS FLOAT) >= CAST(clients.volume AS FLOAT) * 0.9 THEN 1 ELSE 0 END), 0) AS quota`
	if err := db.Model(&model.Client{}).Joins("LEFT JOIN client_usage cu ON cu.client_id = clients.id").Select(sel, nowSec, nowSec, weekEndSec).Scan(&row).Error; err != nil {
		return ClientOverviewCounts{}, clientDBError("overview counts", err)
	}
	return ClientOverviewCounts{Expired: row.Expired, Expiring: row.Expiring, Quota: row.Quota}, nil
}

// ClientPage returns one server-side page with stable cursor, batch projections
// and bounded runtime lookups.
func (s *ClientResourceService) ClientPage(req ClientPageRequest) (*ClientPageResponse, *ClientResourceError) {
	db := database.GetDB()
	filter, ce := normalizeClientPageFilter(req.Filter)
	if ce != nil {
		return nil, ce
	}
	limit := req.Limit
	if limit == 0 {
		limit = clientPageDefaultLimit
	}
	if limit < 1 || limit > clientPageMaxLimit {
		return nil, clientFieldErr("INVALID_PAGINATION", "limit", "limit must be between 1 and 100")
	}
	sort := strings.ToLower(strings.TrimSpace(req.Sort))
	if sort == "" {
		sort = "id"
	}
	order := strings.ToLower(strings.TrimSpace(req.Order))
	if order == "" {
		order = "asc"
	}
	if filter.State == "online" || isClientRuntimeSort(sort) {
		return s.clientRuntimePage(db, req, filter, sort, order, limit)
	}
	if req.RuntimeSnapshot != "" {
		return nil, clientRuntimeSnapshotStale()
	}
	spec, ce := clientPageSortSpec(db, sort, order)
	if ce != nil {
		return nil, ce
	}
	sort = spec.name
	if req.Cursor != "" && req.Page > 0 {
		return nil, clientFieldErr("INVALID_PAGINATION", "cursor", "page and cursor are mutually exclusive")
	}
	if req.Page < 0 {
		return nil, clientFieldErr("INVALID_PAGINATION", "page", "page must be at least 1")
	}
	nowMs := time.Now().UnixMilli()
	var cursor *clientPageCursor
	if req.Cursor != "" {
		decoded, ce := decodeClientPageCursor(req.Cursor)
		if ce != nil {
			return nil, ce
		}
		if decoded.Sort != sort || decoded.Order != order || decoded.Filter != clientFilterFingerprint(filter) {
			return nil, clientErr("CURSOR_MISMATCH", "cursor belongs to another sort or filter; restart from the first page")
		}
		cursor = &decoded
	}
	anchorMs := nowMs
	if cursor != nil {
		anchorMs = cursor.AtMs
	}

	return s.clientPageQueryWithFilter(db, req, filter, spec, order, limit, cursor, anchorMs, nowMs)
}

func (s *ClientResourceService) clientPageQueryWithFilter(db *gorm.DB, req ClientPageRequest, filter ClientPageFilter, spec clientSortSpec, order string, limit int, cursor *clientPageCursor, anchorMs, nowMs int64) (*ClientPageResponse, *ClientResourceError) {
	if spec.name == "address" {
		q := clientPageBaseQuery(db, filter, anchorMs).Where("NOT EXISTS (SELECT 1 FROM client_egress_bindings ceb0 WHERE ceb0.client_id = clients.id)")
		var unbound int64
		if err := q.Count(&unbound).Error; err != nil {
			return nil, clientDBError("address sort precheck", err)
		}
		if unbound > 0 {
			return nil, clientFieldErr("DEPENDENCY_UNAVAILABLE", "sort", "address sorting with mixed or manual routes is not available on this branch; only exclusively bound result sets can be sorted by address")
		}
	}
	build := func() *gorm.DB {
		q := clientPageBaseQuery(db, filter, anchorMs)
		if spec.name == "address" {
			q = q.Joins("JOIN client_egress_bindings ceb ON ceb.client_id = clients.id JOIN outbounds ob ON ob.id = ceb.outbound_id")
		}
		return q
	}
	var total int64
	if err := build().Count(&total).Error; err != nil {
		return nil, clientDBError("page total", err)
	}
	q := build()
	if cursor != nil {
		keyArg, ce := clientSortKeyArg(spec.kind, cursor.Key)
		if ce != nil {
			return nil, ce
		}
		op := ">"
		if order == "desc" {
			op = "<"
		}
		cond := fmt.Sprintf("(%s %s ? OR (%s = ? AND clients.id > ?))", spec.expr, op, spec.expr)
		q = q.Where(cond, keyArg, keyArg, cursor.ID)
	}
	direction := "ASC"
	if order == "desc" {
		direction = "DESC"
	}
	if req.Page > 1 {
		if int64(req.Page-1) > math.MaxInt64/int64(limit) {
			return nil, clientFieldErr("INVALID_PAGINATION", "page", "page is too large")
		}
		offset64 := int64(req.Page-1) * int64(limit)
		if offset64 >= total {
			counts, ce := clientPageOverviewCounts(db, nowMs)
			if ce != nil {
				return nil, ce
			}
			return &ClientPageResponse{Items: []ClientListRow{}, Total: total, NextCursor: "", SampledAt: nowMs, Counts: counts}, nil
		}
		q = q.Offset(int(offset64))
	}
	q = q.Select(clientPageSelectColumns + ", (" + spec.expr + ") AS sort_key").
		Order(spec.expr + " " + direction + ", clients.id ASC")
	var dbRows []clientPageDBRow
	if err := q.Limit(limit + 1).Scan(&dbRows).Error; err != nil {
		return nil, clientDBError("page query", err)
	}
	hasMore := len(dbRows) > limit
	if hasMore {
		dbRows = dbRows[:limit]
	}
	rows, runtimeMap, sampledAt, ce := projectClientRows(db, dbRows, nowMs)
	if ce != nil {
		return nil, ce
	}
	nextCursor := ""
	if hasMore && len(dbRows) > 0 {
		last := dbRows[len(dbRows)-1]
		nextCursor = encodeClientPageCursor(clientPageCursor{
			Version: 1,
			Filter:  clientFilterFingerprint(filter),
			Sort:    spec.name,
			Order:   order,
			Key:     normalizeClientSortKey(spec.kind, last.SortKey.String),
			ID:      last.Id,
			AtMs:    anchorMs,
		})
	}
	counts, ce := clientPageOverviewCounts(db, nowMs)
	if ce != nil {
		return nil, ce
	}
	_ = runtimeMap
	return &ClientPageResponse{
		Items:      rows,
		Total:      total,
		NextCursor: nextCursor,
		SampledAt:  sampledAt,
		Counts:     counts,
	}, nil
}

func projectClientRows(db *gorm.DB, dbRows []clientPageDBRow, nowMs int64) ([]ClientListRow, map[uint]*ClientRuntime, int64, *ClientResourceError) {
	names := make([]clientRuntimeTarget, 0, len(dbRows))
	for _, r := range dbRows {
		names = append(names, clientRuntimeTarget{ID: r.Id, Name: r.Name})
	}
	runtimeMap, sampledAt := sampleClientRuntime(names, nowMs)
	return projectClientRowsUsing(db, dbRows, runtimeMap, sampledAt, nowMs)
}

func projectClientRowsUsing(db *gorm.DB, dbRows []clientPageDBRow, runtimeMap map[uint]*ClientRuntime, sampledAt, nowMs int64) ([]ClientListRow, map[uint]*ClientRuntime, int64, *ClientResourceError) {
	ids := make([]uint, 0, len(dbRows))
	for _, r := range dbRows {
		ids = append(ids, r.Id)
	}
	inbounds, err := loadClientInboundIDs(db, ids)
	if err != nil {
		return nil, nil, nowMs, clientDBError("page inbounds", err)
	}
	usage, err := database.LoadClientUsage(db, ids)
	if err != nil {
		return nil, nil, nowMs, clientDBError("page usage", err)
	}
	bindings, err := GetBindingByClientIDs(db, ids)
	if err != nil {
		return nil, nil, nowMs, clientDBError("page bindings", err)
	}
	addresses, ce := loadPageOutboundAddresses(db, ids, dbRows, bindings)
	if ce != nil {
		return nil, nil, nowMs, ce
	}
	clientsForRuntime := make([]model.Client, len(dbRows))
	for i, r := range dbRows {
		clientsForRuntime[i] = model.Client{Id: r.Id, Name: r.Name, DownMbps: r.DownMbps}
	}
	enrichClientRuntime(clientsForRuntime)

	out := make([]ClientListRow, 0, len(dbRows))
	for i, r := range dbRows {
		up, down, totalUp, totalDown, onlineAt := r.Up, r.Down, r.TotalUp, r.TotalDown, r.OnlineAt
		if row, ok := usage[r.Id]; ok {
			up = row.TotalUp - row.BaseUp
			down = row.TotalDown - row.BaseDown
			totalUp = row.BaseUp
			totalDown = row.BaseDown
			onlineAt = row.OnlineAt
		} else {
			totalUp = r.TotalUp + r.Up
			totalDown = r.TotalDown + r.Down
		}
		in := inbounds[r.Id]
		if in == nil {
			in = []uint{}
		}
		var outboundID *uint
		if id, ok := bindings[r.Id]; ok {
			v := id
			outboundID = &v
		}
		addr, ok := addresses[r.Id]
		if !ok {
			addr = OutboundAddress{Status: OutboundAddressStatusUnbound, Reason: "unbound", RuleIndex: -1}
		}
		var rt *ClientRuntime
		if runtimeMap != nil {
			if got, ok := runtimeMap[r.Id]; ok {
				rt = got
			}
		}
		row := ClientListRow{
			ID:                        r.Id,
			Enable:                    r.Enable,
			Name:                      r.Name,
			Group:                     r.Group,
			Desc:                      r.Desc,
			Remark:                    r.Remark,
			Inbounds:                  in,
			Volume:                    r.Volume,
			Expiry:                    r.Expiry,
			Up:                        up,
			Down:                      down,
			TotalUp:                   totalUp,
			TotalDown:                 totalDown,
			CreatedAt:                 r.CreatedAt,
			OnlineAt:                  onlineAt,
			MaxConns:                  r.MaxConns,
			IPLimit:                   r.IPLimit,
			UpMbps:                    r.UpMbps,
			DownMbps:                  r.DownMbps,
			DelayStart:                r.DelayStart,
			AutoReset:                 r.AutoReset,
			ResetDays:                 r.ResetDays,
			NextReset:                 r.NextReset,
			DynamicDownEnabled:        r.DynamicDownEnabled,
			DynamicDownThresholdMbps:  r.DynamicDownThresholdMbps,
			DynamicDownTriggerSeconds: r.DynamicDownTriggerSeconds,
			DynamicDownLimitMbps:      r.DynamicDownLimitMbps,
			DynamicDownLimitSeconds:   r.DynamicDownLimitSeconds,
			DynamicDownActive:         clientsForRuntime[i].DynamicDownActive,
			DynamicDownRemaining:      clientsForRuntime[i].DynamicDownRemaining,
			EffectiveDownMbps:         clientsForRuntime[i].EffectiveDownMbps,
			OutboundID:                outboundID,
			OutboundAddress:           addr,
			Runtime:                   rt,
		}
		out = append(out, row)
	}
	return out, runtimeMap, sampledAt, nil
}

func loadPageOutboundAddresses(db *gorm.DB, ids []uint, dbRows []clientPageDBRow, bindings map[uint]uint) (map[uint]OutboundAddress, *ClientResourceError) {
	result := make(map[uint]OutboundAddress, len(ids))
	boundAddresses, err := loadBoundAddressesByClientIDs(db, bindings)
	if err != nil {
		return nil, clientDBError("page binding addresses", err)
	}
	for id, addr := range boundAddresses {
		result[id] = addr
	}
	unboundNames := make([]string, 0)
	for _, r := range dbRows {
		if _, ok := bindings[r.Id]; !ok {
			unboundNames = append(unboundNames, r.Name)
		}
	}
	if len(unboundNames) > 0 {
		resolved, ce := loadManualRouteAddresses(db, unboundNames)
		if ce != nil {
			return nil, ce
		}
		for _, r := range dbRows {
			if _, ok := bindings[r.Id]; ok {
				continue
			}
			if addr, ok := resolved[r.Name]; ok {
				result[r.Id] = addr
			} else {
				result[r.Id] = OutboundAddress{Status: OutboundAddressStatusUnbound, Reason: "unbound", RuleIndex: -1}
			}
		}
	}
	return result, nil
}

// loadManualRouteAddresses resolves unbound/manual clients from the stored
// route config and only the outbound tags that config can reference, instead
// of building the whole core config (inbounds, services, all outbounds).
func loadManualRouteAddresses(db *gorm.DB, names []string) (map[string]OutboundAddress, *ClientResourceError) {
	var setting model.Setting
	if err := db.Where("key = ?", "config").Limit(1).Find(&setting).Error; err != nil {
		return nil, clientDBError("page route setting", err)
	}
	value := strings.TrimSpace(setting.Value)
	if value == "" {
		value = defaultConfig
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &root); err != nil {
		return nil, clientErr("CONFIG_INVALID", "the stored route config cannot be read")
	}
	var route struct {
		Rules []json.RawMessage `json:"rules"`
		Final string            `json:"final"`
	}
	if rawRoute, ok := root["route"]; ok && len(rawRoute) > 0 && string(rawRoute) != "null" {
		if err := json.Unmarshal(rawRoute, &route); err != nil {
			return nil, clientErr("CONFIG_INVALID", "the stored route cannot be read")
		}
	}
	tags := map[string]bool{}
	route.Final = strings.TrimSpace(route.Final)
	if route.Final != "" {
		tags[route.Final] = true
	}
	for _, rawRule := range route.Rules {
		var ruleValue any
		if json.Unmarshal(rawRule, &ruleValue) == nil {
			collectOutboundTags(ruleValue, tags)
		}
	}
	// Some route rules reference outbounds through nested logical rules; the
	// helper above walks arbitrary JSON, so no config rule is skipped.
	var parsed egressRouteConfig
	parsed.Route.Final = route.Final
	parsed.Route.Rules = route.Rules
	if route.Final == "" {
		var first model.Outbound
		if err := db.Select("id", "tag", "type", "options").Order("id ASC").Limit(1).Find(&first).Error; err != nil {
			return nil, clientDBError("page first outbound", err)
		}
		if first.Id != 0 {
			parsed.Outbounds = append(parsed.Outbounds, egressOutboundFromModel(first))
			delete(tags, first.Tag)
		}
	}
	if len(tags) > 0 {
		tagList := make([]string, 0, len(tags))
		for tag := range tags {
			tagList = append(tagList, tag)
		}
		var rows []model.Outbound
		for start := 0; start < len(tagList); start += dataQueryChunk {
			end := start + dataQueryChunk
			if end > len(tagList) {
				end = len(tagList)
			}
			var chunk []model.Outbound
			if err := db.Select("id", "tag", "type", "options").Where("tag IN ?", tagList[start:end]).Find(&chunk).Error; err != nil {
				return nil, clientDBError("page route outbounds", err)
			}
			rows = append(rows, chunk...)
		}
		for _, row := range rows {
			parsed.Outbounds = append(parsed.Outbounds, egressOutboundFromModel(row))
		}
	}
	return resolveOutboundAddresses(parsed, names), nil
}

func egressOutboundFromModel(o model.Outbound) egressOutbound {
	out := egressOutbound{Tag: o.Tag, Type: strings.ToLower(strings.TrimSpace(o.Type))}
	if len(o.Options) > 0 {
		var options struct {
			Server     string `json:"server"`
			ServerPort uint16 `json:"server_port"`
		}
		if json.Unmarshal(o.Options, &options) == nil {
			out.Server = strings.TrimSpace(options.Server)
			out.ServerPort = options.ServerPort
		}
	}
	return out
}

func loadBoundAddressesByClientIDs(db *gorm.DB, bindings map[uint]uint) (map[uint]OutboundAddress, error) {
	out := make(map[uint]OutboundAddress, len(bindings))
	if len(bindings) == 0 {
		return out, nil
	}
	outboundIDs := make([]uint, 0, len(bindings))
	for _, oid := range bindings {
		outboundIDs = append(outboundIDs, oid)
	}
	byOutbound := make(map[uint]model.Outbound, len(outboundIDs))
	for start := 0; start < len(outboundIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(outboundIDs) {
			end = len(outboundIDs)
		}
		var rows []model.Outbound
		if err := db.Select("id", "type", "tag", "options").Where("id IN ?", outboundIDs[start:end]).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			byOutbound[row.Id] = row
		}
	}
	for clientID, oid := range bindings {
		o, ok := byOutbound[oid]
		if !ok {
			out[clientID] = OutboundAddress{Status: OutboundAddressStatusUnbound, Reason: "missing-outbound", RuleIndex: -1}
			continue
		}
		addr := OutboundAddress{Outbound: o.Tag, Type: o.Type, RuleIndex: -1}
		var options struct {
			Server     string `json:"server"`
			ServerPort uint16 `json:"server_port"`
		}
		if len(o.Options) > 0 {
			_ = json.Unmarshal(o.Options, &options)
		}
		switch {
		case strings.EqualFold(o.Type, "direct"):
			addr.Status = OutboundAddressStatusDirect
			addr.Reason = "direct"
		case strings.EqualFold(o.Type, "selector") || strings.EqualFold(o.Type, "urltest"):
			addr.Status = OutboundAddressStatusMulti
			addr.Reason = strings.ToLower(o.Type)
		case strings.EqualFold(o.Type, "block"):
			addr = OutboundAddress{Status: OutboundAddressStatusUnbound, Reason: "reject", RuleIndex: -1}
		case strings.TrimSpace(options.Server) != "":
			addr.Status = OutboundAddressStatusOK
			addr.Address = strings.TrimSpace(options.Server)
			addr.Port = options.ServerPort
			addr.Reason = OutboundAddressReasonBinding
		default:
			addr.Status = OutboundAddressStatusNone
			addr.Reason = "no-address"
		}
		out[clientID] = addr
	}
	return out, nil
}

// ---- bounded runtime sampling -------------------------------------------

type clientRuntimeTarget struct {
	ID   uint
	Name string
}

// clientRuntimeRates converts exact per-period byte deltas to bytes/sec using
// the same consecutive normal GetStats boundaries and the existing 60-second
// maximum sample gap. Any incomplete, expired, abnormal, overflow or batch
// sample returns both fields nil (never zero or cumulative bytes).
func clientRuntimeRates(summary core.ClientRuntimeSnapshot, entry core.ClientRuntime) (*float64, *float64) {
	if !summary.ActivityKnown || !summary.PeriodAvailable {
		return nil, nil
	}
	maxGap := time.Duration(dynamicSampleMaxGapMs) * time.Millisecond
	if summary.PeriodDuration <= 0 || summary.PeriodDuration > maxGap {
		return nil, nil
	}
	if summary.PeriodAge < 0 || summary.PeriodAge > maxGap {
		return nil, nil
	}
	if !entry.PeriodKnown || entry.PeriodOverflow || entry.PeriodUp < 0 || entry.PeriodDown < 0 {
		return nil, nil
	}
	seconds := summary.PeriodDuration.Seconds()
	up := float64(entry.PeriodUp) / seconds
	down := float64(entry.PeriodDown) / seconds
	return &up, &down
}

// clientRuntimeIdentityView captures the exact live Core/Box/tracker and one
// immutable authorization snapshot for a bounded read-only panel query. The
// same verification is used by runtime sampling and stable-ID session reads.
type clientRuntimeIdentityView struct {
	core     *core.Core
	box      *core.Box
	tracker  *core.SessionTracker
	ctx      context.Context
	registry *identity.Registry
	snapshot *identity.Snapshot
}

func acquireClientRuntimeIdentityView() (*clientRuntimeIdentityView, bool) {
	c := corePtr
	if c == nil || !c.IsRunning() {
		return nil, false
	}
	box := c.GetInstance()
	if box == nil {
		return nil, false
	}
	tracker := box.SessionTracker()
	if tracker == nil {
		return nil, false
	}
	ctx := c.GetCtx()
	registry := identity.RegistryFromContext(ctx)
	if registry == nil || !tracker.IdentityRegistryMatches(registry) {
		return nil, false
	}
	return &clientRuntimeIdentityView{
		core:     c,
		box:      box,
		tracker:  tracker,
		ctx:      ctx,
		registry: registry,
		snapshot: registry.Acquire(),
	}, true
}

// stillValid proves the exact same Core/Box/tracker/authorization snapshot is
// still live and unchanged after the read-only tracker access.
func (v *clientRuntimeIdentityView) stillValid() bool {
	if v == nil || v.core == nil || v.box == nil || v.tracker == nil || v.ctx == nil || v.registry == nil || v.snapshot == nil {
		return false
	}
	c := v.core
	if corePtr != c || !c.IsRunning() || c.GetInstance() != v.box || c.GetCtx() != v.ctx || v.box.SessionTracker() != v.tracker {
		return false
	}
	return identity.RegistryFromContext(v.ctx) == v.registry &&
		v.registry.Revision() == v.snapshot.Revision() &&
		v.tracker.IdentityRegistryMatches(v.registry)
}

// sampleClientRuntime returns a bounded stable-ID runtime view for the current
// page. One immutable authorization snapshot plus the same live Core/Box
// tracker is verified before and after one ClientRuntimeSummarySnapshot read
// for at most 100 IDs. Traffic/connections/IPs key on stable ClientID, never
// by name or legacy onlineResources. Unknown (stopped/unpublished/changed
// core, box, tracker or snapshot, same-name old identity, or unprovable
// offline in batch mode) is runtime:null, never offline/zero.
func sampleClientRuntime(targets []clientRuntimeTarget, fallbackMs int64) (map[uint]*ClientRuntime, int64) {
	if len(targets) == 0 {
		return nil, fallbackMs
	}
	if len(targets) > clientRuntimeMaxIDs {
		targets = targets[:clientRuntimeMaxIDs]
	}
	view, ok := acquireClientRuntimeIdentityView()
	if !ok {
		return nil, fallbackMs
	}
	ids := make([]uint64, 0, len(targets))
	names := make([]string, 0, len(targets))
	seen := make(map[uint64]struct{}, len(targets))
	for _, target := range targets {
		if target.ID == 0 || target.Name == "" {
			continue
		}
		id, ok := view.snapshot.Lookup(target.Name)
		if !ok || id != uint64(target.ID) {
			continue
		}
		if _, loaded := seen[id]; loaded {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
		names = append(names, target.Name)
	}
	if len(ids) == 0 {
		return nil, fallbackMs
	}
	summary := view.tracker.ClientRuntimeSummarySnapshot(ids, names...)
	if !view.stillValid() {
		return nil, fallbackMs
	}
	if !summary.Running || summary.Instance == "" || summary.SampledAt <= 0 {
		return nil, fallbackMs
	}
	result := make(map[uint]*ClientRuntime, len(summary.Clients))
	for _, entry := range summary.Clients {
		if entry.ClientID == 0 {
			continue
		}
		if entry.Ambiguous {
			// Unmanaged same-name activity means the stable-id view is
			// incomplete; the display name only vetoes, never affirms.
			continue
		}
		if !summary.ActivityKnown && entry.Connections == 0 {
			// Batch mode has no second online publication: only a live
			// connection can prove online; otherwise report null, not offline.
			continue
		}
		upBps, downBps := clientRuntimeRates(summary, entry)
		result[uint(entry.ClientID)] = &ClientRuntime{
			Online:      entry.Online,
			Connections: entry.Connections,
			IPs:         entry.IPCount,
			UpBps:       upBps,
			DownBps:     downBps,
		}
	}
	if len(result) == 0 {
		return nil, summary.SampledAt
	}
	return result, summary.SampledAt
}

// ClientRuntimePage samples runtime and usage for at most 100 stable ids in
// batch. Missing ids are omitted rather than mapped by name.
func (s *ClientResourceService) ClientRuntimePage(ids []uint) (*ClientRuntimeResponse, *ClientResourceError) {
	if len(ids) == 0 {
		return &ClientRuntimeResponse{SampledAt: time.Now().UnixMilli(), Items: []ClientRuntimeRow{}}, nil
	}
	if len(ids) > clientRuntimeMaxIDs {
		return nil, clientFieldErr("INVALID_IDS", "ids", "at most 100 ids may be requested")
	}
	seen := make(map[uint]bool, len(ids))
	unique := make([]uint, 0, len(ids))
	for _, id := range ids {
		if id == 0 {
			return nil, clientFieldErr("INVALID_IDS", "ids", "ids must be positive integers")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	db := database.GetDB()
	var rows []model.Client
	for start := 0; start < len(unique); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(unique) {
			end = len(unique)
		}
		var chunk []model.Client
		if err := db.Select("id", "name", "up", "down", "total_up", "total_down", "online_at").
			Where("id IN ?", unique[start:end]).Find(&chunk).Error; err != nil {
			return nil, clientDBError("runtime clients", err)
		}
		rows = append(rows, chunk...)
	}
	byID := make(map[uint]model.Client, len(rows))
	targets := make([]clientRuntimeTarget, 0, len(rows))
	for _, r := range rows {
		byID[r.Id] = r
	}
	for _, id := range unique {
		if r, ok := byID[id]; ok {
			targets = append(targets, clientRuntimeTarget{ID: r.Id, Name: r.Name})
		}
	}
	usage, err := database.LoadClientUsage(db, unique)
	if err != nil {
		return nil, clientDBError("runtime usage", err)
	}
	nowMs := time.Now().UnixMilli()
	runtimeMap, sampledAt := sampleClientRuntime(targets, nowMs)
	items := make([]ClientRuntimeRow, 0, len(unique))
	for _, id := range unique {
		r, ok := byID[id]
		if !ok {
			continue
		}
		up, down, totalUp, totalDown, onlineAt := r.Up, r.Down, r.TotalUp, r.TotalDown, r.OnlineAt
		if u, ok := usage[id]; ok {
			up = u.TotalUp - u.BaseUp
			down = u.TotalDown - u.BaseDown
			totalUp = u.BaseUp
			totalDown = u.BaseDown
			onlineAt = u.OnlineAt
		} else {
			totalUp = r.TotalUp + r.Up
			totalDown = r.TotalDown + r.Down
		}
		var rt *ClientRuntime
		if runtimeMap != nil {
			if got, ok := runtimeMap[id]; ok {
				rt = got
			}
		}
		items = append(items, ClientRuntimeRow{
			ID: id, Runtime: rt, Up: up, Down: down,
			TotalUp: totalUp, TotalDown: totalDown, OnlineAt: onlineAt,
		})
	}
	return &ClientRuntimeResponse{SampledAt: sampledAt, Items: items}, nil
}

// ClientBootstrap is the lightweight initialization/poll payload.
func (s *ClientResourceService) ClientBootstrap(hostname string) (*ClientBootstrap, *ClientResourceError) {
	db := database.GetDB()
	var maxID int64
	if err := db.Model(&model.Changes{}).Select("COALESCE(MAX(id), 0)").Scan(&maxID).Error; err != nil {
		return nil, clientDBError("bootstrap revision", err)
	}
	settings := &SettingService{}
	maintenance, err := settings.GetMaintenance()
	if err != nil {
		maintenance = false
	}
	subURI, err := settings.GetFinalSubURI(hostname)
	if err != nil {
		return nil, clientErr("CONFIG_INVALID", "subscription URI cannot be read")
	}
	trafficAge, err := settings.GetTrafficAge()
	if err != nil {
		trafficAge = 0
	}
	res := &ClientBootstrap{
		Revision:      "r" + strconv.FormatInt(maxID, 10),
		Maintenance:   maintenance,
		SubURI:        subURI,
		EnableTraffic: trafficAge > 0,
		OS:            runtime.GOOS,
	}
	if corePtr != nil {
		info := (&ServerService{}).GetSingboxInfo()
		if running, ok := info["running"].(bool); ok && !running && !maintenance {
			logs := (&ServerService{}).GetLogs("1", "debug")
			if len(logs) > 0 {
				res.LastLog = logs[0]
			}
		}
	}
	return res, nil
}

// ClientDetail returns the full editable client for an authorized detail read.
func (s *ClientResourceService) ClientDetail(id uint) (*ClientDetail, *ClientResourceError) {
	if id == 0 {
		return nil, clientErr("INVALID_ID", "id must be a positive integer")
	}
	clients, err := (&ClientService{}).Get(strconv.FormatUint(uint64(id), 10))
	if err != nil {
		return nil, clientDBError("detail", err)
	}
	if clients == nil || len(*clients) == 0 {
		return nil, clientErr("CLIENT_NOT_FOUND", "client does not exist")
	}
	client := (*clients)[0]
	if client.Id != id {
		return nil, clientErr("CLIENT_NOT_FOUND", "client does not exist")
	}
	bindings, err := GetBindingByClientIDs(database.GetDB(), []uint{id})
	if err != nil {
		return nil, clientDBError("detail binding", err)
	}
	var outboundID *uint
	if oid, ok := bindings[id]; ok {
		v := oid
		outboundID = &v
	}
	return &ClientDetail{Client: &client, OutboundID: outboundID}, nil
}

// ---- options ------------------------------------------------------------

func parseOptionIDs(raw string) ([]uint, *ClientResourceError) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) > clientRuntimeMaxIDs {
		return nil, clientFieldErr("INVALID_IDS", "ids", "at most 100 ids may be requested")
	}
	ids := make([]uint, 0, len(parts))
	seen := map[uint]bool{}
	for _, p := range parts {
		id, ce := parsePositiveUint(p)
		if ce != nil {
			return nil, ce
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}

type clientOptionCursor struct {
	Version int    `json:"v"`
	Kind    string `json:"k"`
	Filter  string `json:"f"`
	Last    string `json:"l"`
}

func (s *ClientResourceService) ClientOptions(kind, q string, limit int, cursor string, idsRaw string) (*ClientOptionsResponse, *ClientResourceError) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	q = strings.TrimSpace(q)
	if limit == 0 {
		limit = clientPageDefaultLimit
	}
	if limit < 1 || limit > clientPageMaxLimit {
		return nil, clientFieldErr("INVALID_PAGINATION", "limit", "limit must be between 1 and 100")
	}
	if kind != "inbound" && kind != "outbound" && kind != "group" {
		return nil, clientFieldErr("INVALID_FILTER", "kind", "kind must be inbound, outbound or group")
	}
	ids, ce := parseOptionIDs(idsRaw)
	if ce != nil {
		return nil, ce
	}
	db := database.GetDB()
	filterFP := clientFilterFingerprint(ClientPageFilter{Q: q, Match: "contains"})
	var last string
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil {
			return nil, clientErr("INVALID_CURSOR", "cursor is not valid; restart from the first page")
		}
		var c clientOptionCursor
		if json.Unmarshal(raw, &c) != nil || c.Version != 1 || c.Kind != kind || c.Filter != filterFP {
			return nil, clientErr("CURSOR_MISMATCH", "cursor belongs to another options query; restart from the first page")
		}
		last = c.Last
	}
	items := make([]ClientOption, 0, limit)
	next := ""
	if len(ids) > 0 && kind != "group" {
		// Echo the explicitly requested associations in request order, using
		// one batched identifier/label query.
		var rows []struct {
			Id  uint
			Tag string
		}
		var err error
		if kind == "inbound" {
			err = db.Model(&model.Inbound{}).Select("id, tag").Where("id IN ?", ids).Find(&rows).Error
		} else {
			err = db.Model(&model.Outbound{}).Select("id, tag").Where("id IN ?", ids).Find(&rows).Error
		}
		if err != nil {
			return nil, clientDBError(kind+" options", err)
		}
		byID := make(map[uint]string, len(rows))
		for _, row := range rows {
			byID[row.Id] = row.Tag
		}
		for _, id := range ids {
			tag, ok := byID[id]
			if !ok {
				continue
			}
			if q != "" && !strings.Contains(strings.ToLower(tag), strings.ToLower(q)) {
				continue
			}
			items = append(items, ClientOption{Value: id, Label: tag})
		}
		return &ClientOptionsResponse{Items: items, NextCursor: next}, nil
	}
	switch kind {
	case "inbound":
		var rows []struct {
			Id  uint
			Tag string
		}
		query := db.Model(&model.Inbound{}).Select("id, tag")
		if q != "" {
			query = query.Where("LOWER(tag) LIKE ? ESCAPE '!'", "%"+escapeClientLike(q)+"%")
		}
		if last != "" {
			lastID, err := strconv.ParseUint(last, 10, 64)
			if err != nil {
				return nil, clientErr("INVALID_CURSOR", "cursor is not valid; restart from the first page")
			}
			query = query.Where("id > ?", lastID)
		}
		if err := query.Order("id ASC").Limit(limit + 1).Scan(&rows).Error; err != nil {
			return nil, clientDBError("inbound options", err)
		}
		hasMore := len(rows) > limit
		if hasMore {
			rows = rows[:limit]
		}
		for _, row := range rows {
			items = append(items, ClientOption{Value: row.Id, Label: row.Tag})
		}
		if hasMore && len(rows) > 0 {
			last = strconv.FormatUint(uint64(rows[len(rows)-1].Id), 10)
		} else {
			hasMore = false
		}
		if hasMore {
			raw, _ := json.Marshal(clientOptionCursor{Version: 1, Kind: kind, Filter: filterFP, Last: last})
			next = base64.RawURLEncoding.EncodeToString(raw)
		}
	case "outbound":
		var rows []struct {
			Id  uint
			Tag string
		}
		query := db.Model(&model.Outbound{}).Select("id, tag")
		if q != "" {
			query = query.Where("LOWER(tag) LIKE ? ESCAPE '!'", "%"+escapeClientLike(q)+"%")
		}
		if last != "" {
			lastID, err := strconv.ParseUint(last, 10, 64)
			if err != nil {
				return nil, clientErr("INVALID_CURSOR", "cursor is not valid; restart from the first page")
			}
			query = query.Where("id > ?", lastID)
		}
		if err := query.Order("id ASC").Limit(limit + 1).Scan(&rows).Error; err != nil {
			return nil, clientDBError("outbound options", err)
		}
		hasMore := len(rows) > limit
		if hasMore {
			rows = rows[:limit]
		}
		for _, row := range rows {
			items = append(items, ClientOption{Value: row.Id, Label: row.Tag})
		}
		if hasMore && len(rows) > 0 {
			last = strconv.FormatUint(uint64(rows[len(rows)-1].Id), 10)
		} else {
			hasMore = false
		}
		if hasMore {
			raw, _ := json.Marshal(clientOptionCursor{Version: 1, Kind: kind, Filter: filterFP, Last: last})
			next = base64.RawURLEncoding.EncodeToString(raw)
		}
	case "group":
		var groups []string
		query := db.Model(&model.Client{}).Select("DISTINCT COALESCE(\"group\", '') AS group_name")
		if q != "" {
			query = query.Where("LOWER(COALESCE(\"group\", '')) LIKE ? ESCAPE '!'", "%"+escapeClientLike(q)+"%")
		}
		if last != "" || cursor != "" {
			query = query.Where("COALESCE(\"group\", '') > ?", last)
		}
		if err := query.Order("group_name ASC").Limit(limit+1).Pluck("group_name", &groups).Error; err != nil {
			return nil, clientDBError("group options", err)
		}
		if len(ids) > 0 {
			wanted := map[string]bool{}
			for _, id := range ids {
				wanted[strconv.FormatUint(uint64(id), 10)] = true
			}
			filtered := groups[:0]
			for _, g := range groups {
				if wanted[g] {
					filtered = append(filtered, g)
				}
			}
			groups = filtered
		}
		hasMore := len(groups) > limit
		if hasMore {
			groups = groups[:limit]
		}
		for _, g := range groups {
			items = append(items, ClientOption{Value: g, Label: g})
		}
		if hasMore && len(groups) > 0 {
			raw, _ := json.Marshal(clientOptionCursor{Version: 1, Kind: kind, Filter: filterFP, Last: groups[len(groups)-1]})
			next = base64.RawURLEncoding.EncodeToString(raw)
		}
	}
	return &ClientOptionsResponse{Items: items, NextCursor: next}, nil
}

// ClientResourceService groups the client page/resource business methods.
type ClientResourceService struct{}
