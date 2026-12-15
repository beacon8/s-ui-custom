package sub

import (
	"encoding/base64"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"
)

// GroupSubService serves both new token-protected routes. Group and personal
// links share the existing single-client builders, so formats and disable
// rules stay identical; only the set of clients and the authorization differ.
type GroupSubService struct {
	SubService
	JsonService
	ClashService
}

func (s *GroupSubService) groupClients(subID, token string) (*model.SubscriptionGroup, []*model.Client, error) {
	group, err := service.LoadSubscriptionGroupForAccess(nil, subID, token)
	if err != nil || group.Revoked {
		return nil, nil, common.NewError("subscription not found")
	}
	clients, err := service.SubscriptionGroupClients(nil, group.Id)
	if err != nil {
		return nil, nil, err
	}
	return group, clients, nil
}

func (s *GroupSubService) memberClient(subID, token string) (*model.Client, error) {
	member, err := service.LoadSubscriptionMemberForAccess(nil, subID, token)
	if err != nil || member.Revoked {
		return nil, common.NewError("subscription not found")
	}
	return s.SubService.getClientByID(member.ClientId)
}

// GroupContent returns one complete group response in the requested format.
func (s *GroupSubService) GroupContent(subID, token, format string) (*string, []string, error) {
	group, clients, err := s.groupClients(subID, token)
	if err != nil {
		return nil, nil, err
	}
	headers := s.groupHeaders(group, clients)
	resolver, err := newRelayResolver(group.Id)
	if err != nil {
		return nil, nil, err
	}
	switch format {
	case "json":
		inbounds := make([][]*model.Inbound, len(clients))
		for i, client := range clients {
			inbounds[i], err = GetClientInbounds(client)
			if err != nil {
				return nil, nil, err
			}
			inbounds[i] = resolver.applyAll(inbounds[i])
		}
		return s.JsonService.GetJsonForClients(clients, inbounds, headers)
	case "clash":
		inbounds := make([][]*model.Inbound, len(clients))
		for i, client := range clients {
			inbounds[i], err = GetClientInbounds(client)
			if err != nil {
				return nil, nil, err
			}
			inbounds[i] = resolver.applyAll(inbounds[i])
		}
		return s.ClashService.GetClashForClients(clients, inbounds, headers)
	case "happ":
		return s.groupLinks(clients, group.Id, headers, happLinks)
	default:
		return s.groupLinks(clients, group.Id, headers, nil)
	}
}

func (s *GroupSubService) groupLinks(clients []*model.Client, groupID uint, headers []string, transform func([]string) []string) (*string, []string, error) {
	var links []string
	for _, client := range clients {
		clientLinks, err := s.SubService.getClientLinksForGroup(client, groupID)
		if err != nil {
			return nil, nil, err
		}
		links = append(links, clientLinks...)
	}
	if transform != nil {
		links = transform(links)
	}
	result := strings.Join(links, "\n")
	subEncode, _ := s.SubService.SettingService.GetSubEncode()
	if subEncode {
		result = base64.StdEncoding.EncodeToString([]byte(result))
	}
	return &result, headers, nil
}

func (s *GroupSubService) groupHeaders(group *model.SubscriptionGroup, clients []*model.Client) []string {
	interval, _ := s.SubService.SettingService.GetSubUpdates()
	title := group.Name
	if strings.TrimSpace(title) == "" {
		title = "Subscription"
	}
	// Traffic is deliberately omitted from every subscription response. The
	// group header can only state an expiry when every member has one; mixing
	// finite and permanent members would make a single date misleading.
	expiry := int64(0)
	bounded := len(clients) > 0
	for _, client := range clients {
		if client.Expiry <= 0 {
			bounded = false
			break
		}
		if expiry == 0 || client.Expiry < expiry {
			expiry = client.Expiry
		}
	}
	userinfo := ""
	if bounded {
		synthetic := &model.Client{Name: title, Remark: title, Expiry: expiry}
		userinfo = util.GetHeaders(synthetic, interval)[0]
	}
	return []string{userinfo, strconv.Itoa(interval), title}
}

