package api

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type relayInboundOption struct {
	ID  uint   `json:"id"`
	Tag string `json:"tag"`
}

type relayInboundOptions struct {
	Items           []relayInboundOption `json:"items"`
	NextAfter       uint                 `json:"nextAfter,omitempty"`
	Unbound         bool                 `json:"unbound"`
	MemberNames     []string             `json:"memberNames,omitempty"`
	NextMemberAfter uint                 `json:"nextMemberAfter,omitempty"`
}

func (a *ApiService) GetRelayInboundOptions(c *gin.Context) {
	groupID, groupErr := strconv.ParseUint(c.Query("groupId"), 10, strconv.IntSize-1)
	after, afterErr := strconv.ParseUint(c.DefaultQuery("after", "0"), 10, strconv.IntSize-1)
	inboundID, inboundErr := strconv.ParseUint(c.DefaultQuery("inboundId", "0"), 10, strconv.IntSize-1)
	memberAfter, memberAfterErr := strconv.ParseUint(c.DefaultQuery("memberAfter", "0"), 10, strconv.IntSize-1)
	defaultLimit := "25"
	if inboundID > 0 {
		defaultLimit = "20"
	}
	limit, limitErr := strconv.Atoi(c.DefaultQuery("limit", defaultLimit))
	q := strings.TrimSpace(c.Query("q"))
	if groupID == 0 || groupErr != nil || afterErr != nil || inboundErr != nil || memberAfterErr != nil || limitErr != nil ||
		limit < 1 || limit > 50 || len(q) > 256 || (inboundID > 0 && (after > 0 || q != "")) || (inboundID == 0 && memberAfter > 0) {
		jsonMsg(c, "relayInboundOptions", common.NewError("invalid inbound options query"))
		return
	}
	result := relayInboundOptions{Items: make([]relayInboundOption, 0)}
	err := database.GetDB().WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var group model.SubscriptionGroup
		if err := tx.Select("id").Take(&group, "id = ?", groupID).Error; err != nil {
			return err
		}
		// Use the complete live group membership, including disabled/revoked
		// members as before. Ignore legacy client JSON and orphaned relations.
		groupInbounds := tx.Table("subscription_members AS sm").
			Joins("JOIN clients AS member ON member.id = sm.client_id").
			Joins("JOIN client_inbounds AS ci ON ci.client_id = member.id").
			Where("sm.group_id = ?", groupID)
		bound := groupInbounds.Session(&gorm.Session{}).
			Joins("JOIN inbounds AS live ON live.id = ci.inbound_id")
		var hasBound bool
		if err := tx.Raw("SELECT EXISTS (?)", bound.Select("1")).Scan(&hasBound).Error; err != nil {
			return err
		}
		result.Unbound = !hasBound
		options := tx.Table("inbounds").Select("inbounds.id, inbounds.tag")
		if hasBound {
			options = options.Where("inbounds.id IN (?)", bound.Select("ci.inbound_id"))
		}
		if inboundID > 0 {
			// Backfill exactly the selected inbound and its ordered member preview.
			if err := options.Where("inbounds.id = ?", inboundID).Limit(1).Scan(&result.Items).Error; err != nil {
				return err
			}
			if len(result.Items) == 0 || !hasBound {
				return nil
			}
			// Membership IDs are unique and preserve subscription group order.
			var members []struct {
				ID   uint
				Name string
			}
			if err := groupInbounds.Select("sm.id, member.name").
				Where("ci.inbound_id = ? AND sm.id > ?", inboundID, memberAfter).
				Order("sm.id").Limit(limit + 1).Scan(&members).Error; err != nil {
				return err
			}
			if len(members) > limit {
				members = members[:limit]
				result.NextMemberAfter = members[limit-1].ID
			}
			for _, member := range members {
				result.MemberNames = append(result.MemberNames, member.Name)
			}
			return nil
		}
		if q != "" {
			literal := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.ToLower(q))
			options = options.Where("LOWER(inbounds.tag) LIKE ? ESCAPE '!'", "%"+literal+"%")
		}
		if err := options.Where("inbounds.id > ?", after).Order("inbounds.id").Limit(limit + 1).Scan(&result.Items).Error; err != nil {
			return err
		}
		if len(result.Items) > limit {
			result.Items = result.Items[:limit]
			result.NextAfter = result.Items[limit-1].ID
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			jsonMsg(c, "relayInboundOptions", common.NewError("subscription group not found"))
			return
		}
		logger.Warning("relay inbound options read failed:", err)
		jsonMsg(c, "relayInboundOptions", common.NewError("unable to load inbound options"))
		return
	}
	jsonObj(c, result, nil)
}
