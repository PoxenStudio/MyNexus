import json
import os
import threading

import numpy as np

from vector_store.base_store import BaseVectorStore

_LOCK = threading.Lock()


class SimpleVectorStore(BaseVectorStore):
    """Brute-force cosine-similarity store, persisted as one JSON file."""

    def __init__(self, path: str) -> None:
        self.file_path = os.path.join(path, "chunks.json")
        os.makedirs(path, exist_ok=True)
        self._cache: list[dict] | None = None
        self._cache_mtime: float = -1.0
        self.corpus_version = 0

    @property
    def node_name(self) -> str:
        return "simple_vector_store"

    def _load(self) -> list[dict]:
        if not os.path.exists(self.file_path):
            self._cache = []
            self._cache_mtime = -1.0
            return []
        mtime = os.path.getmtime(self.file_path)
        if self._cache is not None and mtime == self._cache_mtime:
            return self._cache
        with open(self.file_path, "r", encoding="utf-8") as f:
            records = json.load(f)
        self._cache = records
        self._cache_mtime = mtime
        return records

    def _save(self, records: list[dict]) -> None:
        temp_path = self.file_path + ".tmp"
        with open(temp_path, "w", encoding="utf-8") as f:
            json.dump(records, f, ensure_ascii=False)
            f.flush()
            os.fsync(f.fileno())
        os.replace(temp_path, self.file_path)
        self._cache = records
        self._cache_mtime = os.path.getmtime(self.file_path)
        self.corpus_version += 1

    def upsert(self, chunks: list, vectors: list[list[float]]) -> None:
        with _LOCK:
            records = self._load()
            by_id = {r["id"]: r for r in records}
            for chunk, vector in zip(chunks, vectors):
                by_id[chunk.id] = {
                    "id": chunk.id,
                    "book_id": chunk.book_id,
                    "chapter_id": chunk.chapter_id,
                    "content": chunk.content,
                    "position": chunk.position,
                    "token_count": chunk.token_count,
                    "start_offset": getattr(chunk, "start_offset", 0),
                    "end_offset": getattr(chunk, "end_offset", 0),
                    "vector": vector,
                }
            self._save(list(by_id.values()))

    def delete_by_book(self, book_id: str) -> None:
        with _LOCK:
            records = [r for r in self._load() if r["book_id"] != book_id]
            self._save(records)

    def get_by_ids(self, ids: list[str]) -> list[dict]:
        if not ids:
            return []
        id_set = set(ids)
        with _LOCK:
            return [r for r in self._load() if r["id"] in id_set]

    def all(self, book_ids: list[str] | None = None) -> list[dict]:
        with _LOCK:
            records = list(self._load())
        if book_ids:
            book_set = set(book_ids)
            records = [r for r in records if r["book_id"] in book_set]
        return records

    def export_by_book(self, book_id: str, offset: int, limit: int) -> list[dict]:
        return [r for r in self.all([book_id])[offset : offset + limit] if "vector" in r]

    def import_records(self, book_id: str, records: list[dict]) -> None:
        with _LOCK:
            current = self._load()
            by_id = {r["id"]: r for r in current}
            for record in records:
                by_id[book_id + ":" + record["id"]] = {
                    **record,
                    "id": book_id + ":" + record["id"],
                    "book_id": book_id,
                }
            self._save(list(by_id.values()))

    def commit_import(self, book_id: str, staging_book_id: str, backup_book_id: str) -> None:
        with _LOCK:
            records = self._load()
            updated = [
                {
                    **record,
                    "id": backup_book_id + ":" + record["id"],
                    "book_id": backup_book_id,
                    "transfer_original_id": record["id"],
                }
                if record["book_id"] == book_id
                else record
                for record in records
            ]
            updated = [
                {
                    **record,
                    "id": record["id"].removeprefix(staging_book_id + ":"),
                    "book_id": book_id,
                }
                if record["book_id"] == staging_book_id
                else record
                for record in updated
            ]
            self._save(updated)

    def rollback_import(self, book_id: str, staging_book_id: str, backup_book_id: str) -> None:
        with _LOCK:
            current = self._load()
            backups = [record for record in current if record["book_id"] == backup_book_id]
            records = [record for record in current if record["book_id"] not in (book_id, staging_book_id, backup_book_id)]
            for record in backups:
                restored = {**record}
                restored["id"] = restored.pop(
                    "transfer_original_id",
                    restored["id"].removeprefix(backup_book_id + ":"),
                )
                restored["book_id"] = book_id
                records.append(restored)
            self._save(records)

    def search(self, query_vector: list[float], top_k: int, book_ids: list[str] | None = None) -> list[dict]:
        records = self.all(book_ids)
        if not records or top_k <= 0:
            return []

        q_dim = len(query_vector)
        compatible = [r for r in records if isinstance(r.get("vector"), list) and len(r["vector"]) == q_dim]
        if not compatible:
            return []

        query = np.array(query_vector, dtype=np.float32)
        query_norm = float(np.linalg.norm(query)) or 1.0
        matrix = np.array([r["vector"] for r in compatible], dtype=np.float32)
        norms = np.linalg.norm(matrix, axis=1)
        norms[norms == 0.0] = 1.0
        scores = (matrix @ query) / (norms * query_norm)

        k = min(top_k, len(compatible))
        top_indices = np.argpartition(scores, -k)[-k:]
        top_indices = top_indices[np.argsort(scores[top_indices])[::-1]]
        return [{**compatible[int(idx)], "score": float(scores[int(idx)])} for idx in top_indices]


if __name__ == "__main__":
    # Standalone test: run from worker/src with
    #   python3 -m vector_store.simple_store /tmp/vstest
    import argparse

    from schemas.document import Chunk

    parser = argparse.ArgumentParser(description="Smoke-test the local vector store with fake vectors.")
    parser.add_argument("path")
    args = parser.parse_args()

    store = SimpleVectorStore(args.path)
    chunks = [
        Chunk(id="c1", book_id="b1", chapter_id="ch1", content="hello world", position=0, token_count=2),
        Chunk(id="c2", book_id="b1", chapter_id="ch1", content="goodbye world", position=1, token_count=2),
    ]
    store.upsert(chunks, [[1.0, 0.0], [0.0, 1.0]])
    results = store.search([0.9, 0.1], top_k=2)
    for r in results:
        print(f"score={r['score']:.3f} content={r['content']!r}")
