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
// Authorization runs on every request against the current database state, then
// a batch snapshot is assembled and the render result is served from the
// bounded, dependency-keyed cache/coalescer.
func (s *GroupSubService) GroupContent(subID, token, format string) (*string, []string, error) {
	group, err := service.LoadSubscriptionGroupForAccess(nil, subID, token)
	if err != nil || group.Revoked {
		return nil, nil, common.NewError("subscription not found")
	}
	needInbounds := format == "json" || format == "clash"
	batch, err := service.LoadSubscriptionGroupBatch(database.GetDB(), group, needInbounds)
	if err != nil {
		return nil, nil, err
	}
	key := subscriptionRenderKey("group:"+strconv.FormatUint(uint64(group.Id), 10), format, batch)
	return subscriptionCache.getOrRender(key, func() (*string, []string, error) {
		return s.renderGroupContent(batch, format)
	})
}

func (s *GroupSubService) renderGroupContent(batch *service.SubscriptionBatchData, format string) (*string, []string, error) {
	clients := batch.Clients
	headers := s.groupHeadersWithInterval(batch.Group, clients, batch.Settings.Updates)
	env := newSubscriptionRenderEnv(batch.Settings)
	resolver := newRelayResolverFromEntries(batch.RelayByInbound)
	switch format {
	case "json":
		inbounds := make([][]*model.Inbound, len(clients))
		for i, client := range clients {
			inbounds[i] = resolver.applyAll(batch.InboundsByClient[client.Id])
		}
		return s.JsonService.getJsonForClientsWithEnv(env, clients, inbounds, headers)
	case "clash":
		inbounds := make([][]*model.Inbound, len(clients))
		for i, client := range clients {
			inbounds[i] = resolver.applyAll(batch.InboundsByClient[client.Id])
		}
		return s.ClashService.getClashForClientsWithEnv(env, clients, inbounds, headers)
	case "happ":
		return s.groupLinksWithEnv(batch, headers, happLinks, env, resolver)
	default:
		return s.groupLinksWithEnv(batch, headers, nil, env, resolver)
	}
}

func (s *GroupSubService) groupLinksWithEnv(batch *service.SubscriptionBatchData, headers []string, transform func([]string) []string, env *subscriptionRenderEnv, resolver *relayResolver) (*string, []string, error) {
	links := make([]string, 0, len(batch.Clients)*2)
	for _, client := range batch.Clients {
		clientLinks, err := s.SubService.renderClientLinks(
			client,
			batch.LinksByClient[client.Id],
			batch.InboundsByClient[client.Id],
			resolver,
			batch.DisabledInboundTags,
			env.settings.ShowInfo,
			env.memo,
		)
		if err != nil {
			return nil, nil, err
		}
		links = append(links, clientLinks...)
	}
	if transform != nil {
		links = transform(links)
	}
	result := strings.Join(links, "\n")
	if env.settings.Encode {
		result = base64.StdEncoding.EncodeToString([]byte(result))
	}
	return &result, headers, nil
}

func (s *GroupSubService) groupHeaders(group *model.SubscriptionGroup, clients []*model.Client) []string {
	interval, _ := s.SubService.SettingService.GetSubUpdates()
	return s.groupHeadersWithInterval(group, clients, interval)
}

func (s *GroupSubService) groupHeadersWithInterval(group *model.SubscriptionGroup, clients []*model.Client, interval int) []string {
	title := ""
	if group != nil {
		title = group.Name
	}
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

// PersonalContent returns only the member's own current configuration. The
// member capability and client enable flag are checked fresh before the
// dependency snapshot and cache lookup.
func (s *GroupSubService) PersonalContent(subID, token, format string) (*string, []string, error) {
	member, err := service.LoadSubscriptionMemberForAccess(nil, subID, token)
	if err != nil || member.Revoked {
		return nil, nil, common.NewError("subscription not found")
	}
	batch, err := service.LoadSubscriptionMemberBatch(database.GetDB(), member, true)
	if err != nil {
		return nil, nil, err
	}
	key := subscriptionRenderKey(
		"member:"+strconv.FormatUint(uint64(member.Id), 10)+":"+strconv.FormatUint(uint64(member.GroupId), 10)+":"+strconv.FormatUint(uint64(member.ClientId), 10),
		format,
		batch,
	)
	return subscriptionCache.getOrRender(key, func() (*string, []string, error) {
		return s.renderPersonalContent(batch, format)
	})
}

func (s *GroupSubService) renderPersonalContent(batch *service.SubscriptionBatchData, format string) (*string, []string, error) {
	client := batch.Clients[0]
	env := newSubscriptionRenderEnv(batch.Settings)
	resolver := newRelayResolverFromEntries(batch.RelayByInbound)
	headers := util.GetHeaders(client, env.settings.Updates)
	inbounds := resolver.applyAll(batch.InboundsByClient[client.Id])
	switch format {
	case "json":
		return s.JsonService.getJsonForClientsWithEnv(env, []*model.Client{client}, [][]*model.Inbound{inbounds}, headers)
	case "clash":
		return s.ClashService.getClashForClientsWithEnv(env, []*model.Client{client}, [][]*model.Inbound{inbounds}, headers)
	case "happ":
		links, err := s.SubService.renderClientLinks(client, batch.LinksByClient[client.Id], batch.InboundsByClient[client.Id], resolver, batch.DisabledInboundTags, env.settings.ShowInfo, env.memo)
		if err != nil {
			return nil, nil, err
		}
		return s.personalLinksResult(happLinks(links), headers, env.settings.Encode)
	default:
		links, err := s.SubService.renderClientLinks(client, batch.LinksByClient[client.Id], batch.InboundsByClient[client.Id], resolver, batch.DisabledInboundTags, env.settings.ShowInfo, env.memo)
		if err != nil {
			return nil, nil, err
		}
		return s.personalLinksResult(links, headers, env.settings.Encode)
	}
}

func (s *GroupSubService) personalLinksResult(links, headers []string, encode bool) (*string, []string, error) {
	result := strings.Join(links, "\n")
	if encode {
		result = base64.StdEncoding.EncodeToString([]byte(result))
	}
	return &result, headers, nil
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
	clientIDs := make([]uint, 0, len(members))
	for _, member := range members {
		clientIDs = append(clientIDs, member.ClientId)
	}
	clientsByID, err := service.LoadSubscriptionClientsByIDs(database.GetDB(), clientIDs)
	if err != nil {
		return nil, err
	}
	for _, member := range members {
		client := model.Client{}
		if found, ok := clientsByID[member.ClientId]; ok && found != nil {
			client = *found
		}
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
	counts, err := service.SubscriptionGroupMemberCounts(database.GetDB())
	if err != nil {
		return nil, err
	}
	for _, group := range groups {
		out = append(out, GroupSummary{
			Id: group.Id, SubscriptionID: group.SubID, ShortCode: group.ShortCode,
			Name: group.Name, CustomerName: group.CustomerName, BatchId: group.BatchId,
			Revoked: group.Revoked, CreatedAt: group.CreatedAt, MemberCount: int(counts[group.Id]),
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
