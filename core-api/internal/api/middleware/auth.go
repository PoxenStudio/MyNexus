package middleware

import (
	"crypto/subtle"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"mynexus/core-api/internal/auth"
	"mynexus/core-api/internal/service"
)

// RequireExportToken keeps the machine-to-machine export trigger separate
// from browser sessions and general-purpose admin API tokens.
func RequireExportToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		expected := os.Getenv("MYNEXUS_EXPORT_TOKEN")
		if expected == "" {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "book export token is not configured"})
			return
		}
		provided := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid export token"})
			return
		}
		c.Next()
	}
}

// RequireAuth accepts either a valid admin session cookie (browser use of the
// admin web-ui — see AuthHandler.Login) or a valid `Authorization: Bearer
// mnx_...` API token (service/automation access — see TokenService and the
// Tokens admin page). Exactly one of the two is required; requests with
// neither are rejected. This replaced the earlier "enforced only if a header
// is present" behavior now that a real login flow exists (see
// .claude/memory/mynexus_known_gaps_and_conflicts.md's now-resolved
// "auth is enforced-when-present, not required" gap).
//
// If MYNEXUS_API_TOKEN is set, it acts as a global static token that grants
// admin access to every endpoint — handy for Docker-to-Docker integration
// where you want a single known token instead of provisioning one per user.
//
// Chat requests authenticated by either the static token or a per-user API
// token may carry X-MyBooks-User-ID to act as that external MyBooks reader;
// session cookies must not, since a browser session cannot be trusted to
// assert someone else's identity.
func RequireAuth(sessions *auth.SessionManager, tokens *service.TokenService, tokenPrefix string) gin.HandlerFunc {
	staticToken := os.Getenv("MYNEXUS_API_TOKEN")
	return func(c *gin.Context) {
		if sid, err := c.Cookie(auth.SessionCookieName); err == nil {
			if userID, username, role, ok := sessions.Validate(sid); ok {
				if isChatRequest(c.Request.URL.Path) && c.GetHeader("X-MyBooks-User-ID") != "" {
					c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "external user identity requires a MyNexus API token"})
					return
				}
				c.Set("admin_user_id", userID)
				c.Set("user_id", userID)
				c.Set("role", role)
				c.Set("actor", username)
				c.Next()
				return
			}
		}

		if header := c.GetHeader("Authorization"); header != "" {
			raw, ok := strings.CutPrefix(header, "Bearer ")
			if ok {
				if staticToken != "" && subtle.ConstantTimeCompare([]byte(raw), []byte(staticToken)) == 1 {
					c.Set("user_id", "system")
					c.Set("role", "admin")
					c.Set("actor", "env:MYNEXUS_API_TOKEN")
					if !applyMyBooksIdentity(c) {
						return
					}
					c.Next()
					return
				}
				if strings.HasPrefix(raw, tokenPrefix) {
					if userID, role, alias, valid := tokens.Authenticate(raw); valid {
						c.Set("user_id", userID)
						c.Set("role", role)
						actor := "token"
						if alias != "" {
							actor = "token:" + alias
						}
						c.Set("actor", actor)
						if !applyMyBooksIdentity(c) {
							return
						}
						c.Next()
						return
					}
				}
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid or revoked API token"})
				return
			}
		}

		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
	}
}

func isChatRequest(path string) bool {
	return strings.HasPrefix(path, "/api/v1/chat/")
}

// applyMyBooksIdentity maps X-MyBooks-User-ID on chat requests to the
// mybooks:<id> identity. It returns false after writing an error response.
func applyMyBooksIdentity(c *gin.Context) bool {
	if !isChatRequest(c.Request.URL.Path) {
		return true
	}
	externalUserID := c.GetHeader("X-MyBooks-User-ID")
	if externalUserID == "" {
		return true
	}
	id, err := strconv.ParseInt(externalUserID, 10, 64)
	if err != nil || id <= 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "X-MyBooks-User-ID must be a positive integer"})
		return false
	}
	c.Set("user_id", "mybooks:"+strconv.FormatInt(id, 10))
	return true
}

// RequireAdmin gates routes to the "admin" role only — plain "user" accounts
// (chat + own profile) get a 403. Must run after RequireAuth so "role" is
// already set in context.
func RequireAdmin() gin.HandlerFunc {
	return func(c *gin.Context) {
		role, _ := c.Get("role")
		if role != "admin" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
			return
		}
		c.Next()
	}
}

// RequireChatEnabled gates the conversation ("会话") feature behind
// config.Chat.Enabled — some deployments may not want an AI chat surface
// exposed at all (e.g. no LLM budget configured).
func RequireChatEnabled(enabled bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !enabled {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "chat feature is disabled"})
			return
		}
		c.Next()
	}
}
