import logging
import re
from pathlib import Path

from nodes.parsers.base_parser import BaseParser
from schemas.document import ParsedChapter, ParsedDocument
from util.chapter_title import clean_chapter_title, is_skippable_chapter_title

logger = logging.getLogger(__name__)

_MAX_HEADING_LEN = 60

# Matches common chapter headings in Chinese and English plain-text books,
# e.g. "第一章 ...", "第12回 ...", "Chapter 3 ...".
CHAPTER_PATTERN = re.compile(
    r"^\s*(?:第\s*[0-9一二三四五六七八九十百千零〇两]+\s*[章节回卷部篇]|Chapter\s+\d+\b).*$",
    re.IGNORECASE,
)


def _read_text_with_probe(file_path: str) -> str:
    raw = Path(file_path).read_bytes()
    if raw.startswith((b"\xff\xfe", b"\xfe\xff")):
        try:
            return raw.decode("utf-16")
        except UnicodeDecodeError:
            pass
    for enc in ("utf-8-sig", "utf-8", "gb18030", "utf-16"):
        try:
            return raw.decode(enc)
        except UnicodeDecodeError:
            continue
    logger.warning("TXT 文件编码无法识别，降级为 UTF-8 替换模式: %s", file_path)
    return raw.decode("utf-8", errors="replace")


class TxtParser(BaseParser):
    def __init__(self, skip_backmatter_chapters: bool = True) -> None:
        # See EpubParser.__init__ / config.WorkerConfig.skip_backmatter_chapters.
        self.skip_backmatter_chapters = skip_backmatter_chapters

    @property
    def node_name(self) -> str:
        return "txt_parser"

    @staticmethod
    def supported_formats() -> list[str]:
        return [".txt"]

    def process(self, file_path: str, display_name: str = "") -> ParsedDocument:
        text = _read_text_with_probe(file_path)
        title = Path(display_name).stem if display_name else Path(file_path).stem

        chapters = self._split_chapters(text, fallback_title=title, skip_backmatter_chapters=self.skip_backmatter_chapters)
        return ParsedDocument(title=title, author="", language="", chapters=chapters)

    @staticmethod
    def _split_chapters(text: str, fallback_title: str, skip_backmatter_chapters: bool = True) -> list[ParsedChapter]:
        lines = text.splitlines()
        chapters: list[ParsedChapter] = []
        current_title = fallback_title
        current_lines: list[str] = []
        order = 0

        def flush():
            nonlocal current_lines, order
            content = "\n".join(current_lines).strip()
            cleaned_title = clean_chapter_title(current_title)
            if content and not (skip_backmatter_chapters and is_skippable_chapter_title(cleaned_title)):
                chapters.append(ParsedChapter(title=cleaned_title, level=1, order=order, content=content))
                order += 1
            current_lines = []

        for line in lines:
            stripped = line.strip()
            if stripped and len(stripped) <= _MAX_HEADING_LEN and CHAPTER_PATTERN.match(stripped):
                flush()
                current_title = stripped
            else:
                current_lines.append(line)
        flush()

        if not chapters:
            chapters.append(ParsedChapter(title=clean_chapter_title(fallback_title), level=1, order=0, content=text.strip()))
        return chapters


if __name__ == "__main__":
    # Standalone test: run from worker/src with
    #   python3 -m nodes.parsers.txt_parser path/to/book.txt
    import argparse

    parser = argparse.ArgumentParser(description="Parse a TXT file and print a chapter summary.")
    parser.add_argument("file_path")
    args = parser.parse_args()

    doc = TxtParser().process(args.file_path)
    print(f"title={doc.title!r} chapters={len(doc.chapters)}")
    for c in doc.chapters:
        print(f"  [{c.order}] {c.title!r} ({len(c.content)} chars)")