// PersonalContent returns only the member's own current configuration.
func (s *GroupSubService) PersonalContent(subID, token, format string) (*string, []string, error) {
	client, err := s.memberClient(subID, token)
	if err != nil {
		return nil, nil, err
	}
	member, err := service.LoadSubscriptionMemberForAccess(nil, subID, token)
	if err != nil || member.Revoked {
		return nil, nil, common.NewError("subscription not found")
	}
	inbounds, err := GetClientInbounds(client)
	if err != nil {
		return nil, nil, err
	}
	resolver, err := newRelayResolver(member.GroupId)
	if err != nil {
		return nil, nil, err
	}
	inbounds = resolver.applyAll(inbounds)
	headers := s.SubService.getClientHeaders(client)
	switch format {
	case "json":
		return s.JsonService.GetJsonForClients([]*model.Client{client}, [][]*model.Inbound{inbounds}, headers)
	case "clash":
		return s.ClashService.GetClashForClients([]*model.Client{client}, [][]*model.Inbound{inbounds}, headers)
	case "happ":
		links, err := s.SubService.getClientLinksForGroup(client, member.GroupId)
		if err != nil {
			return nil, nil, err
		}
		links = happLinks(links)
		result := strings.Join(links, "\n")
		subEncode, _ := s.SubService.SettingService.GetSubEncode()
		if subEncode {
			result = base64.StdEncoding.EncodeToString([]byte(result))
		}
		return &result, headers, nil
	default:
		links, err := s.SubService.getClientLinksForGroup(client, member.GroupId)
		if err != nil {
			return nil, nil, err
		}
		result := strings.Join(links, "\n")
		subEncode, _ := s.SubService.SettingService.GetSubEncode()
		if subEncode {
			result = base64.StdEncoding.EncodeToString([]byte(result))
		}
		return &result, headers, nil
	}
}

// GroupSummary is the admin view of one group. Links are only filled for an
// explicit authorised read.
type GroupSummary struct {
	Id             uint            `json:"id"`
	SubscriptionID string          `json:"subscriptionId"`
	ShortCode      string          `json:"shortCode,omitempty"`
	Name           string          `json:"name"`
	CustomerName   string          `json:"customerName"`
	BatchId        string          `json:"batchId"`
	Revoked        bool            `json:"revoked"`
	CreatedAt      int64           `json:"createdAt"`
	MemberCount    int             `json:"memberCount"`
	Link           string          `json:"link,omitempty"`
	ViewLink       string          `json:"viewLink,omitempty"`
	Members        []MemberSummary `json:"members,omitempty"`
}

type MemberSummary struct {
	Id             uint   `json:"id"`
	SubscriptionID string `json:"subscriptionId"`
	ShortCode      string `json:"shortCode,omitempty"`
	ClientID       uint   `json:"clientId"`
	ClientName     string `json:"clientName"`
	CustomerName   string `json:"customerName"`
	Enabled        bool   `json:"enabled"`
	Revoked        bool   `json:"revoked"`
	Link           string `json:"link,omitempty"`
	ViewLink       string `json:"viewLink,omitempty"`
}

func (s *GroupSubService) GroupSummary(groupID uint, hostname string) (*GroupSummary, error) {
	group, err := service.LoadSubscriptionGroup(nil, groupID)
	if err != nil {
		return nil, err
	}
	sum := &GroupSummary{
		Id: group.Id, SubscriptionID: group.SubID, ShortCode: group.ShortCode,
		Name: group.Name, CustomerName: group.CustomerName, BatchId: group.BatchId,
		Revoked: group.Revoked, CreatedAt: group.CreatedAt,
	}
	base, _ := service.SubscriptionLinkBase(hostname)
	if link, err := service.GroupSubscriptionLink(base, group); err == nil {
		sum.Link = link
	}
	if link, err := service.GroupViewLink(base, group); err == nil {
		sum.ViewLink = link
	}
	members, err := service.SubscriptionGroupMembers(nil, group.Id)
	if err != nil {
		return nil, err
	}
	sum.MemberCount = len(members)
	for _, member := range members {
		var client model.Client
		_ = database.GetDB().Select("id", "name", "enable").First(&client, member.ClientId).Error
		ms := MemberSummary{
			Id: member.Id, SubscriptionID: member.SubID, ShortCode: member.ShortCode,
			ClientID: member.ClientId, ClientName: client.Name,
			CustomerName: member.CustomerName, Enabled: client.Enable, Revoked: member.Revoked,
		}
		if link, err := service.MemberSubscriptionLink(base, member); err == nil {
			ms.Link = link
		}
		if link, err := service.MemberViewLink(base, member); err == nil {
			ms.ViewLink = link
		}
		sum.Members = append(sum.Members, ms)
	}
	return sum, nil
}

