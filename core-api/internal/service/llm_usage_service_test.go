package service

import (
	"path/filepath"
	"testing"
	"time"

	"mynexus/core-api/internal/storage/sqlite"
)

func TestLLMUsageDailyByProviderAndCallSite(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mynexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	svc := NewLLMUsageService(store.DB())
	if err := svc.Insert("t1", "b1", "summary", "openai", "gpt-4o-mini", "summary.chapter", 10, 5, 15); err != nil {
		t.Fatal(err)
	}
	twoDaysAgo := time.Now().UTC().AddDate(0, 0, -2).Format(time.RFC3339)
	if _, err := store.DB().Exec(
		`INSERT INTO token_usage (id, task_id, book_id, task_type, llm_provider, llm_model, call_site, prompt_tokens, completion_tokens, total_tokens, created_at)
		 VALUES ('old-1', 't0', 'b1', 'summary', 'openai', 'gpt-4o-mini', 'summary.book', 100, 50, 150, ?)`,
		twoDaysAgo,
	); err != nil {
		t.Fatal(err)
	}

	daily, err := svc.DailyByProvider(7)
	if err != nil {
		t.Fatal(err)
	}
	if len(daily) != 2 {
		t.Fatalf("expected 2 daily rows, got %d: %+v", len(daily), daily)
	}

	breakdown, err := svc.CallSiteBreakdown("b1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(breakdown) != 2 || breakdown[0].TotalTokens != 150 {
		t.Fatalf("unexpected breakdown order/totals: %+v", breakdown)
	}
}
