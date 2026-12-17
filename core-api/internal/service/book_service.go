package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"mynexus/core-api/internal/models"
)

type BookService struct {
	db        *sql.DB
	uploadDir string
	// coverDir is a sibling of uploadDir (uploadDir's default is
	// ./data/uploads, so this defaults to ./data/covers) rather than its own
	// config key — one less setting to plumb through config.yaml/the system
	// settings page for what's otherwise the same kind of "local file cache
	// derived from an id" storage as uploadDir itself. See SaveCoverBytes.
	coverDir string
}

func NewBookService(db *sql.DB, uploadDir string) *BookService {
	coverDir := filepath.Join(filepath.Dir(uploadDir), "covers")
	return &BookService{db: db, uploadDir: uploadDir, coverDir: coverDir}
}

// CreateBook inserts a new book row in pending status. FilePath is filled in
// afterwards once the upload is saved to disk.
func (s *BookService) CreateBook(userID, sourceFormat, sourceOrigin string) (*models.Book, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	book := &models.Book{
		ID:           uuid.NewString(),
		UserID:       userID,
		SourceOrigin: sourceOrigin,
		SourceFormat: sourceFormat,
		Status:       models.BookStatusPending,
		Tags:         "[]",
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	_, err := s.db.Exec(
		`INSERT INTO books (id, user_id, title, author, publisher, language, publish_date, isbn,
			source_origin, source_format, file_path, status, tags, category, created_at, updated_at)
		 VALUES (?, ?, '', '', '', '', '', '', ?, ?, '', ?, ?, '', ?, ?)`,
		book.ID, book.UserID, book.SourceOrigin, book.SourceFormat, book.Status, book.Tags,
		book.CreatedAt, book.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert book: %w", err)
	}
	return book, nil
}

func (s *BookService) CreateBookWithMyBooksID(userID, sourceFormat, sourceOrigin string, mybooksID int64) (*models.Book, *models.Task, bool, error) {
	if mybooksID <= 0 {
		return nil, nil, false, fmt.Errorf("mybooks_id must be a positive integer")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	book := &models.Book{
		ID:           uuid.NewString(),
		UserID:       userID,
		SourceOrigin: sourceOrigin,
		SourceFormat: sourceFormat,
		Status:       models.BookStatusPending,
		Tags:         "[]",
		MyBooksID:    sql.NullInt64{Int64: mybooksID, Valid: true},
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, false, fmt.Errorf("begin MyBooks import: %w", err)
	}
	defer tx.Rollback()

	_, err = tx.Exec(
		`INSERT INTO books (id, user_id, title, author, publisher, language, publish_date, isbn,
			source_origin, source_format, file_path, status, tags, category, mybooks_id, created_at, updated_at)
		 VALUES (?, ?, '', '', '', '', '', '', ?, ?, '', ?, ?, '', ?, ?, ?)`,
		book.ID, book.UserID, book.SourceOrigin, book.SourceFormat, book.Status, book.Tags,
		mybooksID, book.CreatedAt, book.UpdatedAt,
	)
	if err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && rollbackErr != sql.ErrTxDone {
			return nil, nil, false, fmt.Errorf("insert book with mybooks_id: %w; rollback: %v", err, rollbackErr)
		}
		existing, lookupErr := s.GetBookByMyBooksID(mybooksID)
		if lookupErr == sql.ErrNoRows {
			return nil, nil, false, fmt.Errorf("insert book with mybooks_id: %w", err)
		}
		if lookupErr != nil {
			return nil, nil, false, fmt.Errorf("insert book with mybooks_id: %w; lookup existing book: %v", err, lookupErr)
		}
		task, taskErr := s.getOrCreateMyBooksIngestTask(existing, userID)
		if taskErr != nil {
			return nil, nil, false, taskErr
		}
		return existing, task, false, nil
	}

	task := newMyBooksIngestTask(book.ID, userID, now)
	if err := insertMyBooksIngestTask(tx, task); err != nil {
		return nil, nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, false, fmt.Errorf("commit MyBooks import: %w", err)
	}
	return book, task, true, nil
}

func (s *BookService) getOrCreateMyBooksIngestTask(book *models.Book, userID string) (*models.Task, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin MyBooks task lookup: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`UPDATE books SET updated_at = updated_at WHERE id = ?`, book.ID); err != nil {
		return nil, fmt.Errorf("lock MyBooks book import: %w", err)
	}
	row := tx.QueryRow(
		`SELECT id, book_id, user_id, type, status, progress, error_msg, stages_log,
			dispatched_at, created_at, updated_at
		 FROM tasks WHERE book_id = ? AND type = ?
		 ORDER BY created_at DESC, id DESC LIMIT 1`,
		book.ID, models.TaskTypeIngest,
	)
	task, err := scanTask(row)
	if err == nil {
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit MyBooks task lookup: %w", err)
		}
		return task, nil
	}
	if err != sql.ErrNoRows {
		return nil, fmt.Errorf("find MyBooks ingest task: %w", err)
	}

	task = newMyBooksIngestTask(book.ID, userID, time.Now().UTC().Format(time.RFC3339))
	if err := insertMyBooksIngestTask(tx, task); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit MyBooks ingest task: %w", err)
	}
	return task, nil
}

