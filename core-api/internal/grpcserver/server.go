// Package grpcserver implements mynexuspb.CoreApiServiceServer — the gRPC
// counterpart of the old /internal/* HTTP handlers (internal_handler.go,
// removed) that Worker calls to report task progress/completion/failure and
// to run Postgres-only keyword search. See
// .claude/memory/mynexus_grpc_migration.md.
package grpcserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"strings"
	"time"
	"unicode"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	"mynexus/core-api/internal/api/dto"
	"mynexus/core-api/internal/config"
	"mynexus/core-api/internal/coordinator"
	"mynexus/core-api/internal/dispatch"
	"mynexus/core-api/internal/grpcapi/mynexuspb"
	"mynexus/core-api/internal/models"
	"mynexus/core-api/internal/service"
)

// Core API 的 gRPC server 是 Worker 过来的调用入口（ReportProgress/Chat 等）。
// 客户端（Worker 的 Python grpc channel，以及 Core API 自己的 worker_client
// 反向连 Worker）都会发 keepalive ping。Go server 默认的 enforcement policy
// 很严（ClientParameters.Time < 5s 就 ENHANCE_YOUR_CALM），我们把阈值放宽，
// 同时禁用 "too_many_pings" 的直接 disconnect——Python grpcio 默认 30s ping，
// 但实测某些版本会 5s 内连发两次，Go 这边会给 GoAway + ENHANCE_YOUR_CALM，
// 导致 worker 侧收到 stream RPC error、chat 被掐。
var coreAPIKeepaliveEnforcement = keepalive.EnforcementPolicy{
	MinTime:             10 * time.Second, // 客户端 ping 低于 10s 间隔才拒绝
	PermitWithoutStream: true,             // 允许空闲连接也 ping
}

var coreAPIKeepaliveServer = keepalive.ServerParameters{
	MaxConnectionIdle:     5 * time.Minute,
	MaxConnectionAge:      30 * time.Minute,
	MaxConnectionAgeGrace: 10 * time.Second,
	Time:                  30 * time.Second, // server 自己发 ping 的间隔
	Timeout:               5 * time.Second,
}

type CoreAPIServer struct {
	mynexuspb.UnimplementedCoreApiServiceServer

	books      *service.BookService
	tasks      *service.TaskService
	worker     *coordinator.WorkerClient
	dispatcher *dispatch.Dispatcher
	cfg        config.Config
	llmUsage   *service.LLMUsageService
}

func New(cfg config.Config, books *service.BookService, tasks *service.TaskService, worker *coordinator.WorkerClient, dispatcher *dispatch.Dispatcher, llmUsage *service.LLMUsageService) *CoreAPIServer {
	return &CoreAPIServer{cfg: cfg, books: books, tasks: tasks, worker: worker, dispatcher: dispatcher, llmUsage: llmUsage}
}

// Serve blocks, listening on cfg.Server.GRPCPort — run it in a goroutine from main.go.
// Listen binds the gRPC port synchronously — call this from main() *before*
// anything that might call back into Worker (e.g. internal/dispatch.Dispatcher's
// startup recovery pass), which in turn calls back into this port to report
// progress. Split from Serve (below) specifically so main() can guarantee
// the port is actually bound before triggering any such call, rather than
// racing a background goroutine's net.Listen against it — that race was
// real and cost a requeued task its first dispatch attempt (Worker's
// TriggerIngest handler spawns its background thread and calls
// ReportProgress almost immediately; if this port isn't listening yet that
// call fails with UNAVAILABLE, and the task then sits dispatched-but-idle
// since Worker doesn't retry ReportProgress on its own — see
// worker/src/pipelines/ingestion.py's run(), which reports failure and
// stops rather than retrying the callback).
func (s *CoreAPIServer) Listen() (net.Listener, error) {
	lis, err := net.Listen("tcp", ":"+s.cfg.Server.GRPCPort)
	if err != nil {
		return nil, fmt.Errorf("listen on grpc port %s: %w", s.cfg.Server.GRPCPort, err)
	}
	return lis, nil
}

// Serve runs the accept loop against a listener obtained from Listen —
// blocking, meant to be run in its own goroutine from main().
func (s *CoreAPIServer) Serve(lis net.Listener) error {
	grpcServer := grpc.NewServer(
		grpc.KeepaliveEnforcementPolicy(coreAPIKeepaliveEnforcement),
		grpc.KeepaliveParams(coreAPIKeepaliveServer),
		// ReportComplete sends chapter and chunk text together; the default
		// 4 MiB receive limit is too small for ordinary books.
		grpc.MaxRecvMsgSize(256<<20),
	)
	mynexuspb.RegisterCoreApiServiceServer(grpcServer, s)
	return grpcServer.Serve(lis)
}

