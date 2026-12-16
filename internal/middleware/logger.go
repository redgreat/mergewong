package middleware

import (
	"log"
	"regexp"
	"time"

	"github.com/gin-gonic/gin"
)

var secretQuery = regexp.MustCompile(`(?i)(^|[?&])(key|access_key)=([^&]*)`)

func redactURI(uri string) string {
	return secretQuery.ReplaceAllString(uri, `${1}${2}=***`)
}

// Logger 日志中间件
func Logger() gin.HandlerFunc {
	return func(c *gin.Context) {
		// 开始时间
		startTime := time.Now()

		// 处理请求
		c.Next()

		// 结束时间
		endTime := time.Now()

		// 执行时间
		latencyTime := endTime.Sub(startTime)

		// 请求方式
		reqMethod := c.Request.Method

		// 请求路由
		reqUri := redactURI(c.Request.RequestURI)

		// 状态码
		statusCode := c.Writer.Status()

		// 请求IP
		clientIP := c.ClientIP()

		// 日志格式
		log.Printf("| %3d | %13v | %15s | %s | %s |",
			statusCode,
			latencyTime,
			clientIP,
			reqMethod,
			reqUri,
		)
	}
}
