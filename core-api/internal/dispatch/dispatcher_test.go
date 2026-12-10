package dispatch

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"mynexus/core-api/internal/coordinator"
	"mynexus/core-api/internal/models"
	"mynexus/core-api/internal/service"
	"mynexus/core-api/internal/storage/sqlite"
)

type fakeIngestTrigger struct {
	calls []coordinator.IngestRequest
	err   error
}

func (f *fakeIngestTrigger) TriggerIngest(req coordinator.IngestRequest) error {
	f.calls = append(f.calls, req)
	return f.err
}

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store.DB()
}

func insertBookRow(t *testing.T, db *sql.DB, id, filePath string) {
	t.Helper()
	if _, err := db.Exec(
		`INSERT INTO books (id, user_id, title, source_format, file_path, status)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, "local-user", id, "epub", filePath, models.BookStatusPending,
	); err != nil {
		t.Fatalf("insert book %s: %v", id, err)
	}
}

func TestTryDispatchSkipsOrphanedTaskAndDispatchesNext(t *testing.T) {
	db := openTestDB(t)
	tasks := service.NewTaskService(db)
	books := service.NewBookService(db, t.TempDir())
	trigger := &fakeIngestTrigger{}
	d := New(tasks, books, trigger, 1)

	// Simulate a legacy orphaned task (book deleted before foreign_keys=1).
	if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatalf("disable foreign_keys: %v", err)
	}
	orphanTask, err := tasks.CreateTask("deleted-book", "local-user", models.TaskTypeIngest)
	if err != nil {
		t.Fatalf("create orphan task: %v", err)
	}
	if _, err := db.Exec(`UPDATE tasks SET created_at = '2026-01-01T00:00:00Z' WHERE id = ?`, orphanTask.ID); err != nil {
		t.Fatalf("update orphan timestamp: %v", err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		t.Fatalf("re-enable foreign_keys: %v", err)
	}

	validPath := filepath.Join(t.TempDir(), "valid.epub")
	if err := os.WriteFile(validPath, []byte("epub"), 0o644); err != nil {
		t.Fatalf("write temp book: %v", err)
	}
	insertBookRow(t, db, "book-valid", validPath)
	validTask, err := tasks.CreateTask("book-valid", "local-user", models.TaskTypeIngest)
	if err != nil {
		t.Fatalf("create valid task: %v", err)
	}

	d.TryDispatch()

	if len(trigger.calls) != 1 || trigger.calls[0].TaskID != validTask.ID {
		t.Fatalf("trigger calls = %+v, want only %s", trigger.calls, validTask.ID)
	}
	gotOrphan, err := tasks.GetTask(orphanTask.ID)
	if err != nil {
		t.Fatalf("get orphan task: %v", err)
	}
	if gotOrphan.Status != models.TaskStatusCanceled {
		t.Fatalf("orphan task status = %q, want %q", gotOrphan.Status, models.TaskStatusCanceled)
	}
	gotValid, err := tasks.GetTask(validTask.ID)
	if err != nil {
		t.Fatalf("get valid task: %v", err)
	}
	if gotValid.DispatchedAt == "" {
		t.Fatalf("valid task DispatchedAt is empty, want non-empty")
	}
}

func TestTryDispatchSkipsMissingFileTaskAndDispatchesNext(t *testing.T) {
	db := openTestDB(t)
	tasks := service.NewTaskService(db)
	books := service.NewBookService(db, t.TempDir())
	trigger := &fakeIngestTrigger{}
	d := New(tasks, books, trigger, 1)

	missingPath := filepath.Join(t.TempDir(), "missing.epub")
	insertBookRow(t, db, "book-missing", missingPath)
	missingTask, err := tasks.CreateTask("book-missing", "local-user", models.TaskTypeIngest)
	if err != nil {
		t.Fatalf("create missing task: %v", err)
	}
	if _, err := db.Exec(`UPDATE tasks SET created_at = '2026-01-01T00:00:00Z' WHERE id = ?`, missingTask.ID); err != nil {
		t.Fatalf("update missing timestamp: %v", err)
	}

	validPath := filepath.Join(t.TempDir(), "valid.epub")
	if err := os.WriteFile(validPath, []byte("epub"), 0o644); err != nil {
		t.Fatalf("write temp book: %v", err)
	}
	insertBookRow(t, db, "book-valid", validPath)
	validTask, err := tasks.CreateTask("book-valid", "local-user", models.TaskTypeIngest)
	if err != nil {
		t.Fatalf("create valid task: %v", err)
	}

	d.TryDispatch()

	if len(trigger.calls) != 1 || trigger.calls[0].TaskID != validTask.ID {
		t.Fatalf("trigger calls = %+v, want only %s", trigger.calls, validTask.ID)
	}
	gotMissing, err := tasks.GetTask(missingTask.ID)
	if err != nil {
		t.Fatalf("get missing task: %v", err)
	}
	if gotMissing.Status != models.TaskStatusFailed {
		t.Fatalf("missing task status = %q, want %q", gotMissing.Status, models.TaskStatusFailed)
	}
	gotBook, err := books.GetBook("book-missing")
	if err != nil {
		t.Fatalf("get missing book: %v", err)
	}
	if gotBook.Status != models.BookStatusFailed {
		t.Fatalf("missing book status = %q, want %q", gotBook.Status, models.BookStatusFailed)
	}
}

func TestTryDispatchStopsOnWorkerError(t *testing.T) {
	db := openTestDB(t)
	tasks := service.NewTaskService(db)
	books := service.NewBookService(db, t.TempDir())
	trigger := &fakeIngestTrigger{err: errors.New("worker unavailable")}
	d := New(tasks, books, trigger, 2)

	file1 := filepath.Join(t.TempDir(), "b1.epub")
	file2 := filepath.Join(t.TempDir(), "b2.epub")
	_ = os.WriteFile(file1, []byte("1"), 0o644)
	_ = os.WriteFile(file2, []byte("2"), 0o644)

	insertBookRow(t, db, "book-1", file1)
	insertBookRow(t, db, "book-2", file2)
	task1, err := tasks.CreateTask("book-1", "local-user", models.TaskTypeIngest)
	if err != nil {
		t.Fatalf("create task1: %v", err)
	}
	if _, err := db.Exec(`UPDATE tasks SET created_at = '2026-01-01T00:00:00Z' WHERE id = ?`, task1.ID); err != nil {
		t.Fatalf("update task1 timestamp: %v", err)
	}
	task2, err := tasks.CreateTask("book-2", "local-user", models.TaskTypeIngest)
	if err != nil {
		t.Fatalf("create task2: %v", err)
	}

	d.TryDispatch()

	if len(trigger.calls) != 1 || trigger.calls[0].TaskID != task1.ID {
		t.Fatalf("trigger calls = %+v, want single attempt on %s", trigger.calls, task1.ID)
	}
	got1, _ := tasks.GetTask(task1.ID)
	got2, _ := tasks.GetTask(task2.ID)
	if got1.Status != models.TaskStatusPending || got1.DispatchedAt != "" {
		t.Fatalf("task1 = %+v, want pending and undispatched", got1)
	}
	if got2.Status != models.TaskStatusPending || got2.DispatchedAt != "" {
		t.Fatalf("task2 = %+v, want pending and undispatched", got2)
	}
}

func TestCleanupOrphanedBookData(t *testing.T) {
	db := openTestDB(t)

	insertBookRow(t, db, "book-keep", "/tmp/keep.epub")
	if _, err := db.Exec(
		`INSERT INTO chapters (id, book_id, title, sort_order) VALUES (?, ?, ?, ?)`,
		"ch-keep", "book-keep", "Keep Chapter", 0,
	); err != nil {
		t.Fatalf("insert keep chapter: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO chunks (id, chapter_id, book_id, content, position) VALUES (?, ?, ?, ?, ?)`,
		"chunk-keep", "ch-keep", "book-keep", "keep", 0,
	); err != nil {
		t.Fatalf("insert keep chunk: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO tasks (id, book_id, user_id, type, status) VALUES (?, ?, ?, ?, ?)`,
		"task-keep", "book-keep", "local-user", "ingest", "pending",
	); err != nil {
		t.Fatalf("insert keep task: %v", err)
	}

	if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatalf("disable foreign_keys: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO chapters (id, book_id, title, sort_order) VALUES (?, ?, ?, ?)`,
		"ch-orphan", "book-gone", "Orphan Chapter", 0,
	); err != nil {
		t.Fatalf("insert orphan chapter: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO chunks (id, chapter_id, book_id, content, position) VALUES (?, ?, ?, ?, ?)`,
		"chunk-orphan", "ch-orphan", "book-gone", "orphan", 0,
	); err != nil {
		t.Fatalf("insert orphan chunk: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO tasks (id, book_id, user_id, type, status) VALUES (?, ?, ?, ?, ?)`,
		"task-orphan", "book-gone", "local-user", "ingest", "pending",
	); err != nil {
		t.Fatalf("insert orphan task: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO transfer_jobs (id, book_id, type, status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		"job-orphan", "book-gone", "import", "pending",
	); err != nil {
		t.Fatalf("insert orphan transfer job: %v", err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		t.Fatalf("re-enable foreign_keys: %v", err)
	}

	removed, err := service.CleanupOrphanedBookData(db)
	if err != nil {
		t.Fatalf("CleanupOrphanedBookData: %v", err)
	}
	if removed != 4 {
		t.Fatalf("removed = %d, want 4", removed)
	}

	for _, check := range []struct {
		query string
		want  int
	}{
		{`SELECT COUNT(*) FROM chapters`, 1},
		{`SELECT COUNT(*) FROM chunks`, 1},
		{`SELECT COUNT(*) FROM tasks`, 1},
		{`SELECT COUNT(*) FROM transfer_jobs`, 0},
	} {
		var count int
		if err := db.QueryRow(check.query).Scan(&count); err != nil {
			t.Fatalf("query %s: %v", check.query, err)
		}
		if count != check.want {
			t.Fatalf("%s = %d, want %d", check.query, count, check.want)
		}
	}
}