func (s *CoreAPIServer) ReportProgress(ctx context.Context, req *mynexuspb.ProgressRequest) (*mynexuspb.Ack, error) {
	task, err := s.tasks.GetTask(req.TaskId)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "task not found: %v", err)
	}
	if task.Status == models.TaskStatusCanceled {
		return &mynexuspb.Ack{Ok: true}, nil
	}

	if err := s.tasks.UpdateProgress(req.TaskId, int(req.Progress), req.Stage, req.Message); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	// Only an ingest task in flight means the book itself is "processing" —
	// a summarize task running against an already-ready book shouldn't flip
	// its status backward (see ReportChapterSummary/ReportBookSummary below,
	// which is where a summarize task's own progress lives instead).
	if task.Type == models.TaskTypeIngest {
		if err := s.books.SetStatus(task.BookID, models.BookStatusProcessing); err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
	}
	return &mynexuspb.Ack{Ok: true}, nil
}

// ReportMetadata persists title/author/language as soon as Worker finishes
// parsing, independent of whether splitting/embedding later succeeds — see
// the rpc comment in mynexus.proto for why this exists as its own call
// instead of waiting for ReportComplete.
func (s *CoreAPIServer) ReportMetadata(ctx context.Context, req *mynexuspb.MetadataRequest) (*mynexuspb.Ack, error) {
	task, err := s.tasks.GetTask(req.TaskId)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "task not found: %v", err)
	}
	if task.Status == models.TaskStatusCanceled {
		return &mynexuspb.Ack{Ok: true}, nil
	}

	book := req.Book
	if err := s.books.ApplyParsedMetadata(task.BookID, book.GetTitle(), book.GetAuthor(), book.GetLanguage()); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	return &mynexuspb.Ack{Ok: true}, nil
}

func (s *CoreAPIServer) ReportComplete(ctx context.Context, req *mynexuspb.CompleteRequest) (*mynexuspb.Ack, error) {
	task, err := s.tasks.GetTask(req.TaskId)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "task not found: %v", err)
	}
	if task.Status == models.TaskStatusCanceled {
		return &mynexuspb.Ack{Ok: true}, nil
	}

	chapters := make([]service.ParsedChapter, 0, len(req.Chapters))
	for _, ch := range req.Chapters {
		chapters = append(chapters, service.ParsedChapter{
			ID: ch.Id, Title: ch.Title, Level: int(ch.Level), SortOrder: int(ch.SortOrder), Content: ch.Content,
		})
	}
	if err := s.books.SaveChapters(task.BookID, chapters); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}

	chunks := make([]service.ParsedChunk, 0, len(req.Chunks))
	for _, ch := range req.Chunks {
		chunks = append(chunks, service.ParsedChunk{
			ID: ch.Id, ChapterID: ch.ChapterId, Content: ch.Content,
			Position: int(ch.Position), TokenCount: int(ch.TokenCount), VectorID: ch.VectorId,
			StartOffset: int(ch.StartOffset), EndOffset: int(ch.EndOffset),
		})
	}
	if err := s.books.SaveChunks(task.BookID, chunks); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}

	book := req.Book
	if err := s.books.ApplyParsedMetadata(task.BookID, book.GetTitle(), book.GetAuthor(), book.GetLanguage()); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	// Ingest/vectorize done but chapter summaries + whole-book summary are
	// still pending — mark processing so the UI doesn't show the book as
	// ready to answer Q&A yet. ReportBookSummary flips this to ready once
	// the whole pipeline finishes.
	if err := s.books.SetStatus(task.BookID, models.BookStatusProcessing); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if err := s.tasks.Complete(req.TaskId); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	// This ingest task just freed a worker.max_concurrent_tasks slot —
	// immediately try handing the next queued one to Worker instead of
	// waiting for the next unrelated trigger/health-check tick to notice.
	s.dispatcher.TryDispatch()

	// Worker always tries to produce a cover (extracted from the EPUB, or
	// title-generated as a fallback — see worker/src/util/cover_generator.py)
	// regardless of whether one's already set, since it has no visibility
	// into Core API's database (see .claude/memory/mynexus_m2_decisions.md).
	// So the decision of whether to keep it lives here: only accept it if
	// the book doesn't already have a cover from an explicit cover_url given
	// at import time (BookHandler.Import) — that one wins by running first,
	// before this ingest even started. Best-effort either way; a cover is
	// never worth failing an otherwise-successful ingest over.
	if len(req.Cover) > 0 {
		if hasCover, err := s.books.HasCover(task.BookID); err == nil && !hasCover {
			_, _ = s.books.SaveCoverBytes(task.BookID, req.Cover, req.CoverContentType)
		}
	}

	// Auto-chain a summarize run onto every completed ingest (fresh import
	// or Rebuild — both go through TriggerIngest/ReportComplete) so chapter
	// + book summaries show up without the user having to separately click
	// "总结全书" in BookDetailView.vue afterwards. Best-effort: a chapterless
	// book (parser found nothing usable) or an unreachable Worker just skips
	// this silently rather than failing the ingest itself, which already
	// succeeded and shouldn't be reported as broken over this.
	if len(chapters) > 0 {
		s.autoSummarize(task.BookID)
	}

	return &mynexuspb.Ack{Ok: true}, nil
}

