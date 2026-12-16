package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

const inboundPageMaxLimit = 50

type InboundPagination struct {
	Page   int
	Limit  int
	Cursor string
}

type InboundPageRequest struct {
	InboundPagination
	Q     string
	Type  string
	State string
	Sort  string
	Order string
}

type inboundProxyDisplay struct {
	Mode         string   `json:"mode,omitempty"`
	Enabled      bool     `json:"enabled,omitempty"`
	TrustedCIDRs []string `json:"trustedCidrs,omitempty"`
}

type InboundListItem struct {
	ID            uint                 `json:"id"`
	Type          string               `json:"type"`
	Tag           string               `json:"tag"`
	Enable        bool                 `json:"enable"`
	Listen        string               `json:"listen,omitempty"`
	ListenPort    *uint16              `json:"listen_port,omitempty"`
	TLSID         uint                 `json:"tls_id"`
	TLSName       string               `json:"tlsName,omitempty"`
	ProxyProtocol *inboundProxyDisplay `json:"proxyProtocol,omitempty"`
	UserCount     *int64               `json:"userCount"`
	Online        bool                 `json:"online"`
}

type InboundPageResponse struct {
	Items      []InboundListItem `json:"items"`
	Total      int64             `json:"total"`
	TotalAll   int64             `json:"totalAll"`
	Types      []string          `json:"types"`
	NextCursor string            `json:"nextCursor"`
}

type InboundClientItem struct {
	ID   uint   `json:"id"`
	Name string `json:"name"`
}

type InboundClientsResponse struct {
	Items       []InboundClientItem `json:"items"`
	Total       int64               `json:"total"`
	UserCapable bool                `json:"userCapable"`
	NextCursor  string              `json:"nextCursor"`
}

type inboundCursor struct {
	Scope string `json:"s"`
	Last  uint   `json:"id"`
}

type inboundPageWindow struct {
	limit  int
	offset int
	scope  string
	order  string
	last   uint
}

func prepareInboundWindow(p InboundPagination, defaultLimit int, order string, scopeParts ...string) (inboundPageWindow, *ClientResourceError) {
	limit := p.Limit
	if limit == 0 {
		limit = defaultLimit
	}
	if limit < 1 || limit > inboundPageMaxLimit {
		return inboundPageWindow{}, clientFieldErr("INVALID_PAGINATION", "limit", "limit must be between 1 and 50")
	}
	if p.Page < 0 || p.Page > math.MaxInt/limit || (p.Page > 0 && p.Cursor != "") {
		return inboundPageWindow{}, clientFieldErr("INVALID_PAGINATION", "page", "invalid page or combined page and cursor")
	}
	fingerprint, _ := json.Marshal(scopeParts)
	window := inboundPageWindow{
		limit: limit,
		scope: fmt.Sprintf("%x", sha256.Sum256(fingerprint)),
		order: order,
	}
	if p.Page > 0 {
		window.offset = (p.Page - 1) * limit
	}
	if p.Cursor == "" {
		return window, nil
	}
	if len(p.Cursor) > 256 {
		return inboundPageWindow{}, clientFieldErr("INVALID_CURSOR", "cursor", "invalid cursor")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(p.Cursor)
	var cursor inboundCursor
	if err != nil || json.Unmarshal(decoded, &cursor) != nil || cursor.Last == 0 || uint64(cursor.Last) > math.MaxInt64 {
		return inboundPageWindow{}, clientFieldErr("INVALID_CURSOR", "cursor", "invalid cursor")
	}
	if cursor.Scope != window.scope {
		return inboundPageWindow{}, clientFieldErr("CURSOR_MISMATCH", "cursor", "cursor belongs to another query")
	}
	window.last = cursor.Last
	return window, nil
}

func (w inboundPageWindow) query(tx *gorm.DB, idColumn string) *gorm.DB {
	if w.last > 0 {
		if w.order == "desc" {
			tx = tx.Where(idColumn+" < ?", w.last)
		} else {
			tx = tx.Where(idColumn+" > ?", w.last)
		}
	}
	return tx.Order(idColumn + " " + w.order).Offset(w.offset).Limit(w.limit + 1)
}

func (w inboundPageWindow) next(last uint) string {
	raw, _ := json.Marshal(inboundCursor{Scope: w.scope, Last: last})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func inboundListenExpr(db *gorm.DB) string {
	if db.Dialector.Name() == "postgres" {
		return "NULLIF(convert_from(inbounds.options, 'UTF8'), '')::jsonb ->> 'listen'"
	}
	return "CASE WHEN json_valid(CAST(inbounds.options AS TEXT)) THEN json_extract(CAST(inbounds.options AS TEXT), '$.listen') END"
}

// inboundDisplayOptions decodes only the fields read by the old list, keeping
// invalid types from changing the ShadowTLS and Shadowsocks capability rules.
func (s *InboundService) inboundDisplayOptions(kind string, raw json.RawMessage) (listen string, port *uint16, userCapable bool, err error) {
	var options map[string]json.RawMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &options); err != nil {
			return "", nil, false, err
		}
	}
	_ = json.Unmarshal(options["listen"], &listen)
	_ = json.Unmarshal(options["listen_port"], &port)
	var version uint
	var managed bool
	_ = json.Unmarshal(options["version"], &version)
	_ = json.Unmarshal(options["managed"], &managed)
	return listen, port, s.hasUser(kind) && (kind != "shadowtls" || version >= 3) && (kind != "shadowsocks" || !managed), nil
}

