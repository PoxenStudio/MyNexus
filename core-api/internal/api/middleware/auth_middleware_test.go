package middleware

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"

	"mynexus/core-api/internal/auth"
	"mynexus/core-api/internal/models"
	"mynexus/core-api/internal/service"
	"mynexus/core-api/internal/storage/sqlite"
)

func TestRequireAuthUsesUserRoleFromTokenAndRejectsDisabledUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mynexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	users := service.NewUserService(store.DB())
	plainUser, err := users.Create("reader1", "Reader", "password123", models.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	tokens := service.NewTokenService(store.DB(), "mnx_")
	rawTok, _, err := tokens.Create(plainUser.ID, "reader-token")
	if err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	authMW := RequireAuth(auth.NewSessionManager(), tokens, "mnx_")
	router.GET("/api/v1/admin-only", authMW, RequireAdmin(), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	router.GET("/api/v1/me", authMW, func(c *gin.Context) {
		c.String(http.StatusOK, c.GetString("role"))
	})

	// Plain user token must NOT pass RequireAdmin.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin-only", nil)
	req.Header.Set("Authorization", "Bearer "+rawTok)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin route status = %d, want 403", rec.Code)
	}

	// Plain user token passes auth-only route with role=user.
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req2.Header.Set("Authorization", "Bearer "+rawTok)
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || rec2.Body.String() != models.RoleUser {
		t.Fatalf("me route = %d %q, want 200 user", rec2.Code, rec2.Body.String())
	}

	// Disable user -> token must immediately fail authentication.
	if err := users.SetStatus(plainUser.ID, models.StatusDisabled); err != nil {
		t.Fatal(err)
	}
	req3 := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req3.Header.Set("Authorization", "Bearer "+rawTok)
	rec3 := httptest.NewRecorder()
	router.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusUnauthorized {
		t.Fatalf("disabled user token status = %d, want 401", rec3.Code)
	}
}
