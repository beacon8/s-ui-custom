package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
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
	Items              []managedRouteRuleRow `json:"items"`
	Total              int                   `json:"total"`
	Page               int                   `json:"page"`
	PageSize           int                   `json:"pageSize"`
	EffectiveAvailable bool                  `json:"effectiveAvailable"`
}

type managedRouteRuleRow struct {
	ClientId    uint                 `json:"clientId"`
	ClientName  string               `json:"clientName"`
	OutboundId  uint                 `json:"outboundId"`
	OutboundTag string               `json:"outboundTag"`
	Binding     bool                 `json:"binding"`
	Effective   bool                 `json:"effective"`
	RuleIndex   int                  `json:"ruleIndex"`
	Rule        managedRouteRuleSpec `json:"rule"`
}

type managedRouteRuleSpec struct {
	AuthUser []string `json:"auth_user"`
	Action   string   `json:"action"`
	Outbound string   `json:"outbound"`
}

type managedRouteRulePair struct {
	ClientName  string
	OutboundTag string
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

	effectivePairs, effectiveAvailable, err := effectiveManagedRoutePairs(db)
	if err != nil {
		return nil, err
	}
	items := make([]managedRouteRuleRow, 0, len(rows))
	for _, row := range rows {
		pair := managedRouteRulePair{ClientName: row.ClientName, OutboundTag: row.OutboundTag}
		index := 0
		if effectiveAvailable {
			index = effectivePairs[pair]
		}
		items = append(items, managedRouteRuleRow{
			ClientId:    row.ClientId,
			ClientName:  row.ClientName,
			OutboundId:  row.OutboundId,
			OutboundTag: row.OutboundTag,
			Binding:     true,
			Effective:   effectiveAvailable && index > 0,
			RuleIndex:   index,
			Rule: managedRouteRuleSpec{
				AuthUser: []string{row.ClientName},
				Action:   "route",
				Outbound: row.OutboundTag,
			},
		})
	}
	return &managedRouteRuleResult{
		Items:              items,
		Total:              int(total),
		Page:               req.Page,
		PageSize:           req.PageSize,
		EffectiveAvailable: effectiveAvailable,
	}, nil
}

// effectiveManagedRoutePairs mirrors service.injectManagedRouteRules without
// building the whole effective config: generated rules are inserted after the
// leading sniff/hijack-dns actions and keyed by (client name, outbound tag).
func effectiveManagedRoutePairs(db *gorm.DB) (map[managedRouteRulePair]int, bool, error) {
	index := make(map[managedRouteRulePair]int)
	var setting model.Setting
	res := db.Where("key = ?", "config").Limit(1).Find(&setting)
	if res.Error != nil {
		return index, false, res.Error
	}
	var rules []json.RawMessage
	if res.RowsAffected > 0 && strings.TrimSpace(setting.Value) != "" {
		var root map[string]json.RawMessage
		if err := json.Unmarshal([]byte(setting.Value), &root); err != nil {
			return index, false, nil
		}
		if rawRoute, ok := root["route"]; ok && len(bytes.TrimSpace(rawRoute)) > 0 && !bytes.Equal(bytes.TrimSpace(rawRoute), []byte("null")) {
			var route map[string]json.RawMessage
			if err := json.Unmarshal(rawRoute, &route); err != nil {
				return index, false, nil
			}
			if rawRules, ok := route["rules"]; ok && len(bytes.TrimSpace(rawRules)) > 0 && !bytes.Equal(bytes.TrimSpace(rawRules), []byte("null")) {
				if err := json.Unmarshal(rawRules, &rules); err != nil {
					return index, false, nil
				}
			}
		}
	}

	var bindings []struct {
		ClientName  string `gorm:"column:client_name"`
		OutboundTag string `gorm:"column:outbound_tag"`
	}
	if err := db.Table("client_egress_bindings").
		Select("clients.name AS client_name, outbounds.tag AS outbound_tag").
		Joins("JOIN clients ON clients.id = client_egress_bindings.client_id").
		Joins("JOIN outbounds ON outbounds.id = client_egress_bindings.outbound_id").
		Order("client_egress_bindings.client_id ASC").
		Scan(&bindings).Error; err != nil {
		return index, false, err
	}
	pairs := make(map[managedRouteRulePair]bool, len(bindings))
	for _, binding := range bindings {
		pairs[managedRouteRulePair{ClientName: binding.ClientName, OutboundTag: binding.OutboundTag}] = true
	}
	filtered := make([]json.RawMessage, 0, len(rules))
	for _, rule := range rules {
		if user, tag, ok := database.ExactManagedRulePair(rule); ok && pairs[managedRouteRulePair{ClientName: user, OutboundTag: tag}] {
			continue
		}
		filtered = append(filtered, rule)
	}
	insertAt := 0
	for insertAt < len(filtered) {
		var probe struct {
			Action string `json:"action"`
		}
		if err := json.Unmarshal(filtered[insertAt], &probe); err != nil {
			break
		}
		if probe.Action == "sniff" || probe.Action == "hijack-dns" {
			insertAt++
			continue
		}
		break
	}
	// Rule positions are 1-based for display; the generated block starts
	// immediately after the leading sniff/hijack-dns rules. The first generated
	// rule wins when two clients share a name and route to different outbounds.
	mergedIndex := insertAt
	for _, binding := range bindings {
		mergedIndex++
		pair := managedRouteRulePair{ClientName: binding.ClientName, OutboundTag: binding.OutboundTag}
		if _, exists := index[pair]; !exists {
			index[pair] = mergedIndex
		}
	}
	return index, true, nil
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