func (s *InboundService) InboundPage(ctx context.Context, req InboundPageRequest) (*InboundPageResponse, *ClientResourceError) {
	q := strings.ToLower(strings.TrimSpace(req.Q))
	kind := strings.TrimSpace(req.Type)
	state := strings.TrimSpace(req.State)
	if state == "" {
		state = "all"
	}
	if state != "all" && state != "on" && state != "off" {
		return nil, clientFieldErr("INVALID_FILTER", "state", "state must be all, on or off")
	}
	if len(q) > 256 || len(kind) > 128 {
		return nil, clientFieldErr("INVALID_FILTER", "q", "inbound filter is too long")
	}
	if req.Sort != "" && req.Sort != "id" {
		return nil, clientFieldErr("INVALID_SORT", "sort", "sort must be id")
	}
	order := strings.ToLower(req.Order)
	if order == "" {
		order = "asc"
	}
	if order != "asc" && order != "desc" {
		return nil, clientFieldErr("INVALID_SORT", "order", "order must be asc or desc")
	}
	window, ce := prepareInboundWindow(req.InboundPagination, 10, order, "inbounds-v1", q, kind, state, order)
	if ce != nil {
		return nil, ce
	}

	result := &InboundPageResponse{Items: []InboundListItem{}, Types: []string{}}
	err := database.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var kinds []struct {
			Type  string
			Count int64
		}
		if err := tx.Model(&model.Inbound{}).Select("type, COUNT(*) AS count").Group("type").Order("type ASC").Scan(&kinds).Error; err != nil {
			return err
		}
		for _, kind := range kinds {
			result.Types = append(result.Types, kind.Type)
			result.TotalAll += kind.Count
		}
		result.Total = result.TotalAll
		query := tx.Model(&model.Inbound{})
		if q != "" {
			pattern := "%" + escapeClientLike(q) + "%"
			query = query.Where("(LOWER(inbounds.tag) LIKE ? ESCAPE '!' OR LOWER(inbounds.type) LIKE ? ESCAPE '!' OR LOWER("+inboundListenExpr(tx)+") LIKE ? ESCAPE '!')", pattern, pattern, pattern)
		}
		if kind != "" {
			query = query.Where("inbounds.type = ?", kind)
		}
		if state != "all" {
			query = query.Where("COALESCE(inbounds.enable, FALSE) = ?", state == "on")
		}
		if q != "" || kind != "" || state != "all" {
			if err := query.Count(&result.Total).Error; err != nil {
				return err
			}
		}
		if int64(window.offset) >= result.Total {
			return nil
		}
		var rows []struct {
			ID            uint
			Type          string
			Tag           string
			Enable        bool
			TLSID         uint
			TLSName       string
			Options       json.RawMessage
			ProxyProtocol json.RawMessage
		}
		if err := window.query(query, "inbounds.id").
			Select("inbounds.id, inbounds.type, inbounds.tag, inbounds.enable, inbounds.tls_id, tls.name AS tls_name, inbounds.options, inbounds.proxy_protocol").
			Joins("LEFT JOIN tls ON tls.id = inbounds.tls_id").Scan(&rows).Error; err != nil {
			return err
		}
		if len(rows) > window.limit {
			rows = rows[:window.limit]
			result.NextCursor = window.next(rows[len(rows)-1].ID)
		}
		ids := make([]uint, 0, len(rows))
		for _, row := range rows {
			listen, port, capable, err := s.inboundDisplayOptions(row.Type, row.Options)
			if err != nil {
				return err
			}
			item := InboundListItem{
				ID: row.ID, Type: row.Type, Tag: row.Tag, Enable: row.Enable, TLSID: row.TLSID, TLSName: row.TLSName,
				Listen: listen, ListenPort: port,
			}
			if len(row.ProxyProtocol) > 0 {
				_ = json.Unmarshal(row.ProxyProtocol, &item.ProxyProtocol)
			}
			if capable {
				ids = append(ids, row.ID)
				zero := int64(0)
				item.UserCount = &zero
			}
			result.Items = append(result.Items, item)
		}
		if len(ids) == 0 {
			return nil
		}
		var counts []struct {
			InboundID uint
			Count     int64
		}
		if err := tx.Table("client_inbounds").Select("inbound_id, COUNT(*) AS count").
			Joins("JOIN clients ON clients.id = client_inbounds.client_id").
			Where("inbound_id IN ?", ids).Group("inbound_id").Scan(&counts).Error; err != nil {
			return err
		}
		countsByID := make(map[uint]int64, len(counts))
		for _, count := range counts {
			countsByID[count.InboundID] = count.Count
		}
		for i := range result.Items {
			item := &result.Items[i]
			if item.UserCount != nil {
				*item.UserCount = countsByID[item.ID]
			}
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, clientDBError("load inbound page", err)
	}
	markInboundPageOnlines(result.Items)
	return result, nil
}

