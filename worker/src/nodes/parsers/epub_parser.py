from dataclasses import dataclass
import logging
import os
from pathlib import Path
import posixpath
import re
import tempfile
from urllib.parse import unquote
import zipfile

import ebooklib
from bs4 import BeautifulSoup, Comment, Declaration, NavigableString, ProcessingInstruction, Tag
from ebooklib import epub
from lxml import etree

from nodes.parsers.base_parser import BaseParser
from schemas.document import ParsedChapter, ParsedDocument
from util.chapter_title import clean_chapter_title, is_skippable_chapter_title

logger = logging.getLogger(__name__)

_BLOCK_TAGS = frozenset({
    "p",
    "div",
    "h1",
    "h2",
    "h3",
    "h4",
    "h5",
    "h6",
    "li",
    "blockquote",
    "pre",
    "td",
    "th",
    "section",
    "article",
    "dl",
    "dt",
    "dd",
    "figcaption",
    "aside",
})
_IGNORED_TAGS = frozenset({"script", "style", "noscript"})
_FOOTNOTE_ASIDE_TOKENS = frozenset({"footnote", "endnote", "rearnote", "doc-footnote", "doc-endnote"})

_OPF_NS = "http://www.idpf.org/2007/opf"
_CONTAINER_NS = "urn:oasis:names:tc:opendocument:xmlns:container"


@dataclass(frozen=True)
class _TocEntry:
    path: str
    fragment: str
    title: str
    level: int


def _normalize_epub_path(href: str, base_dir: str = "") -> tuple[str, str]:
    """Splits href into (normalized_posix_path, fragment), decoding URL escapes
    and resolving relative segments against base_dir."""
    if not href:
        return "", ""
    path_part, _, fragment = href.partition("#")
    path_part = path_part.split("?", 1)[0]
    path_part = unquote(path_part).replace("\\", "/").strip()
    fragment = unquote(fragment).strip()
    if not path_part:
        return "", fragment
    if base_dir and not path_part.startswith("/"):
        joined = posixpath.join(base_dir, path_part)
    else:
        joined = path_part
    norm = posixpath.normpath(joined).lstrip("/")
    while norm.startswith("../"):
        norm = norm[3:]
    if norm == ".":
        norm = ""
    return norm, fragment


def _href_key(href: str) -> str:
    """Basename fallback key for malformed TOC hrefs (URL-decoded)."""
    norm, _ = _normalize_epub_path(href)
    return posixpath.basename(norm)


def _is_footnote_aside(tag: Tag) -> bool:
    """True only for footnote/endnote <aside> elements, keeping general callouts."""
    for attr, val in tag.attrs.items():
        attr_lower = attr.lower()
        if attr_lower == "role" or attr_lower == "type" or attr_lower.endswith(":type"):
            tokens = val if isinstance(val, list) else str(val).split()
            for tok in tokens:
                if tok.strip().lower() in _FOOTNOTE_ASIDE_TOKENS:
                    return True
    return False


def _item_bytes(item) -> bytes:
    """Returns raw item bytes without ebooklib's pretty-printing re-serialization,
    which otherwise injects whitespace between inline tags and returns b'' on
    slightly malformed HTML."""
    raw = getattr(item, "content", None)
    if isinstance(raw, (bytes, bytearray)) and raw:
        return bytes(raw)
    if isinstance(raw, str) and raw:
        return raw.encode("utf-8")
    return item.get_content()