func newMyBooksIngestTask(bookID, userID, createdAt string) *models.Task {
	return &models.Task{
		ID: uuid.NewString(), BookID: bookID, UserID: userID, Type: models.TaskTypeIngest,
		Status: models.TaskStatusPending, StagesLog: "[]", CreatedAt: createdAt, UpdatedAt: createdAt,
	}
}

func insertMyBooksIngestTask(tx *sql.Tx, task *models.Task) error {
	if _, err := tx.Exec(
		`INSERT INTO tasks (id, book_id, user_id, type, status, progress, error_msg, stages_log, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, 0, '', ?, ?, ?)`,
		task.ID, task.BookID, task.UserID, task.Type, task.Status, task.StagesLog, task.CreatedAt, task.UpdatedAt,
	); err != nil {
		return fmt.Errorf("insert MyBooks ingest task: %w", err)
	}
	return nil
}

// SaveUploadedFile persists the multipart file under uploadDir/<bookID><ext> and
// records the resulting path on the book row. The original filename is kept
// out of the on-disk path (it's passed to Worker separately as a title hint
// for formats with no embedded metadata, e.g. TXT) so storage stays free of
// user-controlled names.
func (s *BookService) SaveUploadedFile(bookID string, header *multipart.FileHeader) (string, error) {
	src, err := header.Open()
	if err != nil {
		return "", fmt.Errorf("open uploaded file: %w", err)
	}
	defer src.Close()
	return s.saveFile(bookID, strings.ToLower(filepath.Ext(header.Filename)), src)
}

func (s *BookService) SetStatus(bookID, status string) error {
	_, err := s.db.Exec(`UPDATE books SET status = ?, updated_at = ? WHERE id = ?`,
		status, time.Now().UTC().Format(time.RFC3339), bookID)
	return err
}

func (s *BookService) SetMyBooksID(bookID string, mybooksID int64) error {
	_, err := s.db.Exec(`UPDATE books SET mybooks_id = ?, updated_at = ? WHERE id = ?`,
		mybooksID, time.Now().UTC().Format(time.RFC3339), bookID)
	return err
}

func (s *BookService) SaveLocalFile(bookID, localPath, ext string) (string, error) {
	src, err := os.Open(localPath)
	if err != nil {
		return "", fmt.Errorf("open local file: %w", err)
	}
	defer src.Close()

	destExt := strings.ToLower(ext)
	if !strings.HasPrefix(destExt, ".") {
		destExt = "." + destExt
	}
	return s.saveFile(bookID, destExt, src)
}

