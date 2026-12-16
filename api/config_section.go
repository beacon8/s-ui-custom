package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

type configSectionAPI struct {
	actor func(*gin.Context) string
}

// registerConfigSectionRoutes exposes section-scoped config reads/writes on
// the panel session and token routers. The multi-segment path is independent
// from the legacy save action, so an old backend returns 404 instead of
// mistaking a section write for a whole-config overwrite.
func registerConfigSectionRoutes(g *gin.RouterGroup, actor func(*gin.Context) string) {
	h := &configSectionAPI{actor: actor}
	g.GET("/config/sections/:section", h.get)
	g.POST("/config/sections/:section", h.save)
	// Managed route rules are generated from client_egress_bindings, not part
	// of the editable route section. Expose a bounded read-only view.
	g.GET("/config/managed-route-rules", h.listManagedRouteRules)
}

func writeConfigSectionError(c *gin.Context, err error) {
	var se *service.ConfigSectionError
	if errors.As(err, &se) && se != nil {
		c.JSON(http.StatusOK, Msg{Success: false, Msg: se.Message, Obj: se})
		return
	}
	jsonMsg(c, "config section", err)
}

func (h *configSectionAPI) get(c *gin.Context) {
	res, err := (&service.ConfigService{}).GetConfigSection(c.Param("section"))
	if err != nil {
		writeConfigSectionError(c, err)
		return
	}
	jsonObj(c, res, nil)
}

func parseConfigSectionSaveBody(raw []byte) (json.RawMessage, string, *service.ConfigSectionError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, "", &service.ConfigSectionError{Code: "BAD_REQUEST", Field: "body", Message: "request body must be a JSON object"}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, "", &service.ConfigSectionError{Code: "BAD_REQUEST", Field: "body", Message: "request body must be a JSON object"}
	}
	for key := range fields {
		if key != "value" && key != "version" {
			return nil, "", &service.ConfigSectionError{Code: "BAD_REQUEST", Field: key, Message: "unknown config section field"}
		}
	}
	rawVersion, ok := fields["version"]
	if !ok || bytes.Equal(bytes.TrimSpace(rawVersion), []byte("null")) {
		return nil, "", &service.ConfigSectionError{Code: "INVALID_VERSION", Field: "version", Message: "config section version is required"}
	}
	var version string
	if err := json.Unmarshal(rawVersion, &version); err != nil {
		return nil, "", &service.ConfigSectionError{Code: "INVALID_VERSION", Field: "version", Message: "config section version must be a string"}
	}
	rawValue, ok := fields["value"]
	if !ok {
		return nil, "", &service.ConfigSectionError{Code: "INVALID_SECTION_VALUE", Field: "value", Message: "config section value is required"}
	}
	return rawValue, strings.TrimSpace(version), nil
}

func (h *configSectionAPI) save(c *gin.Context) {
	raw, ce := readClientRawBody(c, 4<<20)
	if ce != nil {
		c.JSON(http.StatusOK, Msg{Success: false, Msg: ce.Message, Obj: ce})
		return
	}
	value, version, parseErr := parseConfigSectionSaveBody(raw)
	if parseErr != nil {
		writeConfigSectionError(c, parseErr)
		return
	}
	res, err := (&service.ConfigService{}).SaveConfigSection(c.Param("section"), version, value, h.actor(c), getHostname(c))
	if err != nil {
		writeConfigSectionError(c, err)
		return
	}
	jsonObj(c, res, nil)
}
