package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"mynexus/core-api/internal/service"
	"mynexus/core-api/internal/storage/sqlite"
)

func TestTokenStatsTodayByProviderExcludesOlderDays(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mynexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	svc := service.NewLLMUsageService(store.DB())
	if err := svc.Insert("t-today", "b1", "chat", "openai", "gpt-4o-mini", "qa", 10, 10, 20); err != nil {
		t.Fatal(err)
	}
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format(time.RFC3339)
	if _, err := store.DB().Exec(
		`INSERT INTO token_usage (id, task_id, book_id, task_type, llm_provider, llm_model, call_site, prompt_tokens, completion_tokens, total_tokens, created_at)
		 VALUES ('t-yest', 't0', 'b1', 'chat', 'openai', 'gpt-4o-mini', 'qa', 100, 100, 200, ?)`,
		yesterday,
	); err != nil {
		t.Fatal(err)
	}

	h := NewLLMUsageHandler(svc)
	r := gin.New()
	r.GET("/token-stats", h.TokenStats)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/token-stats?range=7", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	var body struct {
		TodayByProvider map[string]int `json:"today_by_provider"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.TodayByProvider["openai"] != 20 {
		t.Fatalf("today_by_provider[openai] = %d, want 20 (yesterday's 200 leaked)", body.TodayByProvider["openai"])
	}
}
