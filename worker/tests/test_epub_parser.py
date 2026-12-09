import sys
import tempfile
import unittest
from pathlib import Path
from urllib.parse import quote
import zipfile

from ebooklib import epub

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "src"))

from nodes.parsers.epub_parser import EpubParser
from util.chapter_title import clean_chapter_title, is_skippable_chapter_title


def _write_minimal_zip_epub(path: Path, *, opf_content: str, files: dict[str, bytes | str]) -> None:
    container_xml = (
        '<?xml version="1.0" encoding="utf-8"?>'
        '<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">'
        "<rootfiles>"
        '<rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>'
        "</rootfiles>"
        "</container>"
    )
    with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED) as zf:
        zf.writestr("mimetype", "application/epub+zip", compress_type=zipfile.ZIP_STORED)
        zf.writestr("META-INF/container.xml", container_xml)
        zf.writestr("OEBPS/content.opf", opf_content)
        for rel_path, content in files.items():
            data = content.encode("utf-8") if isinstance(content, str) else content
            zf.writestr(f"OEBPS/{rel_path}", data)


class EpubParserTests(unittest.TestCase):
    def setUp(self):
        self.temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp_dir.cleanup)

    def test_url_encoded_chinese_and_space_filenames_match_toc(self):
        path = Path(self.temp_dir.name) / "encoded.epub"
        ch1_name = "Text/第一章 导论.xhtml"
        ch2_name = "Text/chapter two.xhtml"
        ncx = (
            '<?xml version="1.0" encoding="utf-8"?>'
            '<ncx xmlns="http://www.daisy.org/z3986/2005/ncx/" version="2005-1">'
            "<navMap>"
            f'<navPoint id="n1" playOrder="1"><navLabel><text>第一章 导论</text></navLabel>'
            f'<content src="{quote(ch1_name)}"/></navPoint>'
            f'<navPoint id="n2" playOrder="2"><navLabel><text>Chapter Two</text></navLabel>'
            f'<content src="{quote(ch2_name)}"/></navPoint>'
            "</navMap>"
            "</ncx>"
        )
        opf = (
            '<?xml version="1.0" encoding="utf-8"?>'
            '<package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="uid">'
            '<metadata xmlns:dc="http://purl.org/dc/elements/1.1/">'
            "<dc:title>测试书籍</dc:title><dc:creator>作者甲</dc:creator>"
            "</metadata>"
            "<manifest>"
            '<item id="ncx" href="toc.ncx" media-type="application/x-dtbncx+xml"/>'
            f'<item id="c1" href="{quote(ch1_name)}" media-type="application/xhtml+xml"/>'
            f'<item id="c2" href="{quote(ch2_name)}" media-type="application/xhtml+xml"/>'
            "</manifest>"
            '<spine toc="ncx"><itemref idref="c1"/><itemref idref="c2"/></spine>'
            "</package>"
        )
        _write_minimal_zip_epub(
            path,
            opf_content=opf,
            files={
                "toc.ncx": ncx,
                ch1_name: "<html><body><h1>第一章</h1><p>这是第一章正文。</p></body></html>",
                ch2_name: "<html><body><h1>Two</h1><p>Second chapter body.</p></body></html>",
            },
        )

        doc = EpubParser().process(str(path))
        self.assertEqual([c.title for c in doc.chapters], ["第一章 导论", "Chapter Two"])
        self.assertIn("这是第一章正文。", doc.chapters[0].content)
        self.assertIn("Second chapter body.", doc.chapters[1].content)

    def test_same_file_multiple_anchors_split_into_chapters(self):
        path = Path(self.temp_dir.name) / "anchors.epub"
        book = epub.EpubBook()
        book.set_identifier("id-anchors")
        book.set_title("合集")
        book.set_language("zh")

        combined = epub.EpubHtml(title="Combined", file_name="combined.xhtml", lang="zh")
        combined.content = (
            "<html><body>"
            '<h1 id="ch1">第一回</h1><p>第一回内容。</p>'
            '<h1 id="ch2">第二回</h1><p>第二回内容。</p>'
            '<h1 id="ch3">第三回</h1><p>第三回内容。</p>'
            "</body></html>"
        )
        book.add_item(combined)
        book.toc = (
            epub.Link("combined.xhtml#ch1", "第一回 初遇", "c1"),
            epub.Link("combined.xhtml#ch2", "第二回 离别", "c2"),
            epub.Link("combined.xhtml#ch3", "第三回 重逢", "c3"),
        )
        book.add_item(epub.EpubNcx())
        book.add_item(epub.EpubNav())
        book.spine = [combined]
        epub.write_epub(str(path), book)

        doc = EpubParser().process(str(path))
        self.assertEqual([c.title for c in doc.chapters], ["第一回 初遇", "第二回 离别", "第三回 重逢"])
        self.assertIn("第一回内容。", doc.chapters[0].content)
        self.assertNotIn("第二回内容。", doc.chapters[0].content)
        self.assertIn("第二回内容。", doc.chapters[1].content)
        self.assertNotIn("第三回内容。", doc.chapters[1].content)
        self.assertIn("第三回内容。", doc.chapters[2].content)

    def test_continuation_spine_file_appended_to_previous_chapter(self):
        path = Path(self.temp_dir.name) / "continuation.epub"
        book = epub.EpubBook()
        book.set_identifier("id-cont")
        book.set_title("分拆章节书")

        c1_p1 = epub.EpubHtml(title="Ch1", file_name="ch1_1.xhtml")
        c1_p1.content = "<html><body><h1>第一章</h1><p>前半部分。</p></body></html>"
        c1_p2 = epub.EpubHtml(title="Ch1 Cont", file_name="ch1_2.xhtml")
        c1_p2.content = "<html><body><p>后半部分续页。</p></body></html>"
        c2 = epub.EpubHtml(title="Ch2", file_name="ch2.xhtml")
        c2.content = "<html><body><h1>第二章</h1><p>第二章正文。</p></body></html>"

        for item in (c1_p1, c1_p2, c2):
            book.add_item(item)
        book.toc = (
            epub.Link("ch1_1.xhtml", "第一章 起步", "c1"),
            epub.Link("ch2.xhtml", "第二章 进阶", "c2"),
        )
        book.add_item(epub.EpubNcx())
        book.add_item(epub.EpubNav())
        book.spine = [c1_p1, c1_p2, c2]
        epub.write_epub(str(path), book)

        doc = EpubParser().process(str(path))
        self.assertEqual([c.title for c in doc.chapters], ["第一章 起步", "第二章 进阶"])
        self.assertIn("前半部分。", doc.chapters[0].content)
        self.assertIn("后半部分续页。", doc.chapters[0].content)
        self.assertIn("第二章正文。", doc.chapters[1].content)

    def test_partial_toc_rescues_unlisted_heading_chapter_and_skips_frontmatter(self):
        path = Path(self.temp_dir.name) / "partial-toc.epub"
        book = epub.EpubBook()
        book.set_identifier("id-partial")
        book.set_title("社会正义谬误")

        halftitle = epub.EpubHtml(title="Half Title", file_name="half.xhtml")
        halftitle.content = "<html><body><p>社会正义谬误</p></body></html>"
        ch1 = epub.EpubHtml(title="Ch1", file_name="ch1.xhtml")
        ch1.content = "<html><body><h1>第一章</h1><p>第一章正文。</p></body></html>"
        ch2_unlisted = epub.EpubHtml(title="Ch2", file_name="ch2.xhtml")
        ch2_unlisted.content = "<html><body><h1>第二章 漏掉的章节</h1><p>第二章正文。</p></body></html>"
        backmatter = epub.EpubHtml(title="Index", file_name="index.xhtml")
        backmatter.content = "<html><body><h1>索 引</h1><p>A 12</p></body></html>"

        for item in (halftitle, ch1, ch2_unlisted, backmatter):
            book.add_item(item)
        book.toc = (epub.Link("ch1.xhtml", "第一章 开端", "c1"),)
        book.add_item(epub.EpubNcx())
        book.add_item(epub.EpubNav())
        book.spine = [halftitle, ch1, ch2_unlisted, backmatter]
        epub.write_epub(str(path), book)

        doc = EpubParser().process(str(path))
        self.assertEqual([c.title for c in doc.chapters], ["第一章 开端", "第二章 漏掉的章节"])
        self.assertIn("第二章正文。", doc.chapters[1].content)

    def test_nested_toc_preserves_chapter_levels(self):
        path = Path(self.temp_dir.name) / "nested.epub"
        book = epub.EpubBook()
        book.set_identifier("id-nested")
        book.set_title("层级测试")

        part1 = epub.EpubHtml(title="Part 1", file_name="part1.xhtml")
        part1.content = "<html><body><h1>第一篇</h1><p>篇导语。</p></body></html>"
        sec1 = epub.EpubHtml(title="Sec 1", file_name="sec1.xhtml")
        sec1.content = "<html><body><h2>第一节</h2><p>节正文。</p></body></html>"
        book.add_item(part1)
        book.add_item(sec1)
        book.toc = ((epub.Section("第一篇 基础", "part1.xhtml"), [epub.Link("sec1.xhtml", "第一节 概念", "s1")]),)
        book.add_item(epub.EpubNcx())
        book.add_item(epub.EpubNav())
        book.spine = [part1, sec1]
        epub.write_epub(str(path), book)

        doc = EpubParser().process(str(path))
        self.assertEqual([(c.title, c.level) for c in doc.chapters], [("第一篇 基础", 1), ("第一节 概念", 2)])

    def test_epub3_nav_resolved_relative_to_nav_directory(self):
        path = Path(self.temp_dir.name) / "epub3-nav.epub"
        nav_xhtml = (
            '<?xml version="1.0" encoding="utf-8"?>'
            '<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops">'
            "<body>"
            '<nav epub:type="toc"><ol>'
            '<li><a href="c1.xhtml">NAV 第一章</a></li>'
            '<li><a href="c2.xhtml">NAV 第二章</a></li>'
            "</ol></nav>"
            "</body></html>"
        )
        opf = (
            '<?xml version="1.0" encoding="utf-8"?>'
            '<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="uid">'
            '<metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>EPUB3 Book</dc:title></metadata>'
            "<manifest>"
            '<item id="nav" href="Text/nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>'
            '<item id="c1" href="Text/c1.xhtml" media-type="application/xhtml+xml"/>'
            '<item id="c2" href="Text/c2.xhtml" media-type="application/xhtml+xml"/>'
            "</manifest>"
            '<spine><itemref idref="c1"/><itemref idref="c2"/></spine>'
            "</package>"
        )
        _write_minimal_zip_epub(
            path,
            opf_content=opf,
            files={
                "Text/nav.xhtml": nav_xhtml,
                "Text/c1.xhtml": "<html><body><p>Chapter 1 text</p></body></html>",
                "Text/c2.xhtml": "<html><body><p>Chapter 2 text</p></body></html>",
            },
        )

        doc = EpubParser().process(str(path))
        self.assertEqual([c.title for c in doc.chapters], ["NAV 第一章", "NAV 第二章"])

    def test_extract_text_strips_footnotes_keeps_callouts_inline_tags_and_mixed_div_text(self):
        path = Path(self.temp_dir.name) / "extract.epub"
        nav_xhtml = (
            '<?xml version="1.0" encoding="utf-8"?>'
            '<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops">'
            '<body><nav epub:type="toc"><ol><li><a href="ch.xhtml">译者序</a></li></ol></nav></body></html>'
        )
        opf = (
            '<?xml version="1.0" encoding="utf-8"?>'
            '<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="uid">'
            '<metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>排版测试</dc:title></metadata>'
            "<manifest>"
            '<item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>'
            '<item id="ch" href="ch.xhtml" media-type="application/xhtml+xml"/>'
            "</manifest>"
            '<spine><itemref idref="ch"/></spine>'
            "</package>"
        )
        ch_xhtml = (
            "<html><head><style>.x{color:red}</style></head><body>"
            "<!-- secret comment -->"
            "<h1><b>译</b><b>者</b><b>序</b></h1>"
            "<div>直接文本<p>嵌套段落，实质意涵。\n\t<sup><a epub:type='noteref'></a></sup> 在卢梭所展望。</p></div>"
            "<aside epub:type='footnote'><p>Footnote citation to ignore.</p></aside>"
            "<aside class='callout'><p>重要提示：保留此框。</p></aside>"
            "</body></html>"
        )
        _write_minimal_zip_epub(
            path,
            opf_content=opf,
            files={"nav.xhtml": nav_xhtml, "ch.xhtml": ch_xhtml},
        )

        doc = EpubParser().process(str(path))
        content = doc.chapters[0].content
        self.assertIn("译者序", content)
        self.assertIn("直接文本\n嵌套段落，实质意涵。 在卢梭所展望。", content)
        self.assertIn("重要提示：保留此框。", content)
        self.assertNotIn("Footnote citation to ignore.", content)
        self.assertNotIn("color:red", content)
        self.assertNotIn("secret comment", content)

    def test_chapter_title_preserves_spaces_and_skips_boilerplate(self):
        self.assertEqual(clean_chapter_title("  Chapter   3:   The  End  "), "Chapter 3: The End")
        self.assertEqual(clean_chapter_title("第一章   “机会平等”谬误"), "第一章 “机会平等”谬误")
        self.assertTrue(is_skippable_chapter_title(clean_chapter_title("索 引")))
        self.assertTrue(is_skippable_chapter_title(clean_chapter_title("Title Page")))
        self.assertFalse(is_skippable_chapter_title(clean_chapter_title("Chapter 1")))


if __name__ == "__main__":
    unittest.main()
