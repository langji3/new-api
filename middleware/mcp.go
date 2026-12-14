package middleware

import (
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// MCPRequest restricts the transport to server/CLI callers. UserAuth still
// authenticates the token on every request, including cached tool calls.
func MCPRequest(c *gin.Context) {
	r := c.Request
	if r.Method != http.MethodPost {
		c.Header("Allow", http.MethodPost)
		c.AbortWithStatus(http.StatusMethodNotAllowed)
		return
	}
	if len(r.Header.Values("Origin")) != 0 || r.URL.RawQuery != "" {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	scheme, raw, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || len(r.Header.Values("Authorization")) != 1 || !strings.EqualFold(scheme, "Bearer") ||
		!strings.HasPrefix(raw, model.AccessTokenPrefix) || strings.ContainsAny(raw, " \t\r\n") {
		c.Header("WWW-Authenticate", `Bearer realm="new-api"`)
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	const maxBody = 32 << 10
	if r.ContentLength > maxBody {
		c.AbortWithStatus(http.StatusRequestEntityTooLarge)
		return
	}
	r.Body = http.MaxBytesReader(c.Writer, r.Body, maxBody)
	c.Next()
}
