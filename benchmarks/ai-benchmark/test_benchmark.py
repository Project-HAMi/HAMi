import json
import unittest
from unittest.mock import patch

import benchmark


class StreamTimingTest(unittest.TestCase):
    def send(self, *chunks):
        def stream():
            for timestamp, chunk in enumerate(chunks, 1):
                clock.return_value = timestamp
                yield b"data: " + json.dumps(chunk).encode() + b"\n"
            yield b"data: [DONE]\n"

        with (
            patch.object(benchmark, "now", return_value=0) as clock,
            patch("urllib.request.urlopen", return_value=stream()),
        ):
            return benchmark.send_request("http://localhost", "model", "prompt", True, 60)

    def test_only_output_chunks_contribute_timestamps(self):
        usage = {"completion_tokens": 2}
        result = self.send(
            {"choices": [{"delta": {"role": "assistant", "content": ""}}]},
            {"choices": [{"delta": {"content": "Hello"}}]},
            {"choices": [{"delta": {"content": " "}}]},
            {"choices": [{"delta": {}, "finish_reason": "stop"}]},
            {"choices": [], "usage": usage},
        )
        self.assertEqual(result["t_first"], 2)
        self.assertEqual(result["t_tokens"], [2, 3])
        self.assertEqual(result["usage"], usage)

    def test_reasoning_before_content(self):
        for field in ("reasoning", "reasoning_content"):
            with self.subTest(field=field):
                result = self.send(
                    {"choices": [{"delta": {field: "Thinking"}}]},
                    {"choices": [{"delta": {"content": "Hello"}, "finish_reason": "stop"}]},
                )
                self.assertEqual(result["t_first"], 1)
                self.assertEqual(result["t_tokens"], [1, 2])

    def test_no_output(self):
        result = self.send(
            {"choices": [{"delta": {"role": "assistant"}}]},
            {"choices": [{"delta": {}, "finish_reason": "stop"}]},
        )
        self.assertIsNone(result["t_first"])
        self.assertEqual(result["t_tokens"], [])

    def test_request_asks_for_usage(self):
        with patch("urllib.request.urlopen", return_value=iter([])) as urlopen:
            benchmark.send_request("http://localhost", "model", "prompt", True, 60)
        body = json.loads(urlopen.call_args.args[0].data)
        self.assertEqual(body["stream_options"], {"include_usage": True})
