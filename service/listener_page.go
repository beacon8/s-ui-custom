package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

type ListenerPageRequest struct {
	InboundPagination
	Q string
}

type ListenerPageResponse[T any] struct {
	Items      []T    `json:"items"`
	Total      int64  `json:"total"`
	TotalAll   int64  `json:"totalAll"`
	NextCursor string `json:"nextCursor"`
}

type ListenerListItem struct {
	ID         uint    `json:"id"`
	Type       string  `json:"type"`
	Tag        string  `json:"tag"`
	ListenPort *uint16 `json:"listen_port"`
}

type ServiceListItem struct {
	ListenerListItem
	Listen string `json:"listen"`
	TLSID  uint   `json:"tls_id"`
}

type EndpointListItem struct {
	ListenerListItem
	FirstAddress string `json:"firstAddress"`
	PeerCount    *int   `json:"peerCount"`
	Online       bool   `json:"online"`
}

type listenerPageRow struct {
	ID           uint
	Type         string
	Tag          string
	Port         string
	Listen       string
	TLSID        uint
	FirstAddress string
	PeerCount    *int
}

func (r listenerPageRow) item() ListenerListItem {
	item := ListenerListItem{ID: r.ID, Type: r.Type, Tag: r.Tag}
	if port, err := strconv.ParseUint(strings.TrimSpace(r.Port), 10, 16); err == nil {
		value := uint16(port)
		item.ListenPort = &value
	}
	return item
}

func (s *ServicesService) ServicePage(ctx context.Context, req ListenerPageRequest) (*ListenerPageResponse[ServiceListItem], *ClientResourceError) {
	return loadListenerPage(ctx, req, "services", func(row listenerPageRow) ServiceListItem {
		return ServiceListItem{ListenerListItem: row.item(), Listen: row.Listen, TLSID: row.TLSID}
	})
}

func (s *EndpointService) EndpointPage(ctx context.Context, req ListenerPageRequest) (*ListenerPageResponse[EndpointListItem], *ClientResourceError) {
	page, ce := loadListenerPage(ctx, req, "endpoints", func(row listenerPageRow) EndpointListItem {
		return EndpointListItem{ListenerListItem: row.item(), FirstAddress: row.FirstAddress, PeerCount: row.PeerCount}
	})
	if ce != nil {
		return nil, ce
	}
	markEndpointPageOnlines(page.Items)
	return page, nil
}

func loadListenerPage[T any](ctx context.Context, req ListenerPageRequest, table string, item func(listenerPageRow) T) (*ListenerPageResponse[T], *ClientResourceError) {
	q := strings.ToLower(strings.TrimSpace(req.Q))
	if len(q) > 256 {
		return nil, clientFieldErr("INVALID_FILTER", "q", "filter is too long")
	}
	window, ce := prepareInboundWindow(req.InboundPagination, 10, "asc", table+"-page-v1", q)
	if ce != nil {
		return nil, ce
	}
	result := &ListenerPageResponse[T]{Items: []T{}}
	err := database.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Table(table).Count(&result.TotalAll).Error; err != nil {
			return err
		}
		result.Total = result.TotalAll
		query := tx.Table(table)
		if q != "" {
			pattern := "%" + escapeClientLike(q) + "%"
			query = query.Where("LOWER(tag) LIKE ? ESCAPE '!' OR LOWER(type) LIKE ? ESCAPE '!'", pattern, pattern)
			if err := query.Count(&result.Total).Error; err != nil {
				return err
			}
		}
		if int64(window.offset) >= result.Total {
			return nil
		}
		var rows []listenerPageRow
		if err := window.query(query, "id").Select(listenerProjection(tx, table)).Scan(&rows).Error; err != nil {
			return err
		}
		if len(rows) > window.limit {
			rows = rows[:window.limit]
			result.NextCursor = window.next(rows[len(rows)-1].ID)
		}
		for _, row := range rows {
			result.Items = append(result.Items, item(row))
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, clientDBError("load "+table+" page", err)
	}
	return result, nil
}

const postgresListenerOptions = `(NULLIF(convert_from(options, 'UTF8'), '')::jsonb)`
const sqliteListenerOptions = `(CASE WHEN json_valid(CAST(options AS TEXT)) THEN CAST(options AS TEXT) END)`

func listenerProjection(db *gorm.DB, table string) string {
	const fields = `id, type, tag, `
	if db.Dialector.Name() == "postgres" {
		const opts = postgresListenerOptions
		const port = `CASE WHEN jsonb_typeof(` + opts + ` -> 'listen_port') IN ('number', 'string') THEN ` + opts + ` ->> 'listen_port' END AS port`
		if table == "services" {
			return fields + port + `, tls_id, CASE WHEN jsonb_typeof(` + opts + ` -> 'listen') = 'string' THEN ` + opts + ` ->> 'listen' END AS listen`
		}
		return fields + port + `, CASE WHEN jsonb_typeof(` + opts + ` -> 'address') = 'array' AND jsonb_typeof(` + opts + ` #> '{address,0}') = 'string' THEN ` + opts + ` #>> '{address,0}' END AS first_address, ` +
			`CASE WHEN jsonb_typeof(` + opts + ` -> 'peers') = 'array' THEN jsonb_array_length(` + opts + ` -> 'peers') END AS peer_count`
	}
	const opts = sqliteListenerOptions
	const port = `CASE WHEN json_type(` + opts + `, '$.listen_port') IN ('integer', 'text') THEN CAST(json_extract(` + opts + `, '$.listen_port') AS TEXT) END AS port`
	if table == "services" {
		return fields + port + `, tls_id, CASE WHEN json_type(` + opts + `, '$.listen') = 'text' THEN json_extract(` + opts + `, '$.listen') END AS listen`
	}
	return fields + port + `, CASE WHEN json_type(` + opts + `, '$.address[0]') = 'text' THEN json_extract(` + opts + `, '$.address[0]') END AS first_address, ` +
		`CASE WHEN json_type(` + opts + `, '$.peers') = 'array' THEN json_array_length(` + opts + `, '$.peers') END AS peer_count`
}