class EpubParser(BaseParser):
    def __init__(self, skip_backmatter_chapters: bool = True) -> None:
        # See config.WorkerConfig.skip_backmatter_chapters / system settings
        # "生成章节总结时跳过书后参考书目及索引章节" — IngestionPipeline wires
        # this from config at registration time (nodes/parsers/registry.py).
        self.skip_backmatter_chapters = skip_backmatter_chapters

    @property
    def node_name(self) -> str:
        return "epub_parser"

    @staticmethod
    def supported_formats() -> list[str]:
        return [".epub"]

    def process(self, file_path: str, display_name: str = "") -> ParsedDocument:
        book = self._read_epub(file_path)

        title = self._meta(book, "title").strip()
        if not title:
            title = Path(display_name or file_path).stem
        author = self._meta(book, "creator")
        language = self._meta(book, "language")

        spine_docs: list[tuple[str, epub.EpubItem]] = []
        for idref, _linear in book.spine:
            item = book.get_item_with_id(idref)
            if item is None or item.get_type() != ebooklib.ITEM_DOCUMENT:
                continue
            if isinstance(item, (epub.EpubNav, epub.EpubNcx)):
                continue
            item_path, _ = _normalize_epub_path(item.get_name())
            spine_docs.append((item_path, item))

        entries_by_doc, has_toc = self._resolve_toc_by_spine(book, [p for p, _ in spine_docs])

        chapters: list[ParsedChapter] = []
        order = 0
        seen_first_toc_doc = False

        for doc_path, item in spine_docs:
            soup = BeautifulSoup(_item_bytes(item), "html.parser")
            doc_entries = entries_by_doc.get(doc_path, [])

            if not has_toc:
                text = self._extract_text(soup)
                if not text:
                    continue
                heading = soup.find(["h1", "h2", "h3"])
                chapter_title = clean_chapter_title(
                    (heading.get_text(" ") if heading else None)
                    or title
                    or f"Chapter {order + 1}"
                )
                if self.skip_backmatter_chapters and is_skippable_chapter_title(chapter_title):
                    continue
                chapters.append(ParsedChapter(title=chapter_title, level=1, order=order, content=text))
                order += 1
                continue

            if not doc_entries:
                if not seen_first_toc_doc:
                    # Front-matter before the first TOC chapter (cover, half-title page, etc.).
                    continue
                text = self._extract_text(soup)
                if not text:
                    continue
                heading = soup.find(["h1", "h2"])
                heading_title = clean_chapter_title(heading.get_text(" ")) if heading else ""
                if heading_title and self.skip_backmatter_chapters and is_skippable_chapter_title(heading_title):
                    continue
                if heading_title and len(heading_title) <= 80 and (not chapters or heading_title != chapters[-1].title):
                    chapters.append(ParsedChapter(title=heading_title, level=1, order=order, content=text))
                    order += 1
                elif chapters:
                    chapters[-1].content = f"{chapters[-1].content}\n{text}"
                else:
                    chapters.append(ParsedChapter(title=title or f"Chapter {order + 1}", level=1, order=order, content=text))
                    order += 1
                continue

            seen_first_toc_doc = True
            has_distinct_fragments = len({e.fragment for e in doc_entries if e.fragment}) >= 1 and len(doc_entries) > 1
            if has_distinct_fragments:
                preamble, sliced = self._split_document_by_anchors(soup, doc_entries)
                if sliced is not None:
                    if preamble:
                        if chapters:
                            chapters[-1].content = f"{chapters[-1].content}\n{preamble}"
                        elif sliced:
                            first_entry, first_text = sliced[0]
                            sliced[0] = (first_entry, f"{preamble}\n{first_text}" if first_text else preamble)
                    for entry, slice_text in sliced:
                        if not slice_text:
                            continue
                        chapter_title = clean_chapter_title(entry.title)
                        if self.skip_backmatter_chapters and is_skippable_chapter_title(chapter_title):
                            continue
                        chapters.append(
                            ParsedChapter(
                                title=chapter_title or f"Chapter {order + 1}",
                                level=max(1, entry.level),
                                order=order,
                                content=slice_text,
                            )
                        )
                        order += 1
                    continue

            text = self._extract_text(soup)
            if not text:
                continue
            primary = doc_entries[0]
            heading = soup.find(["h1", "h2", "h3"])
            chapter_title = clean_chapter_title(
                primary.title
                or (heading.get_text(" ") if heading else None)
                or title
                or f"Chapter {order + 1}"
            )
            if self.skip_backmatter_chapters and is_skippable_chapter_title(chapter_title):
                continue
            chapters.append(
                ParsedChapter(title=chapter_title, level=max(1, primary.level), order=order, content=text)
            )
            order += 1

        if not chapters:
            chapters.append(ParsedChapter(title=title or "Untitled", level=1, order=0, content=""))

        cover, cover_content_type = self._extract_cover(book)
        return ParsedDocument(
            title=title, author=author, language=language, chapters=chapters,
            cover=cover, cover_content_type=cover_content_type,
        )

    @classmethod
    def _resolve_toc_by_spine(
        cls, book: "epub.EpubBook", spine_paths: list[str]
    ) -> tuple[dict[str, list[_TocEntry]], bool]:
        """Collects TOC entries from EPUB3 nav, EPUB2 NCX, and ebooklib's
        book.toc, maps them onto spine_paths, and picks the richest source."""
        spine_set = set(spine_paths)
        basename_counts: dict[str, int] = {}
        basename_to_path: dict[str, str] = {}
        for p in spine_paths:
            bn = posixpath.basename(p)
            basename_counts[bn] = basename_counts.get(bn, 0) + 1
            basename_to_path[bn] = p
        unique_basenames = {bn: p for bn, p in basename_to_path.items() if basename_counts[bn] == 1}

        def map_entries(entries: list[_TocEntry]) -> tuple[dict[str, list[_TocEntry]], int]:
            grouped: dict[str, list[_TocEntry]] = {}
            matched_keys: set[tuple[str, str]] = set()
            for entry in entries:
                target = entry.path if entry.path in spine_set else unique_basenames.get(posixpath.basename(entry.path))
                if not target:
                    continue
                grouped.setdefault(target, []).append(
                    _TocEntry(path=target, fragment=entry.fragment, title=entry.title, level=entry.level)
                )
                matched_keys.add((target, entry.fragment))
            return grouped, len(matched_keys)

        candidates: list[tuple[int, int, dict[str, list[_TocEntry]]]] = []
        raw_sources: list[tuple[int, list[_TocEntry]]] = [
            (2, cls._parse_nav_toc(book)),
            (1, cls._parse_ncx_toc(book)),
            (0, cls._parse_ebooklib_toc(book)),
        ]
        for priority, entries in raw_sources:
            if not entries:
                continue
            grouped, match_count = map_entries(entries)
            if match_count > 0:
                candidates.append((match_count, priority, grouped))

        if not candidates:
            return {}, False
        candidates.sort(key=lambda item: (item[0], item[1]), reverse=True)
        return candidates[0][2], True

    @staticmethod
    def _parse_ebooklib_toc(book: "epub.EpubBook") -> list[_TocEntry]:
        entries: list[_TocEntry] = []

        def visit(items, level: int) -> None:
            for item in items:
                if isinstance(item, tuple):
                    if len(item) == 2 and not isinstance(item[0], (list, tuple)):
                        section, children = item
                        href = getattr(section, "href", None)
                        entry_title = getattr(section, "title", None)
                        if href and entry_title and str(entry_title).strip():
                            path, fragment = _normalize_epub_path(href)
                            if path:
                                entries.append(_TocEntry(path=path, fragment=fragment, title=str(entry_title).strip(), level=level))
                        visit(children, level + 1)
                    else:
                        visit(item, level)
                elif isinstance(item, list):
                    visit(item, level)
                else:
                    href = getattr(item, "href", None)
                    entry_title = getattr(item, "title", None)
                    if href and entry_title and str(entry_title).strip():
                        path, fragment = _normalize_epub_path(href)
                        if path:
                            entries.append(_TocEntry(path=path, fragment=fragment, title=str(entry_title).strip(), level=level))

        visit(book.toc, 1)
        return entries

    @staticmethod
    def _parse_nav_toc(book: "epub.EpubBook") -> list[_TocEntry]:
        nav_items = [
            item
            for item in book.get_items()
            if isinstance(item, epub.EpubNav)
            or (
                item.get_type() == ebooklib.ITEM_DOCUMENT
                and "nav" in (getattr(item, "properties", None) or [])
            )
        ]
        entries: list[_TocEntry] = []
        for nav_item in nav_items:
            base_dir = posixpath.dirname(_normalize_epub_path(nav_item.get_name())[0])
            soup = BeautifulSoup(_item_bytes(nav_item), "html.parser")
            toc_nav = None
            for nav in soup.find_all("nav"):
                epub_type = str(nav.get("epub:type") or nav.get("type") or "").lower().split()
                role = str(nav.get("role") or "").lower().split()
                if "toc" in epub_type or "doc-toc" in role:
                    toc_nav = nav
                    break
            if toc_nav is None:
                toc_nav = soup.find("nav")
            if toc_nav is None:
                continue

            def walk_list(list_el: Tag, level: int) -> None:
                for li in list_el.find_all("li", recursive=False):
                    link = li.find("a", recursive=False)
                    if link is None:
                        for child in li.children:
                            if isinstance(child, Tag) and child.name in ("ol", "ul"):
                                break
                            if isinstance(child, Tag):
                                candidate = child if child.name == "a" else child.find("a")
                                if candidate is not None:
                                    link = candidate
                                    break
                    if link is not None and link.get("href"):
                        text = link.get_text(" ", strip=True)
                        path, fragment = _normalize_epub_path(link["href"], base_dir=base_dir)
                        if path and text:
                            entries.append(_TocEntry(path=path, fragment=fragment, title=text, level=level))
                    for sub in li.find_all(["ol", "ul"], recursive=False):
                        walk_list(sub, level + 1)

            for top_list in toc_nav.find_all(["ol", "ul"], recursive=False):
                walk_list(top_list, 1)
            if entries:
                break
        return entries

    @staticmethod
    def _parse_ncx_toc(book: "epub.EpubBook") -> list[_TocEntry]:
        ncx_items = [
            item
            for item in book.get_items()
            if isinstance(item, epub.EpubNcx) or getattr(item, "media_type", "") == "application/x-dtbncx+xml"
        ]
        entries: list[_TocEntry] = []
        parser = etree.XMLParser(recover=True)
        for ncx_item in ncx_items:
            base_dir = posixpath.dirname(_normalize_epub_path(ncx_item.get_name())[0])
            try:
                root = etree.fromstring(_item_bytes(ncx_item), parser=parser)
            except Exception:
                continue
            if root is None:
                continue
            nav_map = root.find(".//{*}navMap")
            if nav_map is None:
                continue

            def walk_points(parent, level: int) -> None:
                for np in parent:
                    if etree.QName(np).localname != "navPoint":
                        continue
                    label_el = np.find("./{*}navLabel/{*}text")
                    content_el = np.find("./{*}content")
                    title_text = "".join(label_el.itertext()).strip() if label_el is not None else ""
                    src = content_el.get("src", "") if content_el is not None else ""
                    if title_text and src:
                        path, fragment = _normalize_epub_path(src, base_dir=base_dir)
                        if path:
                            entries.append(_TocEntry(path=path, fragment=fragment, title=title_text, level=level))
                    walk_points(np, level + 1)

            walk_points(nav_map, 1)
            if entries:
                break
        return entries

    @staticmethod
    def _read_epub(file_path: str) -> "epub.EpubBook":
        """epub.read_epub aborts the *entire* parse the moment any manifest
        item's href points at a file that isn't actually a member of the zip
        archive — ebooklib does a bare self.zf.read(name) with no
        try/except in EpubReader._load_manifest, so one dangling reference
        (e.g. a cover thumbnail declared in content.opf but never actually
        packaged) takes down an otherwise-readable book with a raw
        KeyError. Real-world/non-standard EPUBs hit this occasionally, so
        rather than failing the whole book, repair the manifest by
        dropping entries that don't resolve to a real zip member and retry
        once before giving up."""
        try:
            return epub.read_epub(file_path)
        except KeyError:
            repaired_path = EpubParser._repair_missing_manifest_items(file_path)
            if repaired_path is None:
                raise
            try:
                return epub.read_epub(repaired_path)
            finally:
                os.unlink(repaired_path)

    @staticmethod
    def _repair_missing_manifest_items(file_path: str) -> str | None:
        """Rewrites the OPF's <manifest> (and any matching <spine>
        itemrefs) to drop items whose href isn't an actual member of the
        zip archive, writing the result to a new temp .epub whose path is
        returned. Returns None — "give up, nothing to repair" — if the
        zip/OPF can't even be parsed, or if every manifest item did
        resolve (the KeyError that triggered this must have come from
        something else, e.g. a genuinely corrupt zip)."""
        try:
            with zipfile.ZipFile(file_path) as zf:
                names = set(zf.namelist())
                container = etree.fromstring(zf.read("META-INF/container.xml"))
                rootfile = container.find(f".//{{{_CONTAINER_NS}}}rootfile")
                opf_path = rootfile.get("full-path")
                opf_dir = posixpath.dirname(opf_path)
                opf_root = etree.fromstring(zf.read(opf_path))

                manifest = opf_root.find(f"{{{_OPF_NS}}}manifest")
                if manifest is None:
                    return None

                missing_ids = set()
                for item in list(manifest):
                    href = item.get("href")
                    if href is None:
                        continue
                    item_path = posixpath.join(opf_dir, unquote(href))
                    if item_path not in names:
                        missing_ids.add(item.get("id"))
                        manifest.remove(item)

                if not missing_ids:
                    return None

                spine = opf_root.find(f"{{{_OPF_NS}}}spine")
                if spine is not None:
                    for itemref in list(spine):
                        if itemref.get("idref") in missing_ids:
                            spine.remove(itemref)

                logger.warning(
                    "epub %s: dropping %d manifest item(s) missing from the archive: %s",
                    file_path, len(missing_ids), ", ".join(sorted(i for i in missing_ids if i)),
                )

                opf_bytes = etree.tostring(opf_root, xml_declaration=True, encoding="utf-8")

                fd, tmp_path = tempfile.mkstemp(suffix=".epub")
                os.close(fd)
                with zipfile.ZipFile(file_path) as src, zipfile.ZipFile(tmp_path, "w", zipfile.ZIP_DEFLATED) as dst:
                    for zinfo in src.infolist():
                        data = opf_bytes if zinfo.filename == opf_path else src.read(zinfo.filename)
                        dst.writestr(zinfo, data)
                return tmp_path
        except Exception:
            logger.warning("epub %s: manifest repair failed, giving up", file_path, exc_info=True)
            return None

    @classmethod
    def _clean_soup_for_extraction(cls, soup: BeautifulSoup) -> Tag:
        for tag_name in _IGNORED_TAGS:
            for el in soup.find_all(tag_name):
                el.decompose()
        for aside in soup.find_all("aside"):
            if _is_footnote_aside(aside):
                aside.decompose()
        return soup.body or soup

    @classmethod
    def _extract_blocks_segmented(
        cls, root: Tag, el_to_slice: dict[int, int] | None = None
    ) -> tuple[list[str], dict[int, list[str]]]:
        """Walks root in reading order, inserting newlines only between block
        elements (never between inline siblings such as <h1><b>译</b><b>者</b></h1>),
        and routes blocks into the active anchor slice when el_to_slice is provided."""
        preamble_blocks: list[str] = []
        slice_blocks: dict[int, list[str]] = {}
        active_slice: int | None = None
        inline_buf: list[str] = []

        def flush() -> None:
            if not inline_buf:
                return
            text = re.sub(r"\s+", " ", "".join(inline_buf)).strip()
            inline_buf.clear()
            if not text:
                return
            if active_slice is None:
                preamble_blocks.append(text)
            else:
                slice_blocks.setdefault(active_slice, []).append(text)

        def append_verbatim(text: str) -> None:
            cleaned = text.strip("\r\n")
            if not cleaned:
                return
            if active_slice is None:
                preamble_blocks.append(cleaned)
            else:
                slice_blocks.setdefault(active_slice, []).append(cleaned)

        def walk(node) -> None:
            nonlocal active_slice
            if isinstance(node, (Comment, Declaration, ProcessingInstruction)):
                return
            if isinstance(node, NavigableString):
                inline_buf.append(str(node))
                return
            if not isinstance(node, Tag):
                return

            if el_to_slice is not None and id(node) in el_to_slice:
                flush()
                active_slice = el_to_slice[id(node)]

            tag_name = (node.name or "").lower()
            if tag_name == "br":
                flush()
                return
            if tag_name == "pre":
                flush()
                append_verbatim(node.get_text())
                return
            if tag_name in _BLOCK_TAGS:
                flush()
                for child in node.children:
                    walk(child)
                flush()
                return

            for child in node.children:
                walk(child)

        walk(root)
        flush()
        return preamble_blocks, slice_blocks

    @classmethod
    def _extract_text(cls, soup: BeautifulSoup) -> str:
        """Extracts readable text from an HTML/XHTML chapter document:
        - Removes script/style/noscript and footnote/endnote <aside> elements
          while preserving general callout/sidebar <aside> blocks.
        - Joins adjacent inline siblings directly without bogus line breaks.
        - Collapses whitespace inside normal blocks (except <pre>) and separates
          block elements (including mixed text inside <div>/<section>) with \\n."""
        root = cls._clean_soup_for_extraction(soup)
        blocks, _ = cls._extract_blocks_segmented(root)
        return "\n".join(blocks)

    @classmethod
    def _split_document_by_anchors(
        cls, soup: BeautifulSoup, doc_entries: list[_TocEntry]
    ) -> tuple[str, list[tuple[_TocEntry, str]] | None]:
        """Splits a single XHTML document containing multiple #anchor TOC
        entries into contiguous per-anchor text slices in document order."""
        root = cls._clean_soup_for_extraction(soup)

        pos_map: dict[int, int] = {id(root): 0}
        for idx, desc in enumerate(root.descendants, start=1):
            if isinstance(desc, Tag):
                pos_map[id(desc)] = idx

        resolved: list[tuple[int, Tag, _TocEntry]] = []
        seen_el_ids: set[int] = set()
        for entry in doc_entries:
            if not entry.fragment:
                target = root
            else:
                target = root.find(id=entry.fragment) or root.find(attrs={"name": entry.fragment})
                if target is None:
                    continue
            tid = id(target)
            if tid not in pos_map or tid in seen_el_ids:
                continue
            seen_el_ids.add(tid)
            resolved.append((pos_map[tid], target, entry))

        if len(resolved) < 2:
            return "", None

        resolved.sort(key=lambda item: item[0])
        el_to_slice = {id(target): idx for idx, (_, target, _) in enumerate(resolved)}
        preamble_blocks, slice_blocks = cls._extract_blocks_segmented(root, el_to_slice)

        sliced: list[tuple[_TocEntry, str]] = []
        for idx, (_, _, entry) in enumerate(resolved):
            text = "\n".join(slice_blocks.get(idx, []))
            sliced.append((entry, text))
        return "\n".join(preamble_blocks), sliced

    @staticmethod
    def _extract_cover(book: "epub.EpubBook") -> tuple[bytes, str]:
        """Best-effort cover lookup, in the order real-world EPUBs actually
        expose one:
          1. Items ebooklib itself classifies as ITEM_COVER — EPUB3's
             `<item properties="cover-image">` manifest entry.
          2. EPUB2's `<meta name="cover" content="<manifest-id>"/>` pointing
             at an image item (no properties="cover-image" support in EPUB2).
          3. Any image item whose id/filename looks like "cover" — some
             EPUB2 books skip the <meta> declaration too and just name the
             file itself (e.g. "cover.jpg").
        Returns (b"", "") if none of these find anything; the caller
        (ingestion.py) falls back to a title-generated cover in that case."""
        for item in book.get_items_of_type(ebooklib.ITEM_COVER):
            return item.get_content(), item.media_type

        cover_meta = book.get_metadata("OPF", "cover")
        if cover_meta:
            cover_id = cover_meta[0][1].get("content")
            if cover_id:
                item = book.get_item_with_id(cover_id)
                if item is not None:
                    return item.get_content(), item.media_type

        for item in book.get_items_of_type(ebooklib.ITEM_IMAGE):
            name = (item.get_id() + item.get_name()).lower()
            if "cover" in name:
                return item.get_content(), item.media_type

        return b"", ""

    @staticmethod
    def _meta(book: "epub.EpubBook", name: str) -> str:
        values = book.get_metadata("DC", name)
        return values[0][0] if values else ""

    @staticmethod
    def _toc_titles(book: "epub.EpubBook") -> dict[str, str]:
        """Flattens book.toc into {href basename: title} for backward-compatible callers."""
        titles: dict[str, str] = {}
        for entry in EpubParser._parse_ebooklib_toc(book):
            titles.setdefault(_href_key(entry.path), entry.title)
        return titles


if __name__ == "__main__":
    # Standalone test: run from worker/src with
    #   python3 -m nodes.parsers.epub_parser path/to/book.epub
    import argparse

    parser = argparse.ArgumentParser(description="Parse an EPUB file and print a chapter summary.")
    parser.add_argument("file_path")
    args = parser.parse_args()

    doc = EpubParser().process(args.file_path)
    print(f"title={doc.title!r} author={doc.author!r} language={doc.language!r} chapters={len(doc.chapters)}")
    for c in doc.chapters:
        print(f"  [{c.order}] {c.title!r} ({len(c.content)} chars)")
