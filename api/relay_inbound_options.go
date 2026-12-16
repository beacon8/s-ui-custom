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
	Items       []relayInboundOption `json:"items"`
	NextAfter   uint                 `json:"nextAfter,omitempty"`
	Unbound     bool                 `json:"unbound"`
	MemberNames []string             `json:"memberNames,omitempty"`
}

func (a *ApiService) GetRelayInboundOptions(c *gin.Context) {
	groupID, groupErr := strconv.ParseUint(c.Query("groupId"), 10, strconv.IntSize-1)
	after, afterErr := strconv.ParseUint(c.DefaultQuery("after", "0"), 10, strconv.IntSize-1)
	inboundID, inboundErr := strconv.ParseUint(c.DefaultQuery("inboundId", "0"), 10, strconv.IntSize-1)
	limit, limitErr := strconv.Atoi(c.DefaultQuery("limit", "25"))
	q := strings.TrimSpace(c.Query("q"))
	if groupID == 0 || groupErr != nil || afterErr != nil || inboundErr != nil || limitErr != nil ||
		limit < 1 || limit > 50 || len(q) > 256 || (inboundID > 0 && (after > 0 || q != "")) {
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
			return groupInbounds.Where("ci.inbound_id = ?", inboundID).Order("sm.id").Pluck("member.name", &result.MemberNames).Error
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
