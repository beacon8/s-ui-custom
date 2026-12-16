package api

import (
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

type outboundPageAPI struct{}

// registerOutboundPageRoutes wires the outbound list resource on both the
// panel session router and the API token router via one registration helper,
// so both authenticated front doors expose the same bounded contract.
func registerOutboundPageRoutes(g *gin.RouterGroup) {
	h := &outboundPageAPI{}
	g.GET("/outbounds/page", h.page)
	g.POST("/outbounds/selection", h.selection)
	g.POST("/outbounds/batch", h.batchCreate)
	g.POST("/outbounds/onlines", h.onlines)
	g.POST("/outbounds/options", h.options)
	g.GET("/outbounds/:id", h.detail)
}

func parseOutboundPageRequest(c *gin.Context) (service.OutboundPageRequest, *service.ClientResourceError) {
	req := service.OutboundPageRequest{
		Sort:   c.Query("sort"),
		Order:  c.Query("order"),
		Cursor: c.Query("cursor"),
		Rev:    c.Query("rev"),
		Filter: service.OutboundPageFilter{
			Q:     c.Query("q"),
			Batch: c.Query("batch"),
		},
	}
	if raw, ok := c.GetQuery("limit"); ok && strings.TrimSpace(raw) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return req, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "limit", Message: "limit must be an integer"}
		}
		req.Limit = n
	}
	if raw, ok := c.GetQuery("page"); ok && strings.TrimSpace(raw) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || n < 1 {
			return req, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "page", Message: "page must be an integer of at least 1"}
		}
		req.Page = n
	}
	return req, nil
}

func (h *outboundPageAPI) page(c *gin.Context) {
	req, ce := parseOutboundPageRequest(c)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.OutboundService{}).OutboundPage(req)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *outboundPageAPI) selection(c *gin.Context) {
	var body struct {
		Scope string `json:"scope"`
		Q     string `json:"q"`
		Batch string `json:"batch"`
	}
	if ce := decodeClientJSONBody(c, &body, 1<<20); ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.OutboundService{}).OutboundSelection(service.OutboundSelectionRequest{
		Scope: body.Scope,
		Q:     body.Q,
		Batch: body.Batch,
	})
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *outboundPageAPI) onlines(c *gin.Context) {
	var body struct {
		IDs []uint `json:"ids"`
	}
	if ce := decodeClientJSONBody(c, &body, 1<<20); ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.OutboundService{}).OutboundOnlines(service.OutboundOnlineRequest{IDs: body.IDs})
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *outboundPageAPI) options(c *gin.Context) {
	var body struct {
		Kind      string   `json:"kind"`
		Q         string   `json:"q"`
		Limit     int      `json:"limit"`
		Cursor    string   `json:"cursor"`
		IDs       []uint   `json:"ids"`
		Tags      []string `json:"tags"`
		Listening bool     `json:"listening"`
	}
	if ce := decodeClientJSONBody(c, &body, 1<<20); ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.OutboundService{}).OutboundOptions(service.OutboundOptionsRequest{
		Kind: body.Kind, Q: body.Q, Limit: body.Limit, Cursor: body.Cursor, IDs: body.IDs, Tags: body.Tags, Listening: body.Listening,
	})
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *outboundPageAPI) detail(c *gin.Context) {
	id, ce := parseClientPathID(c)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.OutboundService{}).OutboundDetail(id)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}
