import logging
import uuid

from nodes.splitters.base_splitter import BaseSplitter
from schemas.document import Chunk, ParsedChapter
from util.tokens import count_tokens

logger = logging.getLogger(__name__)


_BOUNDARY_GROUPS = (
    ("\n\n",),
    ("\n",),
    ("。", "！", "？", ".", "!", "?"),
    ("；", ";", "，", ",", " "),
)


class TokenSplitter(BaseSplitter):
    def __init__(self, chunk_size: int = 150, chunk_overlap: int = 30) -> None:
        self.chunk_size_chars = max(int(chunk_size), 1)
        self.chunk_overlap_chars = max(int(chunk_overlap), 0)

    @property
    def node_name(self) -> str:
        return "token_splitter"

    def _find_split_end(self, text: str, start: int) -> int:
        hard_end = min(start + self.chunk_size_chars, len(text))
        if hard_end >= len(text):
            return hard_end
        min_end = start + max(self.chunk_size_chars // 2, 1)
        for group in _BOUNDARY_GROUPS:
            best = -1
            for sep in group:
                pos = text.rfind(sep, min_end, hard_end)
                if pos > best:
                    best = pos
            if best >= min_end:
                end = best + (len("\n\n") if group == ("\n\n",) else 1)
                if end > start:
                    return end
        return hard_end

    def process(self, book_id: str, chapters: list[ParsedChapter]) -> list[Chunk]:
        chunks: list[Chunk] = []
        position = 0

        for chapter in chapters:
            text = chapter.content
            if not text:
                continue
            start = 0
            while start < len(text):
                end = self._find_split_end(text, start)
                raw = text[start:end]
                piece = raw.strip()
                if piece:
                    lead = len(raw) - len(raw.lstrip())
                    trail = len(raw) - len(raw.rstrip())
                    chunks.append(
                        Chunk(
                            id=str(uuid.uuid4()),
                            book_id=book_id,
                            chapter_id=chapter.id,
                            content=piece,
                            position=position,
                            token_count=count_tokens(piece),
                            start_offset=start + lead,
                            end_offset=end - trail,
                        )
                    )
                    position += 1
                if end >= len(text):
                    break
                start = max(end - self.chunk_overlap_chars, start + 1)

        logger.info(
            "split done: chapters=%d chunks=%d chunk_size_chars=%d chunk_overlap_chars=%d avg_tokens=%.1f",
            len(chapters),
            len(chunks),
            self.chunk_size_chars,
            self.chunk_overlap_chars,
            (sum(c.token_count for c in chunks) / len(chunks)) if chunks else 0.0,
        )
        return chunks


if __name__ == "__main__":
    # Standalone test: run from worker/src with
    #   python3 -m nodes.splitters.token_splitter path/to/book.epub
    import argparse

    from pipelines.ingestion import IngestionPipeline

    parser = argparse.ArgumentParser(description="Parse+clean a file, then split it and print chunk stats.")
    parser.add_argument("file_path")
    parser.add_argument("--chunk-size", type=int, default=150)
    parser.add_argument("--chunk-overlap", type=int, default=30)
    args = parser.parse_args()

    document = IngestionPipeline().parse_and_clean(args.file_path)
    splitter = TokenSplitter(args.chunk_size, args.chunk_overlap)
    result = splitter.process("cli-book", document.chapters)
    print(f"chapters={len(document.chapters)} chunks={len(result)}")
    for c in result[:5]:
        print(f"  [{c.position}] chapter={c.chapter_id} chars={len(c.content)} tokens={c.token_count} {c.content[:40]!r}...")
