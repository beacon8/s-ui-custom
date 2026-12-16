package api

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	managedRouteRuleDefaultPageSize = 20
	managedRouteRuleMaxPageSize     = 100
)

type managedRouteRuleQuery struct {
	Q        string
	Page     int
	PageSize int
}

type managedRouteRuleResult struct {
	Items    []managedRouteRuleRow `json:"items"`
	Total    int                   `json:"total"`
	Page     int                   `json:"page"`
	PageSize int                   `json:"pageSize"`
}

// managedRouteRuleRow is a configured binding projection only. It deliberately
// carries no runtime/effective status: the core may be stopped or pending apply
// while the binding row is still committed.
type managedRouteRuleRow struct {
	ClientId    uint   `json:"clientId"`
	ClientName  string `json:"clientName"`
	OutboundId  uint   `json:"outboundId"`
	OutboundTag string `json:"outboundTag"`
	Binding     bool   `json:"binding"`
}

func parseManagedRouteRuleQuery(c *gin.Context) (managedRouteRuleQuery, *service.ClientResourceError) {
	q := strings.TrimSpace(c.Query("q"))
	if len(q) > 200 {
		return managedRouteRuleQuery{}, &service.ClientResourceError{Code: "BAD_REQUEST", Field: "q", Message: "q is too long"}
	}
	page := 1
	pageSize := managedRouteRuleDefaultPageSize
	if raw := strings.TrimSpace(c.Query("page")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return managedRouteRuleQuery{}, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "page", Message: "page must be a positive integer"}
		}
		page = n
	}
	if raw := strings.TrimSpace(c.Query("pageSize")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > managedRouteRuleMaxPageSize {
			return managedRouteRuleQuery{}, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "pageSize", Message: fmt.Sprintf("pageSize must be between 1 and %d", managedRouteRuleMaxPageSize)}
		}
		pageSize = n
	}
	return managedRouteRuleQuery{Q: q, Page: page, PageSize: pageSize}, nil
}

func escapeLikePattern(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(strings.ToLower(value))
}

func managedRouteRuleFilter(query *gorm.DB, q string) *gorm.DB {
	if q == "" {
		return query
	}
	pattern := "%" + escapeLikePattern(q) + "%"
	return query.Where(`(LOWER(COALESCE(clients.name, '')) LIKE ? ESCAPE '\' OR LOWER(COALESCE(outbounds.tag, '')) LIKE ? ESCAPE '\')`, pattern, pattern)
}

func queryManagedRouteRules(db *gorm.DB, req managedRouteRuleQuery) (*managedRouteRuleResult, error) {
	base := db.Table("client_egress_bindings").
		Joins("JOIN clients ON clients.id = client_egress_bindings.client_id").
		Joins("JOIN outbounds ON outbounds.id = client_egress_bindings.outbound_id")

	var incomplete int64
	if err := db.Table("client_egress_bindings").
		Joins("LEFT JOIN clients ON clients.id = client_egress_bindings.client_id").
		Joins("LEFT JOIN outbounds ON outbounds.id = client_egress_bindings.outbound_id").
		Where("clients.id IS NULL OR outbounds.id IS NULL OR TRIM(COALESCE(clients.name, '')) = '' OR TRIM(COALESCE(outbounds.tag, '')) = ''").
		Count(&incomplete).Error; err != nil {
		return nil, err
	}
	if incomplete > 0 {
		return nil, common.NewError("managed route bindings reference incomplete client or outbound data")
	}

	var total int64
	countQuery := managedRouteRuleFilter(db.Table("client_egress_bindings").
		Joins("JOIN clients ON clients.id = client_egress_bindings.client_id").
		Joins("JOIN outbounds ON outbounds.id = client_egress_bindings.outbound_id"), req.Q)
	if err := countQuery.Count(&total).Error; err != nil {
		return nil, err
	}

	var rows []struct {
		ClientId    uint   `gorm:"column:client_id"`
		ClientName  string `gorm:"column:client_name"`
		OutboundId  uint   `gorm:"column:outbound_id"`
		OutboundTag string `gorm:"column:outbound_tag"`
	}
	listQuery := managedRouteRuleFilter(base.
		Select("client_egress_bindings.client_id AS client_id, clients.name AS client_name, client_egress_bindings.outbound_id AS outbound_id, outbounds.tag AS outbound_tag"), req.Q)
	if err := listQuery.Order("client_egress_bindings.client_id ASC").
		Limit(req.PageSize).Offset((req.Page - 1) * req.PageSize).Scan(&rows).Error; err != nil {
		return nil, err
	}

	items := make([]managedRouteRuleRow, 0, len(rows))
	for _, row := range rows {
		items = append(items, managedRouteRuleRow{
			ClientId:    row.ClientId,
			ClientName:  row.ClientName,
			OutboundId:  row.OutboundId,
			OutboundTag: row.OutboundTag,
			Binding:     true,
		})
	}
	return &managedRouteRuleResult{
		Items:    items,
		Total:    int(total),
		Page:     req.Page,
		PageSize: req.PageSize,
	}, nil
}

func (h *configSectionAPI) listManagedRouteRules(c *gin.Context) {
	req, ce := parseManagedRouteRuleQuery(c)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	db := database.GetDB()
	if db == nil {
		writeClientResourceError(c, &service.ClientResourceError{Code: "DB_ERROR", Message: "database is not initialized"})
		return
	}
	res, err := queryManagedRouteRules(db, req)
	if err != nil {
		jsonMsg(c, "managed route rules", err)
		return
	}
	c.Header("Cache-Control", "no-store")
	jsonObj(c, res, nil)
}