func markEndpointPageOnlines(items []EndpointListItem) {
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
		if _, on := snapshot.outboundIndex[items[i].Tag]; on {
			items[i].Online = true
		} else {
			pending[items[i].Tag] = i
		}
	}
	for _, tag := range snapshot.Inbound {
		if len(pending) == 0 {
			break
		}
		if i, on := pending[tag]; on {
			items[i].Online = true
			delete(pending, tag)
		}
	}
}

func (s *ServicesService) ServiceDetail(ctx context.Context, id uint) (map[string]any, *ClientResourceError) {
	var row model.Service
	err := database.GetDB().WithContext(ctx).Select("id", "type", "tag", "tls_id", "options").Take(&row, "id = ?", id).Error
	return listenerDetail("service", err, map[string]any{"id": row.Id, "type": row.Type, "tag": row.Tag, "tls_id": row.TlsId}, row.Options)
}

func (s *EndpointService) EndpointDetail(ctx context.Context, id uint) (map[string]any, *ClientResourceError) {
	var row model.Endpoint
	err := database.GetDB().WithContext(ctx).Select("id", "type", "tag", "ext", "options").Take(&row, "id = ?", id).Error
	return listenerDetail("endpoint", err, map[string]any{"id": row.Id, "type": row.Type, "tag": row.Tag, "ext": row.Ext}, row.Options)
}

func listenerDetail(kind string, err error, result map[string]any, raw json.RawMessage) (map[string]any, *ClientResourceError) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, clientErr("NOT_FOUND", kind+" not found")
	}
	if err != nil {
		return nil, clientDBError("load "+kind+" detail", err)
	}
	// Match GetAll's flattened JSON, including legacy option keys that overlap
	// with fixed columns. Lists use a separate projection of display fields.
	if raw != nil {
		var options map[string]json.RawMessage
		if err := json.Unmarshal(raw, &options); err != nil {
			return nil, clientDBError("load "+kind+" detail options", err)
		}
		for key, value := range options {
			result[key] = value
		}
	}
	return result, nil
}

type ServiceSSOptionsRequest struct {
	Q      string   `json:"q"`
	Cursor string   `json:"cursor"`
	Limit  int      `json:"limit"`
	Tags   []string `json:"tags"`
}

type ServiceSSOption struct {
	ID  uint   `json:"id"`
	Tag string `json:"tag"`
}

type ServiceSSOptionsResponse struct {
	Items      []ServiceSSOption `json:"items"`
	NextCursor string            `json:"nextCursor"`
}

func (s *ServicesService) ServiceSSOptions(ctx context.Context, req ServiceSSOptionsRequest) (*ServiceSSOptionsResponse, *ClientResourceError) {
	q := strings.ToLower(strings.TrimSpace(req.Q))
	if len(q) > 256 || len(req.Tags) > outboundOptionsMaxSelect {
		return nil, clientErr("INVALID_FILTER", "filter or selected tags exceeds the allowed size")
	}
	window, ce := prepareInboundWindow(InboundPagination{Limit: req.Limit, Cursor: req.Cursor}, 20, "asc", "service-ss-options-v1", q)
	if ce != nil {
		return nil, ce
	}
	result := &ServiceSSOptionsResponse{Items: []ServiceSSOption{}}
	query := database.GetDB().WithContext(ctx).Model(&model.Inbound{}).Where("type = ?", "shadowsocks")
	// GetAll omits users only for Shadowsocks with boolean managed=true.
	if query.Dialector.Name() == "postgres" {
		query = query.Where(postgresListenerOptions + ` -> 'managed' = 'true'::jsonb`)
	} else {
		query = query.Where(`json_type(` + sqliteListenerOptions + `, '$.managed') = 'true'`)
	}
	// Exact tag backfill shares the same eligibility filter as paginated search.
	if len(req.Tags) > 0 {
		query = query.Where("tag IN ?", req.Tags).Order("id ASC")
	} else {
		if q != "" {
			query = query.Where("LOWER(tag) LIKE ? ESCAPE '!'", "%"+escapeClientLike(q)+"%")
		}
		query = window.query(query, "id")
	}
	if err := query.Select("id", "tag").Scan(&result.Items).Error; err != nil {
		return nil, clientDBError("load service shadowsocks options", err)
	}
	if len(req.Tags) == 0 && len(result.Items) > window.limit {
		result.Items = result.Items[:window.limit]
		result.NextCursor = window.next(result.Items[window.limit-1].ID)
	}
	return result, nil
}
