import sys
import tempfile
import unittest
from pathlib import Path

import pymupdf

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "src"))

from nodes.parsers.pdf_parser import PdfParser
from nodes.parsers.txt_parser import TxtParser
from nodes.splitters.token_splitter import TokenSplitter
from schemas.document import ParsedChapter


class ParsersAndSplitterTests(unittest.TestCase):
    def test_txt_parser_gb18030_and_chinese_heading_without_space(self):
        content = (
            "第一章开端\n这里是第一章正文，讲述了最初的背景故事。\n\n"
            + ("第一回这是一段非常非常长而且明确超过了六十个字符长度上限所以绝不应该被误判成章节标题的普通中文叙述正文句子" * 2)
            + "\n第二章 发展\n这里是第二章的正文内容。\n"
        )
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "book.txt"
            path.write_bytes(content.encode("gb18030"))
            doc = TxtParser().process(str(path))

        self.assertEqual([c.title for c in doc.chapters], ["第一章开端", "第二章 发展"])
        self.assertIn("超过了六十个字符", doc.chapters[0].content)

    def test_pdf_parser_splits_by_toc_and_skips_backmatter(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "toc-book.pdf"
            pdf = pymupdf.open()
            for idx, text in enumerate(("Front Cover", "Chapter One Body", "Chapter Two Body", "Bibliography Refs"), 1):
                page = pdf.new_page(width=600, height=800)
                page.insert_text((72, 120), f"Page {idx}: {text}")
            pdf.set_toc([
                [1, "第一章 引言", 2],
                [1, "第二章 主体", 3],
                [1, "参考书目", 4],
            ])
            pdf.save(path)
            pdf.close()

            doc = PdfParser(skip_backmatter_chapters=True).process(str(path))
            titles = [c.title for c in doc.chapters]
            self.assertEqual(titles, ["toc-book", "第一章 引言", "第二章 主体"])

            doc_all = PdfParser(skip_backmatter_chapters=False).process(str(path))
            self.assertEqual([c.title for c in doc_all.chapters], ["toc-book", "第一章 引言", "第二章 主体", "参考书目"])

    def test_token_splitter_prefers_sentence_boundary_with_exact_offsets(self):
        text = "第一句话比较完整。\n\n第二句话在这里结束！紧接着是第三句话用于测试分块边界与偏移量计算是否正确。"
        chapter = ParsedChapter(title="Ch1", level=1, order=0, content=text, id="ch-1")
        splitter = TokenSplitter(chunk_size=18, chunk_overlap=4)
        chunks = splitter.process("book-1", [chapter])

        self.assertGreaterEqual(len(chunks), 2)
        self.assertEqual(chunks[0].content, "第一句话比较完整。")
        for c in chunks:
            self.assertEqual(text[c.start_offset : c.end_offset], c.content)


if __name__ == "__main__":
    unittest.main()
