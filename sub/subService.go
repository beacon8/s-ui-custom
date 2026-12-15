package sub

import (
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"
)

type SubService struct {
	service.SettingService
	LinkService
}

func (s *SubService) GetSubs(subId string) (*string, []string, error) {
	return s.getSubs(subId, nil)
}

func (s *SubService) getSubs(subId string, transform func([]string) []string) (*string, []string, error) {
	client, err := s.getClientBySubId(subId)
	if err != nil {
		return nil, nil, err
	}
	return s.getSubsForClient(client, transform)
}

// getSubsForClient generates the legacy link-list body for one already loaded
// client. Group and personal token routes use it too, so all three paths share
// the same enable/disabled-inbound/encoding rules.
func (s *SubService) getSubsForClient(client *model.Client, transform func([]string) []string) (*string, []string, error) {
	if service.SubscriptionClientExpired(client, subscriptionNowUnix()) {
		return nil, nil, common.NewError("subscription not found")
	}
	linksArray, err := s.getClientLinks(client)
	if err != nil {
		return nil, nil, err
	}
	if transform != nil {
		linksArray = transform(linksArray)
	}
	result := strings.Join(linksArray, "\n")
	headers := s.getClientHeaders(client)
	subEncode, _ := s.SettingService.GetSubEncode()
	if subEncode {
		result = base64.StdEncoding.EncodeToString([]byte(result))
	}
	return &result, headers, nil
}

func (s *SubService) projectedClientLinks(client *model.Client, inbounds []*model.Inbound, settings *service.SubscriptionSettingsSnapshot, memo *externalMemo) []string {
	if settings == nil {
		settings = service.DefaultSubscriptionSettingsSnapshot()
	}
	projected := service.SubscriptionLinksForClient(client, inbounds, settings.ProjectionHostname(), settings.RemarkPrefix)
	links := make([]Link, 0, len(projected))
	for _, item := range projected {
		links = append(links, Link{Type: item.Type, Remark: item.Remark, Uri: item.Uri})
	}
	return s.renderSnapshotLinks(client, links, settings.ShowInfo, memo)
}

func (s *SubService) getClientLinks(client *model.Client) ([]string, error) {
	inbounds, err := GetClientInbounds(client)
	if err != nil {
		return nil, err
	}
	settings, err := service.LoadSubscriptionSettingsSnapshot(database.GetDB())
	if err != nil {
		return nil, err
	}
	return s.projectedClientLinks(client, inbounds, settings, newExternalMemo()), nil
}

// getClientLinksForGroup uses the same effective relay entries as the JSON and
// Clash builders. Local links always come from the ordered 02A projection.
func (s *SubService) getClientLinksForGroup(client *model.Client, groupID uint) ([]string, error) {
	inbounds, err := GetClientInbounds(client)
	if err != nil {
		return nil, err
	}
	resolver, err := newRelayResolver(groupID)
	if err != nil {
		return nil, err
	}
	settings, err := service.LoadSubscriptionSettingsSnapshot(database.GetDB())
	if err != nil {
		return nil, err
	}
	return s.projectedClientLinks(client, resolver.applyAll(inbounds), settings, newExternalMemo()), nil
}

func (j *SubService) getClientBySubId(subId string) (*model.Client, error) {
	db := database.GetDB()
	client := &model.Client{}
	err := db.Model(model.Client{}).Where("enable = true and name = ?", subId).First(client).Error
	if err != nil {
		return nil, err
	}
	if legacySubscriptionBlocked(client) {
		return nil, common.NewError("this client uses a protected subscription link")
	}
	if service.SubscriptionClientExpired(client, subscriptionNowUnix()) {
		return nil, common.NewError("this client subscription has expired")
	}
	return client, nil
}

// getClientByID is the token-path loader. It deliberately does not apply the
// legacy-name protection: the member row is the authorization.
func (j *SubService) getClientByID(id uint) (*model.Client, error) {
	db := database.GetDB()
	client := &model.Client{}
	if err := db.Model(model.Client{}).Where("enable = true and id = ?", id).First(client).Error; err != nil {
		return nil, err
	}
	if service.SubscriptionClientExpired(client, subscriptionNowUnix()) {
		return nil, common.NewError("this client subscription has expired")
	}
	return client, nil
}

// legacySubscriptionBlocked reports whether a client has a subscription member
// row. Imported clients are protected from the old /<username> path as soon as
// the member row exists, even if the caller knows the client name.
func legacySubscriptionBlocked(client *model.Client) bool {
	if client == nil || client.Id == 0 {
		return false
	}
	var count int64
	if err := database.GetDB().Model(model.SubscriptionMember{}).Where("client_id = ?", client.Id).Count(&count).Error; err != nil {
		return true
	}
	return count > 0
}

func (s *SubService) getClientHeaders(client *model.Client) []string {
	updateInterval, _ := s.SettingService.GetSubUpdates()
	return util.GetHeaders(client, updateInterval)
}

func (s *SubService) getClientInfo(c *model.Client) string {
	now := subscriptionNowUnix()

	var result []string
	// Traffic is intentionally absent: customer-facing names and subscription
	// bodies must not reveal upload, download, quota or "unlimited" markers.
	if c.Expiry > 0 {
		result = append(result, fmt.Sprintf("%d%s⏳", (c.Expiry-now)/86400, "Days"))
	}
	if len(result) > 0 {
		return " " + strings.Join(result, " ")
	}
	return ""
}
