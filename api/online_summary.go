package api

import "github.com/gin-gonic/gin"

// GetOnlineSummary serves the bounded home-page online summary. Routing through
// the same wildcard action route as onlines keeps the panel cookie/token auth
// middleware and databaseSwitchFenceMiddleware identical.
func (a *ApiService) GetOnlineSummary(c *gin.Context) {
	summary, err := a.StatsService.GetOnlineSummary()
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	jsonObj(c, summary, nil)
}