// autoSummarize fires the map-reduce summarization pipeline (see
// worker/src/pipelines/summary.py) for a book that just finished ingesting.
// Runs in "continue" mode (ForceRestart=false): chapters already carrying a
// summary in the database are skipped by worker, which is what makes a
// rebuild cheap — SaveChapters carries summaries over by title, so a rebuild
// triggered by an embedding-model or chunk-size change (content unchanged
// per chapter) only pays for the chapters that are genuinely missing one,
// plus the one whole-book reduce call. The manual "重新总结全书" button
// (book_handler.summarizeOne) stays on restart mode; that one is an explicit
// request to redo every chapter.
//
// Chapters are read back from the database rather than reusing ReportComplete's
// freshly parsed ones: ParsedChapter carries no Summary field, so passing
// those through would leave every chapter's summary empty in the request and
// defeat the skip above entirely.
func (s *CoreAPIServer) autoSummarize(bookID string) {
	book, err := s.books.GetBook(bookID)
	if err != nil {
		return
	}

	chapters, err := s.books.ListChapters(bookID)
	if err != nil || len(chapters) == 0 {
		return
	}

	task, err := s.tasks.CreateTask(bookID, book.UserID, models.TaskTypeSummarize)
	if err != nil {
		return
	}

	reqChapters := make([]coordinator.SummarizeChapter, 0, len(chapters))
	reused := 0
	for _, ch := range chapters {
		if strings.TrimSpace(ch.Summary) != "" {
			reused++
		}
		reqChapters = append(reqChapters, coordinator.SummarizeChapter{
			ID: ch.ID, Title: ch.Title, Level: ch.Level, Content: ch.Content, Summary: ch.Summary,
			Keywords: ch.Keywords, References: ch.References,
		})
	}
	log.Printf("book %s: auto-summarize (continue) over %d chapter(s), %d already summarized", bookID, len(reqChapters), reused)
	if err := s.worker.TriggerSummarize(coordinator.SummarizeRequest{
		TaskID: task.ID, BookID: bookID, Chapters: reqChapters, ForceRestart: false, Language: book.Language,
	}); err != nil {
		_ = s.tasks.Fail(task.ID, err.Error())
	}
}

func (s *CoreAPIServer) ReportFail(ctx context.Context, req *mynexuspb.FailRequest) (*mynexuspb.Ack, error) {
	task, err := s.tasks.GetTask(req.TaskId)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "task not found: %v", err)
	}
	if task.Status == models.TaskStatusCanceled {
		if task.Type == models.TaskTypeIngest {
			s.dispatcher.TryDispatch()
		}
		return &mynexuspb.Ack{Ok: true}, nil
	}

	// A user-cancelled run reports canceled=true (see worker summary.py's
	// CancelledError path) and gets the distinct terminal status so the UI
	// shows "已取消" instead of a red failure.
	if req.Canceled {
		err = s.tasks.Cancel(req.TaskId)
	} else {
		err = s.tasks.Fail(req.TaskId, req.ErrorMsg)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	// See the matching guard in ReportProgress: a failed summarize run
	// shouldn't mark an already-ready book as failed.
	if task.Type == models.TaskTypeIngest {
		if err := s.books.SetStatus(task.BookID, models.BookStatusFailed); err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		// Same reasoning as ReportComplete: a failed ingest task also frees
		// a worker.max_concurrent_tasks slot.
		s.dispatcher.TryDispatch()
	}
	return &mynexuspb.Ack{Ok: true}, nil
}

