import logging
import re
import threading

import jieba
from rank_bm25 import BM25Okapi

from config import WorkerConfig, load_config
from grpc_client import CoreApiClient
from nodes.factory import get_embedder, get_vector_store

# jieba lazily builds its dictionary trie (~1s for the bundled dict) on first
# use — initialize() forces that to happen at import time instead, so the
# cost lands on worker startup rather than stalling the first real search
# request. setLogLevel silences jieba's own "Building prefix dict..."/
# "Loading model cost ..." INFO-level logging on that first use.
jieba.setLogLevel(logging.WARNING)

logger = logging.getLogger(__name__)
jieba.initialize()

# Drops jieba's punctuation/whitespace tokens (kept only if they contain at
# least one word character — CJK ideographs count as \w under Python's
# default Unicode-aware re), which are pure noise for BM25 term matching.
_WORD_RE = re.compile(r"\w")
_BM25_CACHE_MAX = 16


def _tokenize(text: str) -> list[str]:
    return [tok for tok in jieba.lcut(text.lower()) if _WORD_RE.search(tok)]


class RetrievalPipeline:
    """Hybrid search: vector cosine similarity + BM25/GIN keyword score, fused
    by weighted sum. Degrades gracefully to keyword-only if the embedder call
    fails (e.g. no API key configured) so search stays usable offline.

    Keyword scoring has two implementations depending on the configured
    storage backend (see .claude/memory/mynexus_keyword_search_gin.md):
    - postgres: calls Core API's GIN-indexed KeywordSearch RPC (Core API owns
      the query; Worker never touches Postgres directly) — see grpc_client.py.
    - sqlite (small-scale/trial deployments only): the original in-process
      BM25-over-full-corpus pass, unchanged.
    """

    RRF_K = 60

    def __init__(
        self,
        config: WorkerConfig | None = None,
        embedder=None,
        vector_store=None,
        core_api: CoreApiClient | None = None,
    ) -> None:
        self.config = config or load_config()
        self.embedder = embedder if embedder is not None else get_embedder(self.config)
        self.vector_store = vector_store if vector_store is not None else get_vector_store(self.config)
        self.core_api = core_api if core_api is not None else CoreApiClient(self.config)
        self.fusion = self.config.retrieval_fusion
        self.vector_weight = self.config.retrieval_vector_weight
        self.keyword_weight = self.config.retrieval_keyword_weight
        self._bm25_lock = threading.Lock()
        self._bm25_cache: dict[tuple, tuple[BM25Okapi | None, list[dict]]] = {}

    def _get_bm25_index(
        self, book_ids: list[str] | None, include_summaries: bool
    ) -> tuple[BM25Okapi | None, list[dict]]:
        version = getattr(self.vector_store, "corpus_version", 0)
        key = (tuple(sorted(book_ids or ())), bool(include_summaries), version)
        with self._bm25_lock:
            cached = self._bm25_cache.get(key)
            if cached is not None:
                return cached

        records = self.vector_store.all(book_ids)
        if not include_summaries:
            records = [r for r in records if not r["id"].endswith(":summary")]
        index = BM25Okapi([_tokenize(r["content"]) for r in records]) if records else None

        with self._bm25_lock:
            if len(self._bm25_cache) >= _BM25_CACHE_MAX:
                self._bm25_cache.pop(next(iter(self._bm25_cache)))
            self._bm25_cache[key] = (index, records)
        return index, records

    def search(
        self,
        query: str,
        book_ids: list[str] | None = None,
        top_k: int = 10,
        score_threshold: float = 0.0,
        mode: str = "hybrid",
        fusion: str | None = None,
        include_summaries: bool = False,
    ) -> list[dict]:
        n_results = max(top_k * 5, 50)
        records_by_id: dict[str, dict] = {}
        vector_scores: dict[str, float] = {}
        keyword_scores: dict[str, float] = {}

        if mode in ("hybrid", "vector"):
            vector_scores, vec_records = self._vector_search_with_records(query, book_ids, n_results)
            for r in vec_records:
                records_by_id[r["id"]] = r

        if mode == "vector":
            records = [
                r for r in records_by_id.values()
                if include_summaries or not r["id"].endswith(":summary")
            ]
            return self._score_and_rank(
                records, vector_scores, keyword_scores, top_k, score_threshold, fusion
            )

        if self.config.storage_database == "postgres" and mode in ("hybrid", "bm25"):
            gin_scores = self._keyword_scores_gin(query, book_ids, top_k)
            if gin_scores is not None:
                keyword_scores = gin_scores
                missing_ids = [cid for cid in keyword_scores if cid not in records_by_id]
                if missing_ids:
                    for r in self.vector_store.get_by_ids(missing_ids):
                        records_by_id[r["id"]] = r
                records = [
                    r for r in records_by_id.values()
                    if include_summaries or not r["id"].endswith(":summary")
                ]
                return self._score_and_rank(
                    records, vector_scores, keyword_scores, top_k, score_threshold, fusion
                )

        bm25_index, records = self._get_bm25_index(book_ids, include_summaries)
        if not records:
            return []
        if bm25_index is not None:
            keyword_scores = self._score_bm25(query, bm25_index, records)
        return self._score_and_rank(
            records, vector_scores, keyword_scores, top_k, score_threshold, fusion
        )

    def search_by_chapter_route(
        self,
        query: str,
        book_ids: list[str] | None = None,
        chapter_top_n: int = 8,
        top_k: int = 10,
        mode: str = "hybrid",
    ) -> tuple[list[dict], list[dict]]:
        """Two-stage retrieval for cross-chapter questions (timelines, plot
        threads, character arcs): first aggregate chunk scores per chapter to
        pick candidate chapters, then return top chunks within them."""
        records = self.vector_store.all(book_ids)
        chunk_records = [r for r in records if not r["id"].endswith(":summary")]
        if not chunk_records:
            return [], []

        vector_limit = min(len(records), max(top_k * 20, 500))
        all_hits = self._fuse(
            query, chunk_records, book_ids, top_k=len(chunk_records), mode=mode, vector_limit=vector_limit
        )
        by_chapter: dict[str, list[float]] = {}
        for hit in all_hits:
            if hit["score"] <= 0:
                continue
            by_chapter.setdefault(hit["chapter_id"], []).append(hit["score"])
        ranked = sorted(
            ((sum(scores[:3]), cid) for cid, scores in by_chapter.items()), reverse=True
        )[:chapter_top_n]
        if not ranked:
            return [], []

        summary_by_chapter = {
            r["chapter_id"]: r["content"]
            for r in records
            if r["id"].endswith(":summary") and r["chapter_id"]
        }
        book_by_chapter = {r["chapter_id"]: r["book_id"] for r in chunk_records}
        routed = [
            {"chapter_id": cid, "book_id": book_by_chapter[cid],
             "score": score, "summary": summary_by_chapter.get(cid, "")}
            for score, cid in ranked
        ]
        chapter_ids = {cid for _, cid in ranked}
        # 直接复用首次融合结果按章过滤，避免对同一查询重复向量化与打分。
        chunks = [h for h in all_hits if h["chapter_id"] in chapter_ids][:top_k]
        return chunks, routed

    def _fuse(
        self,
        query: str,
        records: list[dict],
        book_ids: list[str] | None,
        top_k: int,
        score_threshold: float = 0.0,
        mode: str = "hybrid",
        fusion: str | None = None,
        vector_limit: int | None = None,
    ) -> list[dict]:
        """Scores and ranks one record subset with vector+keyword fusion."""
        if not records:
            return []

        vector_scores: dict[str, float] = {}
        keyword_scores: dict[str, float] = {}
        if mode in ("hybrid", "vector"):
            vector_scores = self._vector_scores(query, book_ids, vector_limit or max(top_k * 5, 50))
        if mode in ("hybrid", "bm25"):
            keyword_scores = self._keyword_scores(query, records, book_ids, top_k)

        return self._score_and_rank(records, vector_scores, keyword_scores, top_k, score_threshold, fusion)

    def _score_and_rank(
        self,
        records: list[dict],
        vector_scores: dict[str, float],
        keyword_scores: dict[str, float],
        top_k: int,
        score_threshold: float = 0.0,
        fusion: str | None = None,
    ) -> list[dict]:
        if not records:
            return []

        active_weights = {
            "vector": self.vector_weight if vector_scores else 0.0,
            "keyword": self.keyword_weight if keyword_scores else 0.0,
        }
        weight_sum = sum(active_weights.values())
        if weight_sum == 0:
            return []

        if (fusion or self.fusion) == "rrf":
            fused_scores = self._fuse_rrf(vector_scores, keyword_scores, active_weights)
        else:
            fused_scores = {
                r["id"]: (active_weights["vector"] * vector_scores.get(r["id"], 0.0)
                          + active_weights["keyword"] * keyword_scores.get(r["id"], 0.0)) / weight_sum
                for r in records
            }

        fused = []
        for r in records:
            v = vector_scores.get(r["id"], 0.0)
            k = keyword_scores.get(r["id"], 0.0)
            score = fused_scores.get(r["id"], 0.0)
            if score >= score_threshold:
                fused.append({**r, "score": score, "vector_score": v, "keyword_score": k})

        fused.sort(key=lambda x: x["score"], reverse=True)
        return fused[:top_k]

    def _fuse_rrf(
        self,
        vector_scores: dict[str, float],
        keyword_scores: dict[str, float],
        weights: dict[str, float],
    ) -> dict[str, float]:
        def ranks(scores: dict[str, float]) -> list[str]:
            return [cid for cid, _ in sorted(scores.items(), key=lambda kv: kv[1], reverse=True)]

        fused: dict[str, float] = {}
        for key, scores in (("vector", vector_scores), ("keyword", keyword_scores)):
            if not scores:
                continue
            w = weights[key] / (weights["vector"] + weights["keyword"])
            for rank, cid in enumerate(ranks(scores), start=1):
                fused[cid] = fused.get(cid, 0.0) + w / (self.RRF_K + rank)
        return fused

    def _vector_search_with_records(
        self, query: str, book_ids: list[str] | None, limit: int
    ) -> tuple[dict[str, float], list[dict]]:
        try:
            query_vector = self.embedder.process([query])[0]
        except Exception as exc:  # noqa: BLE001 - embedding provider may be unreachable/unconfigured
            logger.warning("embedder call failed, degrading to keyword-only retrieval: %s", exc)
            return {}, []
        results = self.vector_store.search(query_vector, top_k=limit, book_ids=book_ids)
        return {r["id"]: r["score"] for r in results}, results

    def _vector_scores(self, query: str, book_ids: list[str] | None, limit: int) -> dict[str, float]:
        scores, _ = self._vector_search_with_records(query, book_ids, limit)
        return scores

    def _keyword_scores(
        self, query: str, records: list[dict], book_ids: list[str] | None, top_k: int
    ) -> dict[str, float]:
        if self.config.storage_database == "postgres":
            scores = self._keyword_scores_gin(query, book_ids, top_k)
            if scores is not None:
                return scores
        return self._keyword_scores_bm25(query, records)

    def _keyword_scores_gin(self, query: str, book_ids: list[str] | None, top_k: int) -> dict[str, float] | None:
        results = self.core_api.keyword_search(query, book_ids, max(top_k * 4, 50))
        if results is None:
            return None
        if not results:
            return {}
        max_score = max(r["score"] for r in results)
        if max_score <= 0:
            return {}
        return {r["chunk_id"]: r["score"] / max_score for r in results}

    @staticmethod
    def _score_bm25(query: str, bm25: BM25Okapi, records: list[dict]) -> dict[str, float]:
        raw_scores = bm25.get_scores(_tokenize(query))
        max_score = max(raw_scores) if len(raw_scores) else 0.0
        if max_score <= 0:
            return {}
        return {records[i]["id"]: raw_scores[i] / max_score for i in range(len(records))}

    @staticmethod
    def _keyword_scores_bm25(query: str, records: list[dict]) -> dict[str, float]:
        tokenized_corpus = [_tokenize(r["content"]) for r in records]
        bm25 = BM25Okapi(tokenized_corpus)
        return RetrievalPipeline._score_bm25(query, bm25, records)


if __name__ == "__main__":
    # Standalone test: run from worker/src with
    #   python3 -m pipelines.retrieval "search query" --path /tmp/vstest
    import argparse

    parser = argparse.ArgumentParser(description="Run hybrid search against the local vector store.")
    parser.add_argument("query")
    parser.add_argument("--path", default="./data/vectorstore")
    parser.add_argument("--top-k", type=int, default=5)
    args = parser.parse_args()

    cfg = load_config()
    cfg.vector_store_path = args.path
    for r in RetrievalPipeline(cfg).search(args.query, top_k=args.top_k):
        print(f"score={r['score']:.3f} (v={r['vector_score']:.3f} k={r['keyword_score']:.3f}) {r['content'][:60]!r}")
