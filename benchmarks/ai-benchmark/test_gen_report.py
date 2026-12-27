import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import matplotlib

matplotlib.use("Agg")

import gen_report


class EmptySamplesTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)

    def report(self, **datasets):
        argv = ["gen_report.py", "--output-dir", str(self.dir / "report")]
        for name, token_times in datasets.items():
            path = self.dir / f"{name}.jsonl"
            path.write_text("".join(
                json.dumps({"t0": 0, "t_first": t[0] if t else None, "t_tokens": t}) + "\n" for t in token_times
            ))
            argv += ["--dataset", name, str(path)]
        with patch("sys.argv", argv):
            gen_report.main()
        return (self.dir / "report" / "report.md").read_text()

    def test_single_chunk_responses_have_no_per_token_latency(self):
        many = [[1 + i / 10, 2 + i / 5, 3 + i / 2] for i in range(20)]
        self.assertIn("pt_hist.png", self.report(many=many))

        single = [[1 + i / 10] for i in range(20)]
        report = self.report(single=single)
        self.assertIn("per-token: `n/a`", report)
        self.assertIn("ttft_hist.png", report)
        self.assertNotIn("pt_hist.png", report)
        self.assertTrue((self.dir / "report" / "pt_hist.png").exists(), "files of an earlier run must stay")

        report = self.report(many=many, single=single)
        self.assertEqual(report.count("n/a"), 1)
        self.assertIn("pt_hist.png", report)

    def test_no_output_exits_with_a_message(self):
        with self.assertRaisesRegex(SystemExit, "nothing to report"):
            self.report(empty=[[], []])

    def test_two_requests_survive_trimming(self):
        self.assertIn("clean mean TTFT: `1.5000`", self.report(two=[[1, 2], [2, 4]]))
