package service

import (
	"path/filepath"
	"testing"

	"mynexus/core-api/internal/storage/sqlite"
)

func TestSaveChaptersPreservesReferencesAndListBooksEscapesWildcards(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mynexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	books := NewBookService(store.DB(), t.TempDir())
	book, err := books.CreateBook("local-user", "epub", "upload")
	if err != nil {
		t.Fatal(err)
	}
	if err := books.UpdateBook(book.ID, "100% Pure Go", "Alice", "", "eng", "[]"); err != nil {
		t.Fatal(err)
	}

	// Save initial chapters and attach summary + references.
	if err := books.SaveChapters(book.ID, []ParsedChapter{
		{ID: "ch-1", Title: "Chapter 1", Level: 1, SortOrder: 1, Content: "hello"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE chapters SET summary = ?, "references" = ? WHERE id = ?`,
		"sum-1", `["Ref Book A"]`, "ch-1"); err != nil {
		t.Fatal(err)
	}

	// Rebuild with a new chapter ID: references must be carried over alongside summary.
	if err := books.SaveChapters(book.ID, []ParsedChapter{
		{ID: "ch-2", Title: "Chapter 1", Level: 1, SortOrder: 1, Content: "hello"},
	}); err != nil {
		t.Fatal(err)
	}
	chapters, err := books.ListChapters(book.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(chapters) != 1 || chapters[0].Summary != "sum-1" || chapters[0].References != `["Ref Book A"]` {
		t.Fatalf("expected carried summary and references, got %+v", chapters)
	}

	// LIKE wildcards in q must be escaped rather than matching everything.
	if _, total, err := books.ListBooks(1, 20, "", "100%"); err != nil || total != 1 {
		t.Fatalf("expected 1 match for literal 100%%, got total=%d err=%v", total, err)
	}
	if _, total, err := books.ListBooks(1, 20, "", "%%%"); err != nil || total != 0 {
		t.Fatalf("expected 0 matches for literal %%%%%%, got total=%d err=%v", total, err)
	}
}
