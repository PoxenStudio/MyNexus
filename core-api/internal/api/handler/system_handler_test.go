package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"

	"mynexus/core-api/internal/api/dto"
	"mynexus/core-api/internal/config"
	"mynexus/core-api/internal/service"
	"mynexus/core-api/internal/storage/sqlite"
)

func TestSystemSettingsMasksAndPreservesSecrets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("MYNEXUS_CONFIG_PATH", cfgPath)

	initial := config.Load()
	initial.LLM.OpenAI.APIKey = "sk-real-secret-123"
	initial.MyBooks.Password = "mybooks-pass"
	initial.Storage.Postgres.DSN = "postgres://user:pass@localhost/db"
	if err := config.SaveToFile(initial); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mynexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	h := NewSystemHandler(initial, store, nil, service.NewAuditService(store.DB()))
	r := gin.New()
	r.GET("/settings", h.Settings)
	r.PUT("/settings", h.SaveSettings)
	r.POST("/test-provider", h.TestProvider)

	// 1. GET /settings must mask secrets.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings status = %d", rec.Code)
	}
	var got dto.SystemSettings
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.LLM.OpenAI.APIKey != SecretMask || got.MyBooks.Password != SecretMask || got.Storage.Postgres.DSN != SecretMask {
		t.Fatalf("expected masked secrets, got llm=%q mybooks=%q dsn=%q", got.LLM.OpenAI.APIKey, got.MyBooks.Password, got.Storage.Postgres.DSN)
	}

	// 2. PUT /settings with masked values must preserve original secrets on disk.
	got.LLM.OpenAI.Model = "gpt-4.1-mini"
	payload, _ := json.Marshal(got)
	putReq := httptest.NewRequest(http.MethodPut, "/settings", bytes.NewReader(payload))
	putReq.Header.Set("Content-Type", "application/json")
	putRec := httptest.NewRecorder()
	r.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT /settings status = %d: %s", putRec.Code, putRec.Body.String())
	}

	saved, err := config.LoadFromFile()
	if err != nil {
		t.Fatal(err)
	}
	if saved.LLM.OpenAI.APIKey != "sk-real-secret-123" || saved.MyBooks.Password != "mybooks-pass" || saved.Storage.Postgres.DSN != "postgres://user:pass@localhost/db" {
		t.Fatalf("secrets were not preserved on disk: %+v", saved)
	}
	if saved.LLM.OpenAI.Model != "gpt-4.1-mini" {
		t.Fatalf("expected updated model, got %q", saved.LLM.OpenAI.Model)
	}

	// 3. TestProvider must not panic on malformed URL or allow metadata IP.
	badBody := []byte(`{"provider":"llm","kind":"openai","base_url":"http://169.254.169.254/latest"}`)
	tpReq := httptest.NewRequest(http.MethodPost, "/test-provider", bytes.NewReader(badBody))
	tpReq.Header.Set("Content-Type", "application/json")
	tpRec := httptest.NewRecorder()
	r.ServeHTTP(tpRec, tpReq)
	if tpRec.Code != http.StatusBadRequest {
		t.Fatalf("metadata SSRF status = %d, want 400: %s", tpRec.Code, tpRec.Body.String())
	}
}
