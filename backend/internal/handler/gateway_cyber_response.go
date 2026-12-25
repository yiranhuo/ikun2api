package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
)

// writeCyberSessionBlockedResponse writes the per-endpoint error envelope for a
// locally blocked cyber/safeguard session, handling the case where a compact
// SSE keepalive already committed a 200 response.
func writeCyberSessionBlockedResponse(c *gin.Context, format cyberSessionBlockFormat) {
	if service.StopOpenAICompactSSEKeepaliveCommitted(c) {
		service.MarkOpsStreamError(c, "permission_error", cyberSessionBlockedClientMsg, http.StatusForbidden)
		service.MarkResponseCommitted(c)
		if writeResponsesFailedSSE(c, "permission_error", "", cyberSessionBlockedClientMsg) {
			return
		}
	}
	if c != nil && c.Writer != nil && c.Writer.Written() &&
		strings.HasPrefix(strings.ToLower(c.Writer.Header().Get("Content-Type")), "text/event-stream") {
		service.MarkOpsStreamError(c, "permission_error", cyberSessionBlockedClientMsg, http.StatusForbidden)
		service.MarkResponseCommitted(c)
		switch {
		case format == cyberBlockFormatResponses || inboundIsResponses(c):
			_ = writeResponsesFailedSSE(c, "permission_error", "session_blocked_by_cyber_policy", cyberSessionBlockedClientMsg)
		case format == cyberBlockFormatAnthropic:
			c.SSEvent("error", gin.H{
				"type": "error",
				"error": gin.H{
					"type":    "permission_error",
					"message": cyberSessionBlockedClientMsg,
				},
			})
			c.Writer.Flush()
		default:
			if flusher, ok := c.Writer.(http.Flusher); ok {
				payload, err := json.Marshal(gin.H{
					"error": gin.H{
						"type":    "permission_error",
						"code":    "session_blocked_by_cyber_policy",
						"message": cyberSessionBlockedClientMsg,
					},
				})
				if err == nil {
					_, _ = fmt.Fprintf(c.Writer, "data: %s\n\n", payload)
					flusher.Flush()
				}
			}
		}
		return
	}
	switch format {
	case cyberBlockFormatAnthropic:
		c.JSON(http.StatusForbidden, gin.H{"type": "error", "error": gin.H{
			"type":    "permission_error",
			"message": cyberSessionBlockedClientMsg,
		}})
	default: // cyberBlockFormatResponses 与 cyberBlockFormatChat：同构的 OpenAI error envelope
		c.JSON(http.StatusForbidden, gin.H{"error": gin.H{
			"type":    "permission_error",
			"code":    "session_blocked_by_cyber_policy",
			"message": cyberSessionBlockedClientMsg,
		}})
	}
}
