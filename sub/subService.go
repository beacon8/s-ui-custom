package sub

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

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

func (s *SubService) getClientLinks(client *model.Client) ([]string, error) {
	clientInfo := ""
	subShowInfo, _ := s.SettingService.GetSubShowInfo()
	if subShowInfo {
		clientInfo = s.getClientInfo(client)
	}
	links, err := dropDisabledLinks(client.Links)
	if err != nil {
		return nil, err
	}
	return s.LinkService.GetLinks(&links, "all", clientInfo), nil
}

// getClientLinksForGroup uses the same effective relay entries as the JSON and
// Clash builders. A group without assignments keeps the legacy stored links.
func (s *SubService) getClientLinksForGroup(client *model.Client, groupID uint) ([]string, error) {
	resolver, err := newRelayResolver(groupID)
	if err != nil {
		return nil, err
	}
	if !resolver.hasAssignments() {
		return s.getClientLinks(client)
	}
	clientInfo := ""
	subShowInfo, _ := s.SettingService.GetSubShowInfo()
	if subShowInfo {
		clientInfo = s.getClientInfo(client)
	}
	links, err := dropDisabledLinks(client.Links)
	if err != nil {
		return nil, err
	}
	replacements, err := resolver.localReplacements(client, "")
	if err != nil {
		return nil, err
	}
	return s.LinkService.GetLinksWithLocalReplacement(&links, "all", clientInfo, replacements), nil
}

// dropDisabledLinks removes the local links of disabled inbounds. They stay
// stored on the client so that enabling the inbound again brings them back.
func dropDisabledLinks(raw json.RawMessage) (json.RawMessage, error) {
	var disabled []string
	err := database.GetDB().Model(model.Inbound{}).Where("enable = ?", false).Pluck("tag", &disabled).Error
	if err != nil || len(disabled) == 0 {
		return raw, err
	}
	var links []Link
	if json.Unmarshal(raw, &links) != nil {
		return raw, nil
	}
	kept := links[:0]
	for _, link := range links {
		if link.Type != "local" || !slices.Contains(disabled, link.Remark) {
			kept = append(kept, link)
		}
	}
	return json.Marshal(kept)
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
	now := time.Now().Unix()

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
