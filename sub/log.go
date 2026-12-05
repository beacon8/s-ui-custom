package sub

import (
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
)

// subscriptionLogger keeps Gin's standard access log but redacts the path
// credential. Short codes are bearer capabilities: logging them would turn an
// operator's access log into a list of working subscription links.
func subscriptionLogger() gin.HandlerFunc {
	return gin.LoggerWithFormatter(func(param gin.LogFormatterParams) string {
		path := redactSubscriptionPath(param.Path)
		errorText := param.ErrorMessage
		if errorText != "" {
			errorText = strings.TrimSpace(errorText)
		}
		return fmt.Sprintf("[GIN] %v | %3d | %13v | %15s | %-7s %#v %s\n",
			param.TimeStamp.Format("2006/01/02 - 15:04:05"),
			param.StatusCode,
			param.Latency,
			param.ClientIP,
			param.Method,
			path,
			errorText,
		)
	})
}

func redactSubscriptionPath(path string) string {
	parts := strings.Split(path, "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "g" || parts[i] == "c" {
			parts[i+1] = "[redacted]"
		}
	}
	return strings.Join(parts, "/")
}
