package middleware

import (
	"context"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const clientRequestIDHeader = "X-Client-Request-ID"

// ClientRequestID ensures every request has a unique client_request_id in request.Context().
//
// This is used by the Ops monitoring module for end-to-end request correlation.
func ClientRequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request == nil {
			c.Next()
			return
		}

		if v, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string); strings.TrimSpace(v) != "" {
			var valid bool
			v, valid = normalizeCorrelationID(v)
			if !valid {
				v = uuid.New().String()
			}
			c.Header(clientRequestIDHeader, v)
			ctx := context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, v)
			c.Request = c.Request.WithContext(ctx)
			c.Next()
			return
		}

		// 客户端没自带 X-Client-Request-ID 时，复用本次请求的 X-Request-ID。
		//
		// 原先是另行 uuid.New()，于是同一请求出现两个互不相干的 UUID：
		// 响应头 X-Request-Id 一个（RequestLogger 生成）、X-Client-Request-Id 一个，
		// 而使用记录里存的是 "client:"+后者。用户拿响应头那个去搜使用记录必然落空。
		// 复用同一个值后，"client:"+X-Client-Request-Id == X-Request-Id，
		// 客户端看到哪个都能搜到同一条记录。
		//
		// 客户端显式传了 X-Client-Request-ID 时仍尊重它（见上方分支）。
		id := uuid.New().String()
		if requestID, _ := c.Request.Context().Value(ctxkey.RequestID).(string); strings.TrimSpace(requestID) != "" {
			id = strings.TrimSpace(requestID)
		}
		c.Header(clientRequestIDHeader, id)
		ctx := context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, id)
		requestLogger := logger.FromContext(ctx).With(zap.String("client_request_id", strings.TrimSpace(id)))
		ctx = logger.IntoContext(ctx, requestLogger)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}