// ReportChapterSummary persists one chapter's summary immediately (the map
// step of a summarize task — see the rpc comment in mynexus.proto). Doesn't
// touch the book's status or the task's completion state.
func (s *CoreAPIServer) ReportChapterSummary(ctx context.Context, req *mynexuspb.ChapterSummaryRequest) (*mynexuspb.Ack, error) {
	if _, err := s.tasks.GetTask(req.TaskId); err != nil {
		return nil, status.Errorf(codes.NotFound, "task not found: %v", err)
	}

	keywords := make([]dto.KeywordResponse, 0, len(req.Keywords))
	for _, kw := range req.Keywords {
		keywords = append(keywords, dto.KeywordResponse{Term: kw.Term, Weight: kw.Weight})
	}
	keywordsJSON, err := json.Marshal(keywords)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal keywords: %v", err)
	}

	definitions := make([]dto.DefinitionResponse, 0, len(req.Definitions))
	for _, def := range req.Definitions {
		definitions = append(definitions, dto.DefinitionResponse{Name: def.Name, Content: def.Content})
	}
	definitionsJSON, err := json.Marshal(definitions)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal definitions: %v", err)
	}

	referencesJSON, err := json.Marshal(req.References)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal references: %v", err)
	}

	if err := s.books.UpdateChapterSummary(req.ChapterId, req.Summary, string(keywordsJSON), string(definitionsJSON), string(referencesJSON)); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	return &mynexuspb.Ack{Ok: true}, nil
}

// ReportBookSummary persists the whole-book summary (the reduce step) and
// marks the summarize task completed.
func (s *CoreAPIServer) ReportBookSummary(ctx context.Context, req *mynexuspb.BookSummaryRequest) (*mynexuspb.Ack, error) {
	if _, err := s.tasks.GetTask(req.TaskId); err != nil {
		return nil, status.Errorf(codes.NotFound, "task not found: %v", err)
	}

	keywords := make([]dto.KeywordResponse, 0, len(req.Keywords))
	for _, kw := range req.Keywords {
		keywords = append(keywords, dto.KeywordResponse{Term: kw.Term, Weight: kw.Weight})
	}
	keywordsJSON, err := json.Marshal(keywords)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal keywords: %v", err)
	}

	if err := s.books.SetBookSummary(
		req.BookId, req.Summary, string(keywordsJSON),
		req.GetReadingGuide(), req.GetReferenceIndex(),
	); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if err := s.books.SetStatus(req.BookId, models.BookStatusReady); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if err := s.tasks.Complete(req.TaskId); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	return &mynexuspb.Ack{Ok: true}, nil
}

// ReportTokenUsage is the fire-and-forget accounting sink — it never fails
// the calling Worker's pipeline (summary / ingest / chat) because a
// book can still be perfectly useful even if one usage row couldn't be
// written. Errors are logged but we return Ok regardless so Worker-side
// retry logic (if any) doesn't kick in.
func (s *CoreAPIServer) ReportTokenUsage(ctx context.Context, req *mynexuspb.TokenUsageRequest) (*mynexuspb.Ack, error) {
	if err := s.llmUsage.Insert(
		req.GetTaskId(), req.GetBookId(), req.GetTaskType(),
		req.GetLlmProvider(), req.GetLlmModel(), req.GetCallSite(),
		int(req.GetPromptTokens()), int(req.GetCompletionTokens()), int(req.GetTotalTokens()),
	); err != nil {
		// Best-effort: log and swallow. Token accounting failing must
		// never abort an ingest or summarize task that was otherwise
		// producing real progress.
		fmt.Printf("WARN: ReportTokenUsage insert failed: %v\n", err)
	}
	return &mynexuspb.Ack{Ok: true}, nil
}

