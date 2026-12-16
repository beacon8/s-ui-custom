package api

import (
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/gin-gonic/gin"
)

type dnsOption struct {
	ID  uint   `json:"id"`
	Tag string `json:"tag"`
}

type dnsOptionPage struct {
	Items      []dnsOption `json:"items"`
	NextCursor string      `json:"nextCursor"`
}

func registerDNSOptionRoutes(g *gin.RouterGroup) {
	g.POST("/dns/options", dnsOptions)
}

func dnsOptions(c *gin.Context) {
	var req struct {
		Kind   string   `json:"kind"`
		Q      string   `json:"q"`
		Cursor string   `json:"cursor"`
		Limit  int      `json:"limit"`
		Tags   []string `json:"tags"`
	}
	if err := decodeClientJSONBody(c, &req, 32<<10); err != nil {
		writeClientResourceError(c, err)
		return
	}
	reject := func(field, message string) {
		writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_FILTER", Field: field, Message: message})
	}
	var resource any
	switch req.Kind {
	case "tailscale":
		resource = &model.Endpoint{}
	case "resolved":
		resource = &model.Service{}
	default:
		reject("kind", "kind must be tailscale or resolved")
		return
	}
	if req.Limit == 0 {
		req.Limit = 25
	}
	if req.Limit < 1 || req.Limit > 100 {
		reject("limit", "limit must be between 1 and 100")
		return
	}
	if len(req.Q) > 256 || len(req.Tags) > req.Limit {
		reject("q", "search or selected tags exceed the option limit")
		return
	}
	for _, tag := range req.Tags {
		if tag == "" || len(tag) > 256 {
			reject("tags", "selected tags must contain 1 to 256 bytes")
			return
		}
	}
	var after uint64
	if req.Cursor != "" {
		var err error
		after, err = strconv.ParseUint(req.Cursor, 10, 63)
		if err != nil || after == 0 || len(req.Tags) != 0 {
			reject("cursor", "invalid option cursor")
			return
		}
	}
	reply := dnsOptionPage{Items: make([]dnsOption, 0)}
	query := database.GetDB().WithContext(c.Request.Context()).Model(resource).Select("id", "tag").Where("type = ?", req.Kind)
	if len(req.Tags) != 0 {
		query = query.Where("tag IN ?", req.Tags)
	} else {
		query = query.Where("id > ?", after)
		if search := strings.ToLower(strings.TrimSpace(req.Q)); search != "" {
			escaped := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(search)
			query = query.Where("LOWER(tag) LIKE ? ESCAPE '!'", "%"+escaped+"%")
		}
	}
	if err := query.Order("id").Limit(req.Limit + 1).Find(&reply.Items).Error; err != nil {
		writeClientResourceError(c, &service.ClientResourceError{Code: "INTERNAL", Message: "could not read DNS options"})
		return
	}
	if len(reply.Items) > req.Limit {
		reply.Items = reply.Items[:req.Limit]
		reply.NextCursor = strconv.FormatUint(uint64(reply.Items[req.Limit-1].ID), 10)
	}
	writeClientResourceObj(c, reply)
}