// ListGroups returns group metadata without links or members. Authorised
// per-group reads use GroupSummary, which is the only place links appear.
func (s *GroupSubService) ListGroups() ([]GroupSummary, error) {
	var groups []model.SubscriptionGroup
	if err := database.GetDB().Order("id desc").Find(&groups).Error; err != nil {
		return nil, err
	}
	out := make([]GroupSummary, 0, len(groups))
	for _, group := range groups {
		var count int64
		_ = database.GetDB().Model(model.SubscriptionMember{}).Where("group_id = ?", group.Id).Count(&count).Error
		out = append(out, GroupSummary{
			Id: group.Id, SubscriptionID: group.SubID, ShortCode: group.ShortCode,
			Name: group.Name, CustomerName: group.CustomerName, BatchId: group.BatchId,
			Revoked: group.Revoked, CreatedAt: group.CreatedAt, MemberCount: int(count),
		})
	}
	return out, nil
}

// MemberSearchItem is the minimal row returned by the cross-group member
// search: no tokens or subscription links are read.
type MemberSearchItem struct {
	MemberID       uint   `json:"memberId"`
	SubscriptionID string `json:"subscriptionId"`
	ClientID       uint   `json:"clientId"`
	ClientName     string `json:"clientName"`
	GroupID        uint   `json:"groupId"`
	GroupName      string `json:"groupName"`
	GroupSubID     string `json:"groupSubscriptionId"`
	Enabled        bool   `json:"enabled"`
	MemberRevoked  bool   `json:"memberRevoked"`
	GroupRevoked   bool   `json:"groupRevoked"`
	Status         string `json:"status"`
}

// SearchMembers searches members across every group by client name, optionally
// filtering by the effective status. Complete datasets are covered because the
// filter and pagination run in SQL.
func (s *GroupSubService) SearchMembers(query, status string, page, pageSize int) ([]MemberSearchItem, int64, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 10
	}
	base := database.GetDB().Table("subscription_members AS m").
		Joins("JOIN clients AS c ON c.id = m.client_id").
		Joins("JOIN subscription_groups AS g ON g.id = m.group_id")
	// LOWER on both sides: SQLite LIKE is case-insensitive for ASCII, PostgreSQL
	// LIKE is not, and the search box behaved differently across the two.
	if q := strings.TrimSpace(query); q != "" {
		base = base.Where("LOWER(c.name) LIKE ?", "%"+strings.ToLower(q)+"%")
	}
	switch status {
	case "active":
		base = base.Where("g.revoked = ? AND m.revoked = ? AND c.enable = ?", false, false, true)
	case "group_revoked":
		base = base.Where("g.revoked = ?", true)
	case "member_revoked":
		base = base.Where("g.revoked = ? AND m.revoked = ?", false, true)
	case "user_disabled":
		base = base.Where("g.revoked = ? AND m.revoked = ? AND c.enable = ?", false, false, false)
	}
	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []MemberSearchItem
	err := base.Select(`m.id AS member_id, m.sub_id AS subscription_id, m.client_id AS client_id,
			c.name AS client_name, c.enable AS enabled, m.revoked AS member_revoked,
			g.id AS group_id, g.name AS group_name, g.sub_id AS group_sub_id, g.revoked AS group_revoked`).
		Order("g.id DESC, c.name ASC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Scan(&rows).Error
	if err != nil {
		return nil, 0, err
	}
	for i := range rows {
		switch {
		case rows[i].GroupRevoked:
			rows[i].Status = "group_revoked"
		case rows[i].MemberRevoked:
			rows[i].Status = "member_revoked"
		case !rows[i].Enabled:
			rows[i].Status = "user_disabled"
		default:
			rows[i].Status = "active"
		}
	}
	return rows, total, nil
}