// Use the published inbound tags only. The snapshot is immutable after
// publication, and the lookup map contains only the current page's tags.
func markInboundPageOnlines(items []InboundListItem) {
	if len(items) == 0 {
		return
	}
	statsMu.Lock()
	snapshot := onlineResources
	statsMu.Unlock()
	if snapshot == nil {
		return
	}
	pending := make(map[string]int, len(items))
	for i := range items {
		pending[items[i].Tag] = i
	}
	for _, tag := range snapshot.Inbound {
		if i, found := pending[tag]; found {
			items[i].Online = true
			delete(pending, tag)
			if len(pending) == 0 {
				break
			}
		}
	}
}

func (s *InboundService) InboundClients(ctx context.Context, id uint, req InboundPagination) (*InboundClientsResponse, *ClientResourceError) {
	window, ce := prepareInboundWindow(req, 20, "asc", "inbound-clients-v1", fmt.Sprint(id))
	if ce != nil {
		return nil, ce
	}
	result := &InboundClientsResponse{Items: []InboundClientItem{}}
	err := database.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var inbound model.Inbound
		if err := tx.Select("type", "options").Take(&inbound, "id = ?", id).Error; err != nil {
			return err
		}
		_, _, capable, err := s.inboundDisplayOptions(inbound.Type, inbound.Options)
		if err != nil || !capable {
			return err
		}
		result.UserCapable = true
		query := tx.Model(&model.Client{}).
			Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
			Where("client_inbounds.inbound_id = ?", id)
		if err := query.Count(&result.Total).Error; err != nil {
			return err
		}
		if int64(window.offset) >= result.Total {
			return nil
		}
		if err := window.query(query, "clients.id").Select("clients.id, clients.name").Scan(&result.Items).Error; err != nil {
			return err
		}
		if len(result.Items) > window.limit {
			result.Items = result.Items[:window.limit]
			result.NextCursor = window.next(result.Items[len(result.Items)-1].ID)
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, clientErr("NOT_FOUND", "inbound not found")
	}
	if err != nil {
		return nil, clientDBError("load inbound clients", err)
	}
	return result, nil
}