func (s *BookService) saveFile(bookID, ext string, src io.Reader) (string, error) {
	if err := os.MkdirAll(s.uploadDir, 0o755); err != nil {
		return "", fmt.Errorf("create upload dir: %w", err)
	}

	destPath := filepath.Join(s.uploadDir, bookID+ext)
	tmpPath := filepath.Join(s.uploadDir, bookID+"-"+uuid.NewString()+".tmp")
	tmpFile, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	defer os.Remove(tmpPath)

	if _, err := io.Copy(tmpFile, src); err != nil {
		tmpFile.Close()
		return "", fmt.Errorf("write temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return "", fmt.Errorf("move file into place: %w", err)
	}

	if _, err := s.db.Exec(`UPDATE books SET file_path = ?, updated_at = ? WHERE id = ?`,
		destPath, time.Now().UTC().Format(time.RFC3339), bookID); err != nil {
		return "", fmt.Errorf("update book file_path: %w", err)
	}
	return destPath, nil
}

// ApplyParsedMetadata fills in title/author/language extracted by the Worker,
// but never overwrites fields the user already edited manually.
func (s *BookService) ApplyParsedMetadata(bookID, title, author, language string) error {
	_, err := s.db.Exec(
		`UPDATE books SET
			title = CASE WHEN title = '' THEN ? ELSE title END,
			author = CASE WHEN author = '' THEN ? ELSE author END,
			language = CASE WHEN language = '' THEN ? ELSE language END,
			updated_at = ?
		 WHERE id = ?`,
		title, author, language, time.Now().UTC().Format(time.RFC3339), bookID,
	)
	return err
}

func (s *BookService) GetBook(id string) (*models.Book, error) {
	row := s.db.QueryRow(
		`SELECT id, user_id, title, author, publisher, language, publish_date, isbn,
			source_origin, source_format, file_path, status, tags, category, summary, keywords, reading_guide, reference_index, cover_path, mybooks_id, created_at, updated_at
		 FROM books WHERE id = ?`, id)
	return scanBook(row)
}

// BookTitles returns id→title for the given book ids, so list endpoints that
// only persist a book_id (e.g. the admin task list) can render a readable
// title in one query instead of an N+1 lookup. Ids with no matching book
// (deleted, or not yet imported) are simply absent from the result.
func (s *BookService) BookTitles(ids []string) (map[string]string, error) {
	titles := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return titles, nil
	}
	idList := make([]any, 0, len(ids))
	placeholders := make([]string, 0, len(ids))
	for _, id := range ids {
		idList = append(idList, id)
		placeholders = append(placeholders, "?")
	}
	rows, err := s.db.Query(
		`SELECT id, title FROM books WHERE id IN (`+strings.Join(placeholders, ",")+`)`, idList...)
	if err != nil {
		return nil, fmt.Errorf("lookup book titles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, title string
		if err := rows.Scan(&id, &title); err != nil {
			return nil, fmt.Errorf("scan book title: %w", err)
		}
		titles[id] = title
	}
	return titles, rows.Err()
}

func (s *BookService) GetBookByMyBooksID(mybooksID int64) (*models.Book, error) {
	row := s.db.QueryRow(
		`SELECT id, user_id, title, author, publisher, language, publish_date, isbn,
			source_origin, source_format, file_path, status, tags, category, summary, keywords, reading_guide, reference_index, cover_path, mybooks_id, created_at, updated_at
		 FROM books WHERE mybooks_id = ?`, mybooksID)
	return scanBook(row)
}

func (s *BookService) HasChapters(bookID string) (bool, error) {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM chapters WHERE book_id = ?`, bookID).Scan(&count); err != nil {
		return false, fmt.Errorf("count book chapters: %w", err)
	}
	return count > 0, nil
}

// CountByStatus powers the chat assistant's "get_library_stats" tool (see
// .claude/memory/mynexus_chat_tool_calling.md) — a single GROUP BY instead of
// ListBooks' full row scan, since the tool only ever needs counts.
func (s *BookService) CountByStatus() (map[string]int, error) {
	rows, err := s.db.Query(`SELECT status, COUNT(*) FROM books GROUP BY status`)
	if err != nil {
		return nil, fmt.Errorf("count books by status: %w", err)
	}
	defer rows.Close()

	counts := make(map[string]int)
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, fmt.Errorf("scan book status count: %w", err)
		}
		counts[status] = n
	}
	return counts, rows.Err()
}

func (s *BookService) ListBooks(page, size int, status, q string) ([]models.Book, int64, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 200 {
		size = 20
	}

	where := "WHERE 1=1"
	args := []any{}
	if status != "" {
		where += " AND status = ?"
		args = append(args, status)
	}
	if q != "" {
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
		where += ` AND (LOWER(title) LIKE LOWER(?) ESCAPE '\' OR LOWER(author) LIKE LOWER(?) ESCAPE '\')`
		like := "%" + escaped + "%"
		args = append(args, like, like)
	}

	var total int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM books `+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count books: %w", err)
	}

	listArgs := append(append([]any{}, args...), size, (page-1)*size)
	rows, err := s.db.Query(
		`SELECT id, user_id, title, author, publisher, language, publish_date, isbn,
			source_origin, source_format, file_path, status, tags, category, summary, keywords, reading_guide, reference_index, cover_path, mybooks_id, created_at, updated_at
		 FROM books `+where+` ORDER BY created_at DESC LIMIT ? OFFSET ?`, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list books: %w", err)
	}
	defer rows.Close()

	var books []models.Book
	for rows.Next() {
		b, err := scanBookRows(rows)
		if err != nil {
			return nil, 0, err
		}
		books = append(books, *b)
	}
	return books, total, rows.Err()
}

// UpdateBook writes the user-/external-caller-editable fields. language is
// an explicit override (e.g. from MyBooks, which does its own title-based
// detection — see .claude/memory or docs for the ingestion-side equivalent
// in worker/src/util/lang_detect.py) — an empty string here leaves the
// existing value untouched rather than blanking it, since most callers
// (the admin edit form) don't surface a language field at all.
func (s *BookService) UpdateBook(id, title, author, category, language, tags string) error {
	_, err := s.db.Exec(
		`UPDATE books SET title = ?, author = ?, category = ?,
			language = CASE WHEN ? = '' THEN language ELSE ? END,
			tags = ?, updated_at = ? WHERE id = ?`,
		title, author, category, language, language, tags, time.Now().UTC().Format(time.RFC3339), id,
	)
	return err
}

func (s *BookService) DeleteBook(id string) error {
	book, err := s.GetBook(id)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM books WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete book: %w", err)
	}
	if book.FilePath != "" {
		_ = os.Remove(book.FilePath)
	}
	if book.CoverPath != "" {
		_ = os.Remove(book.CoverPath)
	}
	return nil
}

// coverExtByContentType maps a Content-Type/MIME string to the file
// extension SaveCoverBytes stores it under. Anything not in here is treated
// as "not a usable cover image" by both SaveCoverBytes and DownloadCover.
var coverExtByContentType = map[string]string{
	"image/jpeg": ".jpg",
	"image/jpg":  ".jpg",
	"image/png":  ".png",
	"image/webp": ".webp",
	"image/gif":  ".gif",
}

// maxCoverDownloadSize caps how much of a cover_url response body
// DownloadCover will read — well above what any real cover image needs, so
// a misbehaving or malicious URL can't be used to fill up disk.
const maxCoverDownloadSize = 10 << 20 // 10MB

// HasCover reports whether bookID already has a cover on file. Used by
// grpcserver.ReportComplete to decide whether Worker's extracted/generated
// cover should be persisted, so it never overwrites a cover already
// downloaded from an explicit cover_url at import time (see DownloadCover) —
// that one wins by virtue of running first, before Worker's ingest pipeline
// even starts.
func (s *BookService) HasCover(bookID string) (bool, error) {
	var coverPath string
	if err := s.db.QueryRow(`SELECT cover_path FROM books WHERE id = ?`, bookID).Scan(&coverPath); err != nil {
		return false, err
	}
	return coverPath != "", nil
}

// SaveCoverBytes writes data to coverDir/<bookID><ext> (ext derived from
// contentType) and records the resulting path as the book's cover_path,
// overwriting whatever was there before — callers that must not clobber an
// existing cover check HasCover first. Returns ("", nil) — not an error —
// when contentType isn't a recognized image type or data is empty, since
// both DownloadCover (a URL can 404 into an HTML error page) and Worker's
// report (extraction/generation can legitimately come up empty) need to
// treat "nothing usable" as a normal, non-fatal outcome.
func (s *BookService) SaveCoverBytes(bookID string, data []byte, contentType string) (string, error) {
	ext := coverExtByContentType[strings.ToLower(strings.TrimSpace(contentType))]
	if ext == "" || len(data) == 0 {
		return "", nil
	}

	if err := os.MkdirAll(s.coverDir, 0o755); err != nil {
		return "", fmt.Errorf("create cover dir: %w", err)
	}
	destPath := filepath.Join(s.coverDir, bookID+ext)
	if err := os.WriteFile(destPath, data, 0o644); err != nil {
		return "", fmt.Errorf("write cover file: %w", err)
	}

	if _, err := s.db.Exec(`UPDATE books SET cover_path = ?, updated_at = ? WHERE id = ?`,
		destPath, time.Now().UTC().Format(time.RFC3339), bookID); err != nil {
		return "", fmt.Errorf("update book cover_path: %w", err)
	}
	return destPath, nil
}

// DownloadCover fetches coverURL and saves it via SaveCoverBytes — the
// explicit-cover_url path from BookHandler.Import's cover_url form field.
// Fetched synchronously and immediately at import time rather than deferred
// to display time, because the system supplying the URL (e.g. MyBooks)
// isn't guaranteed to still be reachable whenever a user later opens this
// book's page — the whole point is to have a local copy that outlives that.
// Returns an error for the caller to log and swallow, not something that
// should fail the import itself (see BookHandler.Import).
func isAllowedCoverAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsLoopback() {
		return false
	}
	if addr.Is4() {
		b := addr.As4()
		if b[0] == 0 || (b[0] == 169 && b[1] == 254) {
			return false
		}
	}
	return true
}

func validateCoverURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid cover URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, errors.New("cover URL scheme must be http or https")
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("cover URL host is required")
	}
	if strings.EqualFold(host, "localhost") {
		return nil, errors.New("cover URL host is blocked")
	}
	if addr, err := netip.ParseAddr(host); err == nil && !isAllowedCoverAddr(addr) {
		return nil, errors.New("cover URL IP is blocked")
	}
	return u, nil
}

func newSafeCoverClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip, err := netip.ParseAddr(host); err == nil {
				if !isAllowedCoverAddr(ip) {
					return nil, errors.New("cover URL IP is blocked")
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			}
			if strings.EqualFold(host, "localhost") {
				return nil, errors.New("cover URL host is blocked")
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ipAddr := range ips {
				parsed, ok := netip.AddrFromSlice(ipAddr.IP)
				if !ok || !isAllowedCoverAddr(parsed) {
					return nil, errors.New("cover URL resolved IP is blocked")
				}
			}
			for _, ipAddr := range ips {
				parsed, _ := netip.AddrFromSlice(ipAddr.IP)
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(parsed.Unmap().String(), port))
				if err == nil {
					return conn, nil
				}
			}
			return nil, errors.New("failed to connect to cover host")
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			_, err := validateCoverURL(req.URL.String())
			return err
		},
	}
}

func (s *BookService) DownloadCover(bookID, coverURL string) (string, error) {
	if _, err := validateCoverURL(coverURL); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, coverURL, nil)
	if err != nil {
		return "", fmt.Errorf("build cover request: %w", err)
	}
	client := newSafeCoverClient(15 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch cover: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch cover: unexpected status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCoverDownloadSize+1))
	if err != nil {
		return "", fmt.Errorf("read cover response: %w", err)
	}
	if len(data) > maxCoverDownloadSize {
		return "", fmt.Errorf("cover response exceeds %d bytes", maxCoverDownloadSize)
	}

	contentType := http.DetectContentType(data)
	path, err := s.SaveCoverBytes(bookID, data, contentType)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("unsupported cover content type %q", contentType)
	}
	return path, nil
}

// SaveChapters replaces bookID's chapters. Chapter IDs are assigned by
// Worker (not generated here) so it can tag chunks with the right chapter_id
// in the same pipeline run — see .claude/memory/mynexus_m2_decisions.md.
//
// A rebuild re-splits the same file with fresh chapter IDs, so summaries
// can't be carried over by ID — they're matched by title instead (old
// chapters are consumed in sort_order order, one each, so duplicate titles
// attach deterministically). Without this a rebuild loses every chapter
// summary the user has already paid LLM tokens for, and its vector-store
// wipe leaves nothing to re-embed from.
func (s *BookService) SaveChapters(bookID string, chapters []ParsedChapter) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	oldRows, err := tx.Query(
		`SELECT title, summary, keywords, definitions, "references" FROM chapters WHERE book_id = ? ORDER BY sort_order ASC`, bookID)
	if err != nil {
		return fmt.Errorf("read old chapters: %w", err)
	}
	carried := map[string][]*models.Chapter{}
	for oldRows.Next() {
		var c models.Chapter
		if err := oldRows.Scan(&c.Title, &c.Summary, &c.Keywords, &c.Definitions, &c.References); err != nil {
			oldRows.Close()
			return fmt.Errorf("scan old chapter: %w", err)
		}
		title := strings.TrimSpace(c.Title)
		if title == "" {
			continue
		}
		carried[title] = append(carried[title], &c)
	}
	if err := oldRows.Err(); err != nil {
		oldRows.Close()
		return fmt.Errorf("iterate old chapters: %w", err)
	}
	oldRows.Close()

	if _, err := tx.Exec(`DELETE FROM chapters WHERE book_id = ?`, bookID); err != nil {
		return fmt.Errorf("clear chapters: %w", err)
	}

	stmt, err := tx.Prepare(
		`INSERT INTO chapters (id, book_id, title, level, sort_order, content, summary, keywords, definitions, "references")
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare insert chapter: %w", err)
	}
	defer stmt.Close()

	for _, c := range chapters {
		id := c.ID
		if id == "" {
			id = uuid.NewString()
		}
		summary, keywords, definitions, refs := "", "[]", "[]", "[]"
		title := strings.TrimSpace(c.Title)
		queue := carried[title]
		if len(queue) > 0 {
			summary, keywords, definitions, refs = queue[0].Summary, queue[0].Keywords, queue[0].Definitions, queue[0].References
			carried[title] = queue[1:]
		}
		if _, err := stmt.Exec(id, bookID, c.Title, c.Level, c.SortOrder, c.Content, summary, keywords, definitions, refs); err != nil {
			return fmt.Errorf("insert chapter: %w", err)
		}
	}

	return tx.Commit()
}

