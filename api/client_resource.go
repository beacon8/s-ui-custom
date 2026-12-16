package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

type clientResourceAPI struct {
	actor func(*gin.Context) string
}

// singleIdempotencyKeyHeader returns the only Idempotency-Key header value.
// A missing header is still "no key" (the service decides whether the write
// requires one); repeated header lines are ambiguous and rejected before any
// request body or service write is processed. Single values are passed through
// unchanged so existing key validation and replay semantics stay intact.
func singleIdempotencyKeyHeader(c *gin.Context) (string, bool) {
	values := c.Request.Header.Values("Idempotency-Key")
	if len(values) > 1 {
		return "", false
	}
	if len(values) == 0 {
		return "", true
	}
	return values[0], true
}

func idempotencyKeyHeaderError() *service.ClientResourceError {
	return &service.ClientResourceError{
		Code:    "INVALID_IDEMPOTENCY_KEY",
		Field:   "Idempotency-Key",
		Message: "Idempotency-Key header must have a single value",
	}
}

// registerClientResourceRoutes registers the same customer-resource handlers
// on the panel session router and the API token router. Authentication itself
// stays on the group middleware; actor comes from the authenticated identity.
func registerClientResourceRoutes(g *gin.RouterGroup, actor func(*gin.Context) string) {
	h := &clientResourceAPI{actor: actor}
	g.GET("/clients/bootstrap", h.bootstrap)
	g.GET("/clients/options", h.options)
	g.GET("/clients/page", h.page)
	g.POST("/clients/runtime", h.runtime)
	g.POST("/clients/selection", h.selection)
	g.POST("/clients/batch", h.batch)
	g.POST("/clients/export", h.export)
	g.POST("/clients", h.create)
	g.GET("/clients/:id", h.detail)
	g.GET("/clients/:id/ips", h.ips)
	g.GET("/clients/:id/sessions", h.sessions)
	g.POST("/clients/:id/sessions/:sessionId/close", h.closeSession)
	g.PATCH("/clients/:id", h.patch)
	g.DELETE("/clients/:id", h.delete)
	g.POST("/clients/:id/actions", h.action)
}

func writeClientResourceError(c *gin.Context, err error) {
	var ce *service.ClientResourceError
	if !errors.As(err, &ce) || ce == nil {
		ce = &service.ClientResourceError{Code: "INTERNAL", Message: "request failed"}
	}
	c.JSON(http.StatusOK, Msg{Success: false, Msg: ce.Message, Obj: ce})
}

func writeClientResourceObj(c *gin.Context, obj any) {
	jsonObj(c, obj, nil)
}

