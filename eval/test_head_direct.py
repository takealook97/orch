import contextlib
import io
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import head_direct as hd


class HeadDirect(unittest.TestCase):
    def test_schedule_size_and_counterbalance(self):
        rows = hd.plan()
        self.assertEqual(len(rows), 24)
        self.assertEqual(rows, hd.plan())
        pairs = [rows[i:i + 2] for i in range(0, len(rows), 2)]
        for p in pairs:
            self.assertEqual({r["arm"] for r in p}, set(hd.ARMS))
            self.assertEqual(p[0]["task"], p[1]["task"])
        for t in hd.TASKS:
            firsts = [p[0]["arm"] for p in pairs if p[0]["task"] == t["id"]]
            self.assertEqual(sorted(firsts), ["delegate", "direct"])
        self.assertEqual(sum(t["cls"] == "small" for t in hd.TASKS), 4)

    def test_hidden_fails_unfixed_passes_reference(self):
        for t in hd.TASKS:
            for fixed in (False, True):
                with tempfile.TemporaryDirectory() as tmp:
                    hd.make_workspace(Path(tmp, "ws"), t, fixed)
                    passed, total = hd.run_hidden(t, Path(tmp, "ws"), Path(tmp, "hidden"))
                    self.assertFalse(Path(tmp, "ws", "test_hidden.py").exists())
                    if fixed:
                        self.assertEqual(passed, total, t["id"])
                    else:
                        self.assertLess(passed, total, t["id"])
            if t["cls"] == "small":
                lines = len(t["old"].splitlines()) + len(t["new"].splitlines())
                self.assertLessEqual(lines, 10)

    def test_transcript_escape(self):
        self.assertEqual(hd.escape_project("/Users/a/x.y/ws"), "-Users-a-x-y-ws")
        with tempfile.TemporaryDirectory() as home, tempfile.TemporaryDirectory() as ws:
            p = hd.transcript_path(ws, "sid", home)
            self.assertEqual(p.parent.name, hd.escape_project(Path(ws).resolve()))
            self.assertEqual(p.name, "sid.jsonl")

    def test_measure_row_and_worker_usage(self):
        with tempfile.TemporaryDirectory() as home:
            m = Path(home, "measurements"); m.mkdir()
            rows = [dict(session="other", input_sum=1), dict(session="s", input_sum=5, output_sum=2, requests=3),
                    dict(session="s", input_sum=9, output_sum=4, requests=4)]
            (m / "head_sessions.jsonl").write_text("\n".join(json.dumps(r) for r in rows) + "\nnot json\n")
            self.assertEqual(hd.read_head_row(home, "s")["input_sum"], 9)
            self.assertIsNone(hd.read_head_row(home, "missing"))
            self.assertIsNone(hd.worker_usage(home))
            t = Path(home, "runs", "r1", "tasks", "t1"); t.mkdir(parents=True)
            (t / "task.json").write_text(json.dumps({"usage": {"input_tokens": 7, "output_tokens": 3}}))
            self.assertEqual(hd.worker_usage(home)["input"], 7)
        self.assertEqual(hd.attempt_env("direct", "/h", {})[hd.SWITCH_ENV], "20")
        self.assertNotIn(hd.SWITCH_ENV, hd.attempt_env("delegate", "/h", {hd.SWITCH_ENV: "20"}))

    def test_resume_skips_completed_and_missing_stays_null(self):
        rows = hd.plan(1, 1, 1)
        calls = []

        def fake(cmd, **kw):
            calls.append(cmd)
            out = json.dumps({"type": "result", "session_id": "sid"}) if cmd[0] == "claude" else ""
            return subprocess.CompletedProcess(cmd, 0, out, "")
        with tempfile.TemporaryDirectory() as tmp:
            hd.run_all(tmp, rows, runner=fake)
            self.assertEqual(sum(c[0] == "claude" for c in calls), 2)
            hd.run_all(tmp, rows, runner=fake)
            self.assertEqual(sum(c[0] == "claude" for c in calls), 2)
            r = json.loads(Path(tmp, "attempt-0000", "result.json").read_text())
            self.assertIsNone(r["head"]["input_sum"])
            self.assertIsNone(r["worker"])
            self.assertTrue(Path(tmp, "attempt-0000", "intent.json").exists())
            hd.experiment.persist(Path(tmp, "schedule.json"), dict(rows=rows))
            self.assertIn("insufficient", hd.render(tmp))

    def test_decision_rule(self):
        mk = lambda arm, inp, q: dict(task="t", repetition=0, arm=arm, cls="small", head={"input_sum": inp},
                                      worker=None, wall_ms=1, quality_passed=q, quality_total=4)
        d = hd.decision([mk("direct", 60, 4), mk("delegate", 100, 4)])
        self.assertTrue(d["adopt"]); self.assertIn("40%", d["text"])
        self.assertFalse(hd.decision([mk("direct", 60, 3), mk("delegate", 100, 4)])["adopt"])

    def test_dry_run_never_calls_models(self):
        with tempfile.TemporaryDirectory() as tmp, patch("subprocess.run", side_effect=AssertionError("model")), \
                contextlib.redirect_stdout(io.StringIO()) as out:
            self.assertEqual(hd.main(["run", "--dry-run", "--root", tmp]), 0)
        self.assertIn("24 attempts", out.getvalue())
        self.assertIn("claude-fable-5-2", out.getvalue())


if __name__ == "__main__":
    unittest.main()