// KeywordSearch is Postgres-only (see .claude/memory/mynexus_keyword_search_gin.md);
// on SQLite it returns NOT_FOUND so Worker falls back to its in-process BM25 pass.
func (s *CoreAPIServer) KeywordSearch(ctx context.Context, req *mynexuspb.KeywordSearchRequest) (*mynexuspb.KeywordSearchResponse, error) {
	if s.cfg.Storage.Database != "postgres" {
		return nil, status.Error(codes.NotFound, "keyword search requires the postgres backend")
	}

	topK := int(req.TopK)
	if topK <= 0 {
		topK = 20
	}

	results, err := s.books.KeywordSearch(req.Query, req.BookIds, topK)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}

	items := make([]*mynexuspb.KeywordSearchResult, 0, len(results))
	for _, r := range results {
		items = append(items, &mynexuspb.KeywordSearchResult{ChunkId: r.ChunkID, BookId: r.BookID, Score: r.Score})
	}
	return &mynexuspb.KeywordSearchResponse{Results: items}, nil
}

// GetLibraryStats backs the chat assistant's "get_library_stats" tool (see
// .claude/memory/mynexus_chat_tool_calling.md) — read-only, no task/session
// context needed, unlike every other CoreApiService RPC above.
func (s *CoreAPIServer) GetLibraryStats(ctx context.Context, req *mynexuspb.LibraryStatsRequest) (*mynexuspb.LibraryStatsResponse, error) {
	counts, err := s.books.CountByStatus()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}

	total := 0
	byStatus := make([]*mynexuspb.BookStatusCount, 0, len(counts))
	for st, n := range counts {
		total += n
		byStatus = append(byStatus, &mynexuspb.BookStatusCount{Status: st, Count: int32(n)})
	}
	return &mynexuspb.LibraryStatsResponse{TotalBooks: int32(total), ByStatus: byStatus}, nil
}

// bookInfoMatchLimit caps how many books one GetBookInfo call can return —
// a vague/empty query shouldn't dump the whole library into a single tool
// result the LLM then has to wade through.
const bookInfoMatchLimit = 5

// GetChapterContent backs the chat assistant's "read_chapter" tool — see the
// rpc comment in mynexus.proto for why this exists as a separate lookup from
// GetBookInfo (sequential-reading questions need full cleaned chapter text,
// not metadata/summaries).
func (s *CoreAPIServer) GetChapterContent(ctx context.Context, req *mynexuspb.ChapterContentRequest) (*mynexuspb.ChapterContentResponse, error) {
	chapter, err := s.books.GetChapterByID(req.BookId, req.ChapterId)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "chapter not found: %v", err)
	}
	return &mynexuspb.ChapterContentResponse{
		ChapterId: chapter.ID,
		Title:     chapter.Title,
		Content:   chapter.Content,
		SortOrder: int32(chapter.SortOrder),
	}, nil
}

const (
	chapterTextNgramSize = 4
	chapterTextMinScore  = 0.5
)

