package sqlite

import (
	"path/filepath"
	"testing"
)

func TestOpenEnablesForeignKeysCascadeDelete(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer store.Close()

	db := store.DB()

	var fk int
	if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("query foreign_keys pragma: %v", err)
	}
	if fk != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, want 1", fk)
	}

	if _, err := db.Exec(
		`INSERT INTO books (id, user_id, title, source_format, file_path) VALUES (?, ?, ?, ?, ?)`,
		"book-1", "local-user", "Book One", "epub", "/tmp/book-1.epub",
	); err != nil {
		t.Fatalf("insert book: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO chapters (id, book_id, title, sort_order) VALUES (?, ?, ?, ?)`,
		"ch-1", "book-1", "Chapter 1", 0,
	); err != nil {
		t.Fatalf("insert chapter: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO chunks (id, chapter_id, book_id, content, position) VALUES (?, ?, ?, ?, ?)`,
		"chunk-1", "ch-1", "book-1", "hello world", 0,
	); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO tasks (id, book_id, user_id, type, status) VALUES (?, ?, ?, ?, ?)`,
		"task-1", "book-1", "local-user", "ingest", "pending",
	); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO transfer_jobs (id, book_id, type, status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		"job-1", "book-1", "import", "pending",
	); err != nil {
		t.Fatalf("insert transfer job: %v", err)
	}

	if _, err := db.Exec(`DELETE FROM books WHERE id = ?`, "book-1"); err != nil {
		t.Fatalf("delete book: %v", err)
	}

	for _, table := range []string{"chapters", "chunks", "tasks", "transfer_jobs"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s count after book delete = %d, want 0", table, count)
		}
	}
}
