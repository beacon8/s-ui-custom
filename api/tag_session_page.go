package api

import (
	"crypto/sha256"
	"strconv"

	"github.com/alireza0/s-ui/service"
	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
)

func registerTagSessionPageRoute(g *gin.RouterGroup) {
	stats := &service.StatsService{}
	g.GET("/sessions/page", func(c *gin.Context) {
		var limit int
		if raw, present := c.GetQuery("limit"); present {
			var err error
			limit, err = strconv.Atoi(raw)
			if err != nil || limit < 1 || limit > 100 {
				writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "limit", Message: "limit must be between 1 and 100"})
				return
			}
		}
		if values, present := c.GetQueryArray("cursor"); present && len(values) != 1 {
			writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_CURSOR", Field: "cursor", Message: "cursor is not valid; restart from the first page"})
			return
		}
		resource, tag, cursor := c.Query("resource"), c.Query("tag"), c.Query("cursor")
		view := c.Query("view")
		if view != "" && view != "tag" {
			writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_VIEW", Field: "view", Message: "view must be tag"})
			return
		}
		var page *service.TagSessionPage
		var ce *service.ClientResourceError
		if sorts, present := c.GetQueryArray("sort"); view == "tag" && present {
			if len(sorts) != 1 {
				writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_SORT", Field: "sort", Message: "provide one sort direction"})
				return
			}
			page, ce = stats.SortedTagSessionsPage(resource, tag, cursor, limit, sorts[0], tagSessionAuthorization(c))
		} else {
			page, ce = stats.TagSessionsPageView(resource, tag, cursor, limit, view)
		}
		if ce != nil {
			writeClientResourceError(c, ce)
			return
		}
		writeClientResourceObj(c, page)
	})
}

// Only the effective authenticated credential can scope a sorted continuation.
// A Token header on a cookie-authenticated route does not select token scope.
func tagSessionAuthorization(c *gin.Context) [32]byte {
	if actor := c.GetString(tokenUserKey); actor != "" {
		if credential := c.GetHeader("Token"); credential != "" {
			return sha256.Sum256([]byte("token\x00" + actor + "\x00" + credential))
		}
		return [32]byte{}
	}
	if actor := GetLoginUser(c); actor != "" {
		if nonce, _ := sessions.Default(c).Get(loginSessionID).(string); nonce != "" {
			return sha256.Sum256([]byte("login\x00" + actor + "\x00" + nonce))
		}
		// Legacy validated cookies predate the per-login nonce. Scope to
		// the effective bearer cookie without putting it in storage or URLs.
		if cookie, err := c.Request.Cookie("s-ui"); err == nil && cookie.Value != "" {
			return sha256.Sum256([]byte("cookie\x00" + actor + "\x00" + cookie.Value))
		}
	}
	return [32]byte{}
}
