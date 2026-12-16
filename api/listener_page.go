package api

import (
	"context"
	"math"

	"github.com/alireza0/s-ui/service"
	"github.com/gin-gonic/gin"
)

func registerServicesPageRoutes(g *gin.RouterGroup) {
	svc := &service.ServicesService{}
	g.GET("/services/page", listenerPageHandler(svc.ServicePage))
	g.GET("/services/:id/detail", listenerDetailHandler(svc.ServiceDetail))
	g.POST("/services/ss-options", func(c *gin.Context) {
		var req *service.ServiceSSOptionsRequest
		if ce := decodeClientJSONBody(c, &req, 64<<10); ce != nil {
			writeClientResourceError(c, ce)
			return
		}
		if req == nil {
			writeClientResourceError(c, &service.ClientResourceError{Code: "BAD_REQUEST", Message: "request body must be a JSON object"})
			return
		}
		result, ce := svc.ServiceSSOptions(c.Request.Context(), *req)
		if ce != nil {
			writeClientResourceError(c, ce)
			return
		}
		writeClientResourceObj(c, result)
	})
}

func registerEndpointsPageRoutes(g *gin.RouterGroup) {
	endpoints := &service.EndpointService{}
	g.GET("/endpoints/page", listenerPageHandler(endpoints.EndpointPage))
	g.GET("/endpoints/:id/detail", listenerDetailHandler(endpoints.EndpointDetail))
}

func listenerPageHandler[T any](load func(context.Context, service.ListenerPageRequest) (*service.ListenerPageResponse[T], *service.ClientResourceError)) gin.HandlerFunc {
	return func(c *gin.Context) {
		page, ce := parseInboundPagination(c)
		if ce != nil {
			writeClientResourceError(c, ce)
			return
		}
		result, ce := load(c.Request.Context(), service.ListenerPageRequest{InboundPagination: page, Q: c.Query("q")})
		if ce != nil {
			writeClientResourceError(c, ce)
			return
		}
		writeClientResourceObj(c, result)
	}
}

func listenerDetailHandler(load func(context.Context, uint) (map[string]any, *service.ClientResourceError)) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ce := parseClientPathID(c)
		if ce != nil || uint64(id) > math.MaxInt64 {
			writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_ID", Message: "id must be a positive integer"})
			return
		}
		result, ce := load(c.Request.Context(), id)
		if ce != nil {
			writeClientResourceError(c, ce)
			return
		}
		writeClientResourceObj(c, result)
	}
}
