import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import MagicMock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "src"))

from config import WorkerConfig
from pipelines.retrieval import RetrievalPipeline
from schemas.document import Chunk
from tools.semantic_search import SemanticSearchTool
from vector_store.simple_store import SimpleVectorStore


class RetrievalAndRRFTests(unittest.TestCase):
    def test_simple_store_cache_cosine_and_corpus_version(self):
        with tempfile.TemporaryDirectory() as tmp:
            store = SimpleVectorStore(tmp)
            v0 = store.corpus_version
            store.upsert(
                [
                    Chunk(id="c1", book_id="b1", chapter_id="ch1", content="alpha text", position=0, token_count=2),
                    Chunk(id="c2", book_id="b1", chapter_id="ch1", content="beta text", position=1, token_count=2),
                ],
                [[1.0, 0.0], [0.0, 1.0]],
            )
            self.assertGreater(store.corpus_version, v0)
            hits = store.search([0.9, 0.1], top_k=1)
            self.assertEqual(len(hits), 1)
            self.assertEqual(hits[0]["id"], "c1")
            self.assertGreater(hits[0]["score"], 0.9)

            # 维数不一致时不崩溃，安全过滤掉。
            self.assertEqual(store.search([1.0, 0.0, 0.0], top_k=5), [])

    def test_semantic_search_rrf_does_not_drop_hits_with_weighted_threshold(self):
        cfg = WorkerConfig(retrieval_fusion="rrf")
        fake_retrieval = SimpleNamespace(fusion="rrf", search=MagicMock(return_value=[
            {
                "id": "c1", "book_id": "b1", "chapter_id": "ch1",
                "content": "匹配片段内容", "score": 0.016, "start_offset": 0, "end_offset": 6,
            }
        ]))
        tool = SemanticSearchTool(fake_retrieval)
        out = tool.run("查询词", mode="hybrid", top_k=5)
        self.assertEqual(out["returned"], 1)
        fake_retrieval.search.assert_called_once_with("查询词", book_ids=None, top_k=5, score_threshold=0.0, mode="hybrid")

    def test_bm25_cache_invalidates_on_corpus_version_change(self):
        with tempfile.TemporaryDirectory() as tmp:
            store = SimpleVectorStore(tmp)
            store.upsert(
                [
                    Chunk(id="c1", book_id="b1", chapter_id="ch1", content="曹操攻打小沛", position=0, token_count=5),
                    Chunk(id="c2", book_id="b1", chapter_id="ch1", content="关羽镇守荆州", position=1, token_count=5),
                    Chunk(id="c3", book_id="b1", chapter_id="ch1", content="诸葛亮七擒孟获", position=2, token_count=5),
                ],
                [[1.0, 0.0], [0.0, 1.0], [0.5, 0.5]],
            )
            cfg = WorkerConfig(storage_database="sqlite")
            embedder = MagicMock()
            embedder.process.side_effect = RuntimeError("no embedder")
            pipeline = RetrievalPipeline(cfg, embedder=embedder, vector_store=store, core_api=MagicMock())

            orig_all = store.all
            call_count = 0

            def counted_all(book_ids=None):
                nonlocal call_count
                call_count += 1
                return orig_all(book_ids)

            store.all = counted_all
            r1 = pipeline.search("小沛", book_ids=["b1"], mode="bm25")
            r2 = pipeline.search("小沛", book_ids=["b1"], mode="bm25")
            self.assertEqual(r1[0]["id"], "c1")
            self.assertGreater(r1[0]["keyword_score"], 0.0)
            self.assertEqual(r2[0]["id"], "c1")
            self.assertEqual(call_count, 1)

            store.upsert(
                [Chunk(id="c4", book_id="b1", chapter_id="ch1", content="刘备驻军徐州", position=3, token_count=5)],
                [[0.0, 1.0]],
            )
            r3 = pipeline.search("徐州", book_ids=["b1"], mode="bm25")
            self.assertEqual(r3[0]["id"], "c4")
            self.assertEqual(call_count, 2)

    def test_postgres_gin_uses_get_by_ids_without_full_scan(self):
        cfg = WorkerConfig(storage_database="postgres")
        embedder = MagicMock()
        embedder.process.return_value = [[1.0, 0.0]]

        store = MagicMock()
        store.all.side_effect = AssertionError("all() should not be called in postgres GIN mode")
        store.search.return_value = [
            {"id": "c1", "book_id": "b1", "chapter_id": "ch1", "content": "vec hit",
             "position": 0, "token_count": 2, "start_offset": 0, "end_offset": 7, "score": 0.9},
        ]
        store.get_by_ids.return_value = [
            {"id": "c2", "book_id": "b1", "chapter_id": "ch1", "content": "kw hit",
             "position": 1, "token_count": 2, "start_offset": 8, "end_offset": 14},
        ]
        core_api = MagicMock()
        core_api.keyword_search.return_value = [
            {"chunk_id": "c2", "score": 0.8},
        ]

        pipeline = RetrievalPipeline(cfg, embedder=embedder, vector_store=store, core_api=core_api)
        hits = pipeline.search("test", book_ids=["b1"], top_k=5, mode="hybrid")
        self.assertEqual({h["id"] for h in hits}, {"c1", "c2"})
        store.get_by_ids.assert_called_once_with(["c2"])


if __name__ == "__main__":
    unittest.main()
