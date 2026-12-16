import io
import json
import os
import sys
import unittest
import urllib.error
import urllib.request
from email.message import Message
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "src"))

from nodes.llm.ollama_llm import OllamaLLM
from nodes.llm.openai_llm import OpenAILLM
from util import http as http_util


class _FakeStreamResponse:
    def __init__(self, lines: list[bytes]) -> None:
        self._lines = lines

    def __enter__(self):
        return self

    def __exit__(self, *_args):
        return False

    def __iter__(self):
        return iter(self._lines)


class LLMAndHttpTests(unittest.TestCase):
    def test_ollama_stream_returns_usage_iterator(self):
        lines = [
            json.dumps({"message": {"content": "你好"}, "done": False}).encode("utf-8") + b"\n",
            json.dumps({
                "message": {"content": "世界"},
                "done": True,
                "prompt_eval_count": 11,
                "eval_count": 7,
                "done_reason": "stop",
            }).encode("utf-8") + b"\n",
        ]
        llm = OllamaLLM("http://localhost:11434", "qwen2.5")
        with patch("nodes.llm.ollama_llm.call_provider", return_value=_FakeStreamResponse(lines)):
            stream = llm.process([{"role": "user", "content": "hi"}], call_site="test")
            text = "".join(stream)

        self.assertEqual(text, "你好世界")
        self.assertEqual(stream.usage.prompt_tokens, 11)
        self.assertEqual(stream.usage.completion_tokens, 7)
        self.assertEqual(stream.usage.total_tokens, 18)
        self.assertEqual(stream.usage.finish_reason, "stop")

    def test_openai_thinking_is_opt_in_and_usage_with_choices_is_not_dropped(self):
        captured_bodies: list[dict] = []
        sse_lines = [
            b"data: " + json.dumps({
                "choices": [{"delta": {"content": "答案"}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
            }).encode("utf-8") + b"\n",
            b"data: [DONE]\n",
        ]

        def fake_call_provider(req, **_kwargs):
            captured_bodies.append(json.loads(req.data.decode("utf-8")))
            return _FakeStreamResponse(sse_lines)

        llm = OpenAILLM("sk-test", "https://api.example.com/v1", "gpt-4o-mini")
        with patch.dict(os.environ, {}, clear=False):
            os.environ.pop("MYNEXUS_LLM_DISABLE_THINKING", None)
            with patch("nodes.llm.openai_llm.call_provider", side_effect=fake_call_provider):
                stream = llm.process([{"role": "user", "content": "q"}])
                text = "".join(stream)

        self.assertEqual(text, "答案")
        self.assertEqual(stream.usage.total_tokens, 8)
        self.assertNotIn("thinking", captured_bodies[0])

        with patch.dict(os.environ, {"MYNEXUS_LLM_DISABLE_THINKING": "1"}):
            with patch("nodes.llm.openai_llm.call_provider", side_effect=fake_call_provider):
                "".join(llm.process([{"role": "user", "content": "q"}]))
        self.assertEqual(captured_bodies[1].get("thinking"), {"type": "disabled"})

    def test_call_provider_retries_on_timeout_reset_and_retry_after(self):
        req = urllib.request.Request("https://api.example.com/v1/chat/completions", method="POST")
        headers = Message()
        headers["Retry-After"] = "1.5"
        err_429 = urllib.error.HTTPError(req.full_url, 429, "Too Many Requests", headers, io.BytesIO(b"rate"))

        attempts = [TimeoutError("read timed out"), ConnectionResetError("reset"), err_429, _FakeStreamResponse([])]
        sleep_calls: list[float] = []

        def fake_urlopen(_req, timeout=30):
            nxt = attempts.pop(0)
            if isinstance(nxt, BaseException):
                raise nxt
            return nxt

        with patch.object(http_util, "urlopen", side_effect=fake_urlopen):
            with patch.object(http_util.time, "sleep", side_effect=sleep_calls.append):
                resp = http_util.call_provider(req, timeout=10, service="llm", provider="openai", model="m")

        self.assertIsNotNone(resp)
        self.assertEqual(len(sleep_calls), 3)
        self.assertEqual(sleep_calls[2], 1.5)


if __name__ == "__main__":
    unittest.main()