// normalizeChapterText drops whitespace/punctuation so a reader-side excerpt
// can still be compared with the cleaned chapter body stored in the database.
func normalizeChapterText(value string) []rune {
	out := make([]rune, 0, len(value))
	for _, r := range strings.ToLower(value) {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// chapterTextOverlap scores how much of target appears as n-grams in content
// when an exact normalized containment check fails.
func chapterTextOverlap(target, content []rune) float64 {
	if len(target) < chapterTextNgramSize || len(content) < chapterTextNgramSize {
		return 0
	}
	contentGrams := make(map[string]struct{}, len(content))
	for i := 0; i+chapterTextNgramSize <= len(content); i++ {
		contentGrams[string(content[i:i+chapterTextNgramSize])] = struct{}{}
	}
	matched, total := 0, 0
	for i := 0; i+chapterTextNgramSize <= len(target); i++ {
		total++
		if _, ok := contentGrams[string(target[i:i+chapterTextNgramSize])]; ok {
			matched++
		}
	}
	if total == 0 {
		return 0
	}
	return float64(matched) / float64(total)
}

// LocateChapterByText maps a ~50 character reader excerpt to the chapter whose
// stored body contains it. Read-only; empty chapter_id means no confident match.
func (s *CoreAPIServer) LocateChapterByText(ctx context.Context, req *mynexuspb.LocateChapterByTextRequest) (*mynexuspb.LocateChapterByTextResponse, error) {
	target := normalizeChapterText(req.Text)
	if req.BookId == "" || len(target) == 0 {
		return &mynexuspb.LocateChapterByTextResponse{}, nil
	}
	chapters, err := s.books.ListChapters(req.BookId)
	if err != nil {
		log.Printf("[grpc] LocateChapterByText list chapters failed: book_id=%s err=%v", req.BookId, err)
		return &mynexuspb.LocateChapterByTextResponse{}, nil
	}
	var best models.Chapter
	bestScore := 0.0
	for _, c := range chapters {
		content := normalizeChapterText(c.Content)
		if len(content) == 0 {
			continue
		}
		score := 0.0
		if strings.Contains(string(content), string(target)) {
			score = 1.0
		} else {
			score = chapterTextOverlap(target, content)
		}
		if score > bestScore {
			best, bestScore = c, score
		}
		if score == 1.0 {
			break
		}
	}
	if bestScore < chapterTextMinScore {
		log.Printf("[grpc] LocateChapterByText no match: book_id=%s score=%.2f text=%q", req.BookId, bestScore, req.Text)
		return &mynexuspb.LocateChapterByTextResponse{Score: bestScore}, nil
	}
	log.Printf("[grpc] LocateChapterByText matched: book_id=%s chapter_id=%s title=%s score=%.2f",
		req.BookId, best.ID, best.Title, bestScore)
	return &mynexuspb.LocateChapterByTextResponse{
		ChapterId: best.ID,
		Title:     best.Title,
		SortOrder: int32(best.SortOrder),
		Score:     bestScore,
	}, nil
}

// GetBookInfo backs the chat assistant's "get_book_info" tool (see
// .claude/memory/mynexus_chat_tool_calling.md) — returns book metadata plus
// the whole-book and per-chapter summaries already generated by
// worker/src/pipelines/summary.py, so the assistant can answer "这本书讲了
// 什么"/"作者是谁" style questions directly instead of falling back to
// chunk-level RAG retrieval for what's structurally a lookup.
func (s *CoreAPIServer) GetBookInfo(ctx context.Context, req *mynexuspb.BookInfoRequest) (*mynexuspb.BookInfoResponse, error) {
	var books []models.Book
	if req.BookId != "" {
		book, err := s.books.GetBook(req.BookId)
		if err != nil {
			log.Printf("[grpc] GetBookInfo by id failed: book_id=%s err=%v", req.BookId, err)
			return &mynexuspb.BookInfoResponse{}, nil
		}
		books = []models.Book{*book}
	} else {
		var err error
		books, _, err = s.books.ListBooks(1, bookInfoMatchLimit, "", req.Query)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
	}

	items := make([]*mynexuspb.BookInfo, 0, len(books))
	for _, b := range books {
		var tags []string
		_ = json.Unmarshal([]byte(b.Tags), &tags)

		chapters, err := s.books.ListChapters(b.ID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		chapterInfos := make([]*mynexuspb.ChapterInfo, 0, len(chapters))
		for _, c := range chapters {
			chapterInfos = append(chapterInfos, &mynexuspb.ChapterInfo{
				ChapterId: c.ID, Title: c.Title, Summary: c.Summary, SortOrder: int32(c.SortOrder),
			})
		}

		items = append(items, &mynexuspb.BookInfo{
			BookId: b.ID, Title: b.Title, Author: b.Author, Publisher: b.Publisher,
			Category: b.Category, Tags: tags, Summary: b.Summary, Chapters: chapterInfos,
		})
	}
	return &mynexuspb.BookInfoResponse{Books: items}, nil
}

// GetChapterSummaries serves Worker's post-ingest re-embed pass (see
// pipelines/ingestion.py): chapter summaries survive a rebuild in the
// database (SaveChapters carries them over by title), but their vector-store
// records don't survive Worker's own delete_by_book — this returns the
// non-empty ones plus the whole-book summary so Worker can re-embed them.
func (s *CoreAPIServer) GetChapterSummaries(ctx context.Context, req *mynexuspb.ChapterSummariesRequest) (*mynexuspb.ChapterSummariesResponse, error) {
	if req.BookId == "" {
		return nil, status.Errorf(codes.InvalidArgument, "book_id is required")
	}

	chapters, err := s.books.ListChapterSummaries(req.BookId)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	entries := make([]*mynexuspb.ChapterSummaryEntry, 0, len(chapters))
	for _, c := range chapters {
		entries = append(entries, &mynexuspb.ChapterSummaryEntry{ChapterId: c.ID, Summary: c.Summary})
	}

	bookSummary := ""
	if book, err := s.books.GetBook(req.BookId); err == nil {
		bookSummary = book.Summary
	}
	return &mynexuspb.ChapterSummariesResponse{Chapters: entries, BookSummary: bookSummary}, nil
}
