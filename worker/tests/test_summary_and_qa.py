import sys
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "src"))

from config import WorkerConfig
from nodes.llm.base_llm import LLMUsage, _UsageIterator
from pipelines.summary import SummaryPipeline, _salvage_keywords
from tools.list_chapters import ListChaptersTool
from tools.read_chapter import ReadChapterTool
from util import lang_detect


class SummaryAndQATests(unittest.TestCase):
    def test_salvage_keywords_stops_at_closing_bracket(self):
        raw = '{"summary": "简介", "keywords": ["曹操", "小沛", "遗漏'
        self.assertEqual(_salvage_keywords(raw), ["曹操", "小沛"])

        raw_with_refs = '{"summary": "简介", "keywords": ["曹操", "小沛"], "references": ["资治通鉴", "三国志'
        self.assertEqual(_salvage_keywords(raw_with_refs), ["曹操", "小沛"])

    def test_summary_resume_sets_full_coverage_and_preserves_skipped_refs(self):
        cfg = WorkerConfig(llm_provider="ollama")
        llm = MagicMock()
        llm.process.side_effect = [
            _UsageIterator(
                iter(['{"summary": "第二章摘要", "definitions": [], "keywords": ["刘备"], "references": ["汉书"]}']),
                LLMUsage(prompt_tokens=10, completion_tokens=5, total_tokens=15, provider="ollama", model="m"),
            ),
            _UsageIterator(
                iter(["全书总览"]),
                LLMUsage(prompt_tokens=10, completion_tokens=5, total_tokens=15, provider="ollama", model="m"),
            ),
            _UsageIterator(
                iter(["阅读指南内容"]),
                LLMUsage(prompt_tokens=10, completion_tokens=5, total_tokens=15, provider="ollama", model="m"),
            ),
        ]
        core_api = MagicMock()
        embedder = MagicMock()
        embedder.process.return_value = [[0.1, 0.2]] * 3
        vector_store = MagicMock()

        chapters = [
            SimpleNamespace(id="c1", title="第一章", content="正文一", summary="第一章已有摘要", keywords=[], references=["史记"]),
            SimpleNamespace(id="c2", title="第二章", content="正文二", summary="", keywords=[], references=[]),
        ]
        pipeline = SummaryPipeline(cfg, llm=llm, embedder=embedder, vector_store=vector_store, core_api=core_api)
        pipeline.run("task-1", "book-1", chapters, force_restart=False, language="zho")

        core_api.report_book_summary.assert_called_once()
        kwargs = core_api.report_book_summary.call_args.kwargs
        self.assertIn("史记", kwargs["reference_index"])
        self.assertIn("汉书", kwargs["reference_index"])
        self.assertEqual(kwargs["reading_guide"], "阅读指南内容")
        # 章节摘要与全书摘要合并为一次批量向量化调用。
        embedder.process.assert_called_once()
        self.assertEqual(len(embedder.process.call_args.args[0]), 3)

    def test_list_chapters_filters_by_book_ids(self):
        core_api = MagicMock()
        core_api.get_book_info.return_value = [
            {"book_id": "b1", "title": "甲书", "author": "A", "chapters": [{"chapter_id": "c1", "title": "一", "sort_order": 0}]},
            {"book_id": "b2", "title": "乙书", "author": "B", "chapters": [{"chapter_id": "c2", "title": "一", "sort_order": 0}]},
        ]
        out = ListChaptersTool(core_api).run("书", book_ids=["b2"])
        self.assertEqual([b["book_id"] for b in out["books"]], ["b2"])

    def test_read_chapter_clamps_max_chars(self):
        core_api = MagicMock()
        core_api.get_chapter_content.return_value = {
            "chapter_id": "c1", "title": "Ch1", "sort_order": 0, "content": "a" * 25000,
        }
        out = ReadChapterTool(core_api).run("b1", "c1", max_chars=999999)
        self.assertEqual(len(out["content"]), 20000)
        self.assertTrue(out["truncated"])

    def test_lang_detect_simplified_shared_chars_not_misclassified_as_traditional(self):
        with patch.object(lang_detect, "_get_opencc", side_effect=RuntimeError("no opencc")):
            self.assertEqual(lang_detect.detect_title_language("上下五千年"), "zho")
            self.assertEqual(lang_detect.detect_title_language("文化哲学简史"), "zho")
            self.assertEqual(lang_detect.detect_title_language("繁體中文書名"), "zha")


if __name__ == "__main__":
    unittest.main()