func readClientRawBody(c *gin.Context, limit int64) ([]byte, *service.ClientResourceError) {
	if c.Request.Body == nil {
		return nil, &service.ClientResourceError{Code: "BAD_REQUEST", Message: "request body is required"}
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
	if err != nil {
		return nil, &service.ClientResourceError{Code: "BAD_REQUEST", Message: "request body is too large or unreadable"}
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, &service.ClientResourceError{Code: "BAD_REQUEST", Message: "request body is required"}
	}
	return raw, nil
}

func decodeClientJSONBody(c *gin.Context, dst any, limit int64) *service.ClientResourceError {
	if c.Request.Body == nil {
		return &service.ClientResourceError{Code: "BAD_REQUEST", Message: "request body is required"}
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return &service.ClientResourceError{Code: "BAD_REQUEST", Message: "invalid JSON body: " + err.Error()}
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return &service.ClientResourceError{Code: "BAD_REQUEST", Message: "the body must contain exactly one JSON object"}
	}
	return nil
}

func (h *clientResourceAPI) bootstrap(c *gin.Context) {
	res, ce := (&service.ClientResourceService{}).ClientBootstrap(getHostname(c))
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *clientResourceAPI) options(c *gin.Context) {
	limit := 0
	if raw, ok := c.GetQuery("limit"); ok && strings.TrimSpace(raw) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "limit", Message: "limit must be an integer"})
			return
		}
		limit = n
	}
	res, ce := (&service.ClientResourceService{}).ClientOptions(c.Query("kind"), c.Query("q"), limit, c.Query("cursor"), c.Query("ids"))
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *clientResourceAPI) page(c *gin.Context) {
	req := service.ClientPageRequest{
		Sort:            c.Query("sort"),
		Order:           c.Query("order"),
		Cursor:          c.Query("cursor"),
		RuntimeSnapshot: clientRuntimeSnapshotQuery(c),
		Actor:           h.actor(c),
		Filter: service.ClientPageFilter{
			Q:     c.Query("q"),
			Match: c.Query("match"),
			Text:  c.Query("text"),
			State: c.Query("state"),
			Usage: c.Query("usage"),
		},
	}
	if raw, ok := c.GetQuery("limit"); ok && strings.TrimSpace(raw) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "limit", Message: "limit must be an integer"})
			return
		}
		req.Limit = n
	}
	if raw, ok := c.GetQuery("page"); ok && strings.TrimSpace(raw) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || n < 1 {
			writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "page", Message: "page must be an integer of at least 1"})
			return
		}
		req.Page = n
	}
	if group, ok := c.GetQuery("group"); ok {
		g := group
		req.Filter.Group = &g
	}
	res, ce := (&service.ClientResourceService{}).ClientPage(req)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *clientResourceAPI) runtime(c *gin.Context) {
	var body struct {
		IDs []uint `json:"ids"`
	}
	if ce := decodeClientJSONBody(c, &body, 1<<20); ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.ClientResourceService{}).ClientRuntimePage(body.IDs)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *clientResourceAPI) detail(c *gin.Context) {
	id, ce := parseClientPathID(c)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.ClientResourceService{}).ClientDetail(id)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func parseClientPathID(c *gin.Context) (uint, *service.ClientResourceError) {
	raw := strings.TrimSpace(c.Param("id"))
	if raw == "" {
		return 0, &service.ClientResourceError{Code: "INVALID_ID", Message: "id must be a positive integer"}
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0, &service.ClientResourceError{Code: "INVALID_ID", Message: "id must be a positive integer"}
		}
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 || uint64(uint(v)) != v {
		return 0, &service.ClientResourceError{Code: "INVALID_ID", Message: "id must be a positive integer"}
	}
	return uint(v), nil
}

func (h *clientResourceAPI) create(c *gin.Context) {
	raw, ce := readClientRawBody(c, 2<<20)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.ClientResourceService{}).CreateClient(raw, h.actor(c))
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *clientResourceAPI) patch(c *gin.Context) {
	id, ce := parseClientPathID(c)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	raw, ce := readClientRawBody(c, 2<<20)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.ClientResourceService{}).PatchClient(id, raw, h.actor(c))
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *clientResourceAPI) delete(c *gin.Context) {
	id, ce := parseClientPathID(c)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.ClientResourceService{}).DeleteClient(id, h.actor(c))
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *clientResourceAPI) action(c *gin.Context) {
	idemRaw, ok := singleIdempotencyKeyHeader(c)
	if !ok {
		writeClientResourceError(c, idempotencyKeyHeaderError())
		return
	}
	id, ce := parseClientPathID(c)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	raw, ce := readClientRawBody(c, 1<<20)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.ClientResourceService{}).ClientAction(id, raw, h.actor(c), idemRaw)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *clientResourceAPI) selection(c *gin.Context) {
	raw, ce := readClientRawBody(c, 1<<20)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.ClientResourceService{}).CreateClientSelection(raw, h.actor(c))
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *clientResourceAPI) batch(c *gin.Context) {
	idemRaw, ok := singleIdempotencyKeyHeader(c)
	if !ok {
		writeClientResourceError(c, idempotencyKeyHeaderError())
		return
	}
	raw, ce := readClientRawBody(c, 8<<20)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.ClientResourceService{}).ClientBatch(raw, h.actor(c), idemRaw)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}

func (h *clientResourceAPI) export(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	raw, ce := readClientRawBody(c, 2<<20)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.ClientResourceService{}).ClientExport(raw, h.actor(c), getHostname(c))
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}