// SaveChunks replaces bookID's chunks. Like chapters, chunk IDs come from
// Worker (they double as the vector store's key).
func (s *BookService) SaveChunks(bookID string, chunks []ParsedChunk) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM chunks WHERE book_id = ?`, bookID); err != nil {
		return fmt.Errorf("clear chunks: %w", err)
	}

	stmt, err := tx.Prepare(
		`INSERT INTO chunks (id, chapter_id, book_id, content, token_count, position, vector_id, keywords, start_offset, end_offset)
		 VALUES (?, ?, ?, ?, ?, ?, ?, '[]', ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare insert chunk: %w", err)
	}
	defer stmt.Close()

	for _, c := range chunks {
		if _, err := stmt.Exec(c.ID, c.ChapterID, bookID, c.Content, c.TokenCount, c.Position, c.VectorID, c.StartOffset, c.EndOffset); err != nil {
			return fmt.Errorf("insert chunk: %w", err)
		}
	}

	return tx.Commit()
}

func (s *BookService) ListChunks(bookID, chapterID string, page, size int) ([]models.Chunk, int64, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 500 {
		size = 50
	}

	where := "WHERE book_id = ?"
	args := []any{bookID}
	if chapterID != "" {
		where += " AND chapter_id = ?"
		args = append(args, chapterID)
	}

	var total int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM chunks `+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count chunks: %w", err)
	}

	listArgs := append(append([]any{}, args...), size, (page-1)*size)
	rows, err := s.db.Query(
		`SELECT id, chapter_id, book_id, content, token_count, position, vector_id, keywords, start_offset, end_offset
		 FROM chunks `+where+` ORDER BY position ASC LIMIT ? OFFSET ?`, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list chunks: %w", err)
	}
	defer rows.Close()

	var chunks []models.Chunk
	for rows.Next() {
		var c models.Chunk
		if err := rows.Scan(&c.ID, &c.ChapterID, &c.BookID, &c.Content, &c.TokenCount, &c.Position, &c.VectorID, &c.Keywords, &c.StartOffset, &c.EndOffset); err != nil {
			return nil, 0, fmt.Errorf("scan chunk: %w", err)
		}
		chunks = append(chunks, c)
	}
	return chunks, total, rows.Err()
}

func (s *BookService) ListChapters(bookID string) ([]models.Chapter, error) {
	rows, err := s.db.Query(
		`SELECT id, book_id, title, level, sort_order, content, summary, keywords, definitions, "references"
			 FROM chapters WHERE book_id = ? ORDER BY sort_order ASC`, bookID)
	if err != nil {
		return nil, fmt.Errorf("list chapters: %w", err)
	}
	defer rows.Close()

	var chapters []models.Chapter
	for rows.Next() {
		var c models.Chapter
		if err := rows.Scan(
			&c.ID, &c.BookID, &c.Title, &c.Level, &c.SortOrder, &c.Content,
			&c.Summary, &c.Keywords, &c.Definitions, &c.References,
		); err != nil {
			return nil, fmt.Errorf("scan chapter: %w", err)
		}
		chapters = append(chapters, c)
	}
	return chapters, rows.Err()
}

// ChapterSummaryLite backs GetChapterSummaries — just what Worker's
// post-ingest re-embed pass needs (see grpcserver.GetChapterSummaries).
type ChapterSummaryLite struct {
	ID      string
	Summary string
}

// ListChapterSummaries returns bookID's chapters that already carry a
// non-empty summary, in sort_order order.
func (s *BookService) ListChapterSummaries(bookID string) ([]ChapterSummaryLite, error) {
	rows, err := s.db.Query(
		`SELECT id, summary FROM chapters WHERE book_id = ? AND TRIM(summary) <> '' ORDER BY sort_order ASC`, bookID)
	if err != nil {
		return nil, fmt.Errorf("list chapter summaries: %w", err)
	}
	defer rows.Close()

	var result []ChapterSummaryLite
	for rows.Next() {
		var c ChapterSummaryLite
		if err := rows.Scan(&c.ID, &c.Summary); err != nil {
			return nil, fmt.Errorf("scan chapter summary: %w", err)
		}
		result = append(result, c)
	}
	return result, rows.Err()
}

// UpdateChapterSummary persists one chapter's summary, its own top-N
// keywords, and its LLM-extracted definitions — the map step of
// worker/src/pipelines/summary.py's summarization run, called once per
// chapter as soon as it's ready (not batched), so progress survives a
// mid-run crash/failure. keywordsJSON/definitionsJSON are already-encoded
// JSON arrays (see grpcserver.ReportChapterSummary), same storage
// convention as SetBookSummary's keywordsJSON.
func (s *BookService) UpdateChapterSummary(chapterID, summary, keywordsJSON, definitionsJSON, referencesJSON string) error {
	_, err := s.db.Exec(
		`UPDATE chapters SET summary = ?, keywords = ?, definitions = ?, "references" = ? WHERE id = ?`,
		summary, keywordsJSON, definitionsJSON, referencesJSON, chapterID,
	)
	return err
}

// SetBookSummary persists the whole-book summary and its extracted content
// keywords (JSON-encoded []dto.Keyword-shaped array, already sorted by
// weight descending — see worker/src/pipelines/summary.py) — the reduce
// step, run once after every chapter has a summary.
func (s *BookService) SetBookSummary(bookID, summary, keywordsJSON, readingGuide, referenceIndex string) error {
	// reading_guide / reference_index are coalesced so that a partial
	// "continue" rerun (to_generate only covers a subset of chapters)
	// doesn't wipe out the previously-generated book-level extras —
	// worker only builds these from per-chapter data it actually re-ran,
	// leaving the strings empty when it skipped chapters.
	_, err := s.db.Exec(
		`UPDATE books SET
			summary = ?, keywords = ?,
			reading_guide = CASE WHEN ? = '' THEN reading_guide ELSE ? END,
			reference_index = CASE WHEN ? = '' THEN reference_index ELSE ? END,
			updated_at = ?
		 WHERE id = ?`,
		summary, keywordsJSON,
		readingGuide, readingGuide,
		referenceIndex, referenceIndex,
		time.Now().UTC().Format(time.RFC3339), bookID)
	return err
}

// UpdateBookSummary overwrites just the whole-book summary text (the
// book-detail page's manual edit box — see dto.UpdateBookSummaryRequest),
// leaving keywords untouched unlike SetBookSummary, which the map-reduce
// summarize pipeline uses and always writes both together.
func (s *BookService) UpdateBookSummary(bookID, summary string) error {
	_, err := s.db.Exec(`UPDATE books SET summary = ?, updated_at = ? WHERE id = ?`,
		summary, time.Now().UTC().Format(time.RFC3339), bookID)
	return err
}

// ChapterTitle looks up a single chapter's title, used to enrich search
// results with a human-readable chapter reference.
func (s *BookService) ChapterTitle(chapterID string) (string, error) {
	var title string
	err := s.db.QueryRow(`SELECT title FROM chapters WHERE id = ?`, chapterID).Scan(&title)
	if err != nil {
		return "", err
	}
	return title, nil
}

// GetChapterByID returns one chapter with its full cleaned content, scoped to
// the given book (caller-facing safety: a wrong book_id yields NotFound even
// if the chapter id exists under another book). Backs the chat "read_chapter"
// tool via grpcserver.GetChapterContent.
func (s *BookService) GetChapterByID(bookID, chapterID string) (*models.Chapter, error) {
	var c models.Chapter
	err := s.db.QueryRow(
		`SELECT id, book_id, title, level, sort_order, content FROM chapters WHERE id = ? AND book_id = ?`,
		chapterID, bookID,
	).Scan(&c.ID, &c.BookID, &c.Title, &c.Level, &c.SortOrder, &c.Content)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// KeywordSearchResult is one hit from KeywordSearch, ranked by Postgres's
// ts_rank over the chunks.content_tsv generated column.
type KeywordSearchResult struct {
	ChunkID string
	BookID  string
	Score   float64
}

// KeywordSearch runs a GIN-indexed full-text query against chunks.content_tsv
// (see storage/postgres/migrations/0004_chunk_keyword_search.sql) — this only
// works against the Postgres backend; content_tsv/GIN don't exist on SQLite
// (positioned as small-scale/trial-only, see docs/系统设计文档.md), so callers
// must check cfg.Storage.Database == "postgres" before calling this.
func (s *BookService) KeywordSearch(query string, bookIDs []string, topK int) ([]KeywordSearchResult, error) {
	args := []any{query, query}
	where := `content_tsv @@ plainto_tsquery('simple', ?)`

	if len(bookIDs) > 0 {
		placeholders := make([]string, len(bookIDs))
		for i, id := range bookIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		where += fmt.Sprintf(" AND book_id IN (%s)", strings.Join(placeholders, ", "))
	}
	args = append(args, topK)

	rows, err := s.db.Query(
		`SELECT id, book_id, ts_rank(content_tsv, plainto_tsquery('simple', ?)) AS rank
		 FROM chunks WHERE `+where+`
		 ORDER BY rank DESC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("keyword search: %w", err)
	}
	defer rows.Close()

	var results []KeywordSearchResult
	for rows.Next() {
		var r KeywordSearchResult
		if err := rows.Scan(&r.ChunkID, &r.BookID, &r.Score); err != nil {
			return nil, fmt.Errorf("scan keyword search result: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// ParsedChapter is the shape Worker sends back on task completion.
type ParsedChapter struct {
	ID        string
	Title     string
	Level     int
	SortOrder int
	Content   string
}

// ParsedChunk is the shape Worker sends back on task completion.
type ParsedChunk struct {
	ID          string
	ChapterID   string
	Content     string
	Position    int
	TokenCount  int
	VectorID    string
	StartOffset int
	EndOffset   int
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanBook(row rowScanner) (*models.Book, error) {
	return scanBookRows(row)
}

func scanBookRows(row rowScanner) (*models.Book, error) {
	var b models.Book
	err := row.Scan(&b.ID, &b.UserID, &b.Title, &b.Author, &b.Publisher, &b.Language, &b.PublishDate,
		&b.ISBN, &b.SourceOrigin, &b.SourceFormat, &b.FilePath, &b.Status, &b.Tags, &b.Category, &b.Summary,
		&b.Keywords, &b.ReadingGuide, &b.ReferenceIndex, &b.CoverPath, &b.MyBooksID, &b.CreatedAt, &b.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("scan book: %w", err)
	}
	return &b, nil
}
