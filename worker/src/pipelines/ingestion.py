import logging
import uuid

from config import WorkerConfig, load_config
from grpc_client import CoreApiClient
from nodes.cleaners.whitespace_cleaner import WhitespaceCleaner
from nodes.factory import get_embedder, get_vector_store
from nodes.parsers.epub_parser import EpubParser
from nodes.parsers.pdf_parser import PdfParser
from nodes.parsers.registry import ParserRegistry
from nodes.parsers.txt_parser import TxtParser
from nodes.splitters.token_splitter import TokenSplitter
from schemas.document import Chunk, ParsedDocument
from util import cover_generator
from util.lang_detect import detect_title_language

logger = logging.getLogger(__name__)


class IngestCancelledError(Exception):
    """Raised inside an ingestion run when the user cancelled the task."""


class IngestionPipeline:
    """Parse -> Clean -> Split -> Embed -> upsert into the vector store.

    `parse_and_clean` is the pure, gRPC-free core so it can run standalone
    from the CLI. `run` wraps the full pipeline with the progress/complete/fail
    calls Core API expects (docs/系统设计文档.md §2.3, now gRPC — see
    .claude/memory/mynexus_grpc_migration.md). Embedding and vector upsert
    happen here (Worker side); Core API only ever receives chunk *metadata*
    (no vectors) to persist — see .claude/memory/mynexus_m2_decisions.md for
    why Worker never writes to Core API's database directly.
    """

    def __init__(
        self,
        config: WorkerConfig | None = None,
        embedder=None,
        vector_store=None,
        core_api: CoreApiClient | None = None,
    ) -> None:
        self.config = config or load_config()
        self.parser_registry = ParserRegistry()
        self.parser_registry.register(EpubParser(skip_backmatter_chapters=self.config.skip_backmatter_chapters))
        self.parser_registry.register(PdfParser(skip_backmatter_chapters=self.config.skip_backmatter_chapters))
        self.parser_registry.register(TxtParser(skip_backmatter_chapters=self.config.skip_backmatter_chapters))
        self.cleaner = WhitespaceCleaner()
        self.splitter = TokenSplitter(self.config.splitter.chunk_size, self.config.splitter.chunk_overlap)
        self.embedder = embedder if embedder is not None else get_embedder(self.config)
        self.vector_store = vector_store if vector_store is not None else get_vector_store(self.config)
        self.core_api = core_api if core_api is not None else CoreApiClient(self.config)

    def parse_and_clean(self, file_path: str, display_name: str = "") -> ParsedDocument:
        parser = self.parser_registry.get_parser(file_path)
        document = parser.process(file_path, display_name)
        for chapter in document.chapters:
            chapter.content = self.cleaner.process(chapter.content)
            if not chapter.id:
                chapter.id = str(uuid.uuid4())

        # A directly uploaded file's embedded language metadata is
        # unreliable (missing entirely on TXT, often wrong/default on EPUB)
        # — the title is a better signal, so it wins outright rather than
        # only filling gaps. detect_title_language returns None for an
        # ASCII-only title (can't tell CJK from anything else purely from
        # script), which pipelines/summary.py's language split treats as
        # English — so that's what gets stored here too (MyBooks' code for
        # English, "eng" — see util/lang_detect.py), not whatever the parser
        # happened to read from file metadata.
        document.language = detect_title_language(document.title) or "eng"

        # Fallback cover: the parser found nothing embedded (always true for
        # TXT, sometimes true for an EPUB with no cover item — see
        # nodes/parsers/epub_parser.py's _extract_cover) and Core API hasn't
        # already downloaded one from an explicit cover_url at import time
        # either (Worker has no visibility into that — see
        # grpcserver.ReportComplete, which is where that priority is
        # actually enforced; generating here unconditionally when empty is
        # harmless, just possibly-discarded work on Core API's side).
        if not document.cover:
            cover_bytes = cover_generator.generate_cover(document.title, font_path=self.config.cover_font_path)
            if cover_bytes:
                document.cover = cover_bytes
                document.cover_content_type = "image/jpeg"

        return document

    def run(self, task_id: str, book_id: str, file_path: str, display_name: str = "", cancel_event=None) -> None:
        """Never raises: failures are reported via report_fail instead, since
        this runs inside a background thread with no caller to catch it (see
        server.py's TriggerIngest)."""
        def _check_cancelled(stage: str) -> None:
            if cancel_event is not None and cancel_event.is_set():
                raise IngestCancelledError(f"cancelled before {stage}")

        try:
            _check_cancelled("parsing")
            self.core_api.report_progress(task_id, 10, "parsing")
            # parse_and_clean is also the file-legality check: a corrupt/
            # unsupported file raises here (e.g. EpubParser's epub.read_epub)
            # before anything else runs.
            document = self.parse_and_clean(file_path, display_name)
            _check_cancelled("metadata")
            self.core_api.report_progress(task_id, 25, "metadata_done")
            # Persist title/author/language now, independent of whether the
            # slower/more failure-prone splitting+embedding stages below
            # succeed, so the book's info is never stuck blank because of an
            # unrelated failure (e.g. an embedding API error) later on.
            self.core_api.report_metadata(task_id, document)
            _check_cancelled("splitting")
            self.core_api.report_progress(task_id, 40, "cleaning_done")

            chunks = self.splitter.process(book_id, document.chapters)
            _check_cancelled("embedding")
            self.core_api.report_progress(task_id, 60, "splitting_done")

            if chunks:
                # Purge this book_id's existing vectors first — a rebuild
                # reuses the same book_id (see book_handler.go's rebuildOne)
                # but re-splits from scratch, so without this the old
                # chunk_ids' vectors would linger alongside the new ones as
                # orphans (no matching chunks row, but still retrievable and
                # citable in chat). No-op on a first-time ingest.
                self.vector_store.delete_by_book(book_id)
                batch_size = 32
                for i in range(0, len(chunks), batch_size):
                    _check_cancelled(f"embedding batch {i}")
                    batch = chunks[i : i + batch_size]
                    vectors = self.embedder.process([c.content for c in batch])
                    self.vector_store.upsert(batch, vectors)
                    progress = 60 + int(35 * (i + len(batch)) / len(chunks))
                    self.core_api.report_progress(task_id, min(progress, 95), "embedding")

            _check_cancelled("report_complete")
            self.core_api.report_complete(task_id, document, chunks)
            try:
                self._reembed_summaries(book_id)
            except Exception:  # noqa: BLE001 - best-effort, never fail the ingest over this
                logger.exception("post-ingest summary re-embed failed (task_id=%s book_id=%s)", task_id, book_id)
        except IngestCancelledError as exc:
            logger.warning("ingestion CANCELED (task_id=%s book_id=%s reason=%s)", task_id, book_id, exc)
            try:
                self.vector_store.delete_by_book(book_id)
            except Exception:  # noqa: BLE001 - best-effort vector cleanup
                logger.exception("post-cancel vector cleanup failed (task_id=%s book_id=%s)", task_id, book_id)
            self.core_api.report_fail(task_id, "已被用户取消", canceled=True)
        except Exception as exc:  # noqa: BLE001
            logger.exception("ingestion failed (task_id=%s book_id=%s file_path=%s)", task_id, book_id, file_path)
            self.core_api.report_fail(task_id, str(exc))

    def _reembed_summaries(self, book_id: str) -> None:
        """Re-embeds every non-empty chapter summary plus the whole-book
        summary, straight from Core API's database (get_chapter_summaries).
        The delete_by_book at the top of run() wipes the
        "{chapter_id}:summary"/"{book_id}:summary" vectors along with the
        content chunks, while the summary texts themselves survive a rebuild
        (SaveChapters carries them over by title) — so this restores their
        retrievability at zero LLM cost, instead of leaving the book with
        missing summary vectors until a summarize run finishes.

        Must run after report_complete: the summaries are fetched with their
        (new) chapter ids, which only exist in the database once ReportComplete
        → SaveChapters has persisted this run's chapters. Best-effort: a
        failure here leaves retrieval without those summary vectors but the
        ingest itself already succeeded.
        """
        data = self.core_api.get_chapter_summaries(book_id)
        if data is None:
            logger.warning("summary re-embed skipped: could not fetch summaries for book %s", book_id)
            return
        chunks = [
            Chunk(
                id=f"{item['chapter_id']}:summary", book_id=book_id, chapter_id=item["chapter_id"],
                content=item["summary"], position=-1, token_count=0,
            )
            for item in data["chapters"]
            if item["summary"].strip()
        ]
        if data["book_summary"].strip():
            chunks.append(
                Chunk(id=f"{book_id}:summary", book_id=book_id, chapter_id="", content=data["book_summary"], position=-1, token_count=0)
            )
        if not chunks:
            logger.info("no persisted summaries to re-embed for book %s", book_id)
            return
        batch_size = 32
        for i in range(0, len(chunks), batch_size):
            batch = chunks[i : i + batch_size]
            vectors = self.embedder.process([c.content for c in batch])
            self.vector_store.upsert(batch, vectors)
        logger.info("re-embedded %d summary chunk(s) for book %s", len(chunks), book_id)


if __name__ == "__main__":
    # Standalone dry-run, no Core API/gRPC/embedding involved:
    #   python3 -m pipelines.ingestion path/to/book.epub
    import argparse

    parser = argparse.ArgumentParser(description="Dry-run the ingestion pipeline (parse + clean only).")
    parser.add_argument("file_path")
    args = parser.parse_args()

    doc = IngestionPipeline().parse_and_clean(args.file_path)
    print(f"title={doc.title!r} author={doc.author!r} chapters={len(doc.chapters)}")
    for c in doc.chapters:
        print(f"  [{c.order}] {c.title!r} ({len(c.content)} chars)")
