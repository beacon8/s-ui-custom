package api

import (
	"net/http"

	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

func registerHubLinkRoutes(g *gin.RouterGroup) {
	mgr := service.DefaultEmbeddedAgentManager
	g.GET("/hubLink", func(c *gin.Context) {
		jsonObj(c, mgr.Status(), nil)
	})
	g.POST("/hubLink", func(c *gin.Context) {
		var req service.HubLinkSaveRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "invalid request body: " + err.Error()})
			return
		}
		if _, err := service.SaveHubLinkDBConfig(nil, req); err != nil {
			c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
			return
		}
		mgr.Reload()
		st := mgr.Status()
		if st.EnvControlled {
			st.OverriddenByEnv = true
		}
		jsonMsgObj(c, "save", st, nil)
	})
}
