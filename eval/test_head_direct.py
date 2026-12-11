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
        def mk(arm, inp, q, task="t", status="done"):
            return dict(task=task, repetition=0, arm=arm, cls="small", status=status, head={"input_sum": inp},
                        worker=None, wall_ms=1, quality_passed=q, quality_total=4)
        two = lambda d1, g1, d2, g2: [mk("direct", d1[0], d1[1], "a"), mk("delegate", g1[0], g1[1], "a"),
                                      mk("direct", d2[0], d2[1], "b"), mk("delegate", g2[0], g2[1], "b")]
        d = hd.decision(two((60, 4), (100, 4), (60, 4), (100, 4)))
        self.assertTrue(d["adopt"]); self.assertIn("40%", d["text"]); self.assertEqual(d["n_pairs"], 2)
        self.assertFalse(hd.decision(two((60, 3), (100, 4), (60, 4), (100, 4)))["adopt"])
        one = hd.decision([mk("direct", 60, 4), mk("delegate", 100, 4)])
        self.assertFalse(one["adopt"]); self.assertIn("insufficient data", one["text"])
        # Finding repro 1: disjoint measurements (5, null) and (null, 100) never pair.
        dis = hd.decision(two((5, 4), (None, 4), (None, 4), (100, 4)))
        self.assertFalse(dis["adopt"]); self.assertEqual(dis["n_pairs"], 0); self.assertIsNone(dis["reduction"])
        # Finding repro 2: failed attempts count neither for input nor quality.
        failed = [mk("direct", 60, 0, t, "failed") for t in "ab"] + [mk("delegate", 100, 0, t, "failed") for t in "ab"]
        f = hd.decision(failed)
        self.assertFalse(f["adopt"]); self.assertFalse(f["quality_equal"]); self.assertEqual(f["n_pairs"], 0)
        cf = two((60, 4), (100, 4), (60, 4), (100, 4)); cf[0]["status"] = "cleanup_failed"
        self.assertFalse(hd.decision(cf)["adopt"])

    def test_attempt_env_whitelist(self):
        base = {"ORCH_ROLE": "worker", "ORCH_RUN": "foreign", "ORCH_WORKER": "evalx", "HC_TERMINAL_ID": "host-pane",
                "HERDR_ENV": "1", "HERDR_PANE_ID": "p", "ORCH_MUX": "herdr", "ORCH_AUTO_UPDATE": "1",
                hd.SWITCH_ENV: "5", "HOME": "/h", "PATH": "/bin", "CLAUDE_CONFIG_DIR": "/c"}
        for arm in hd.ARMS:
            env = hd.attempt_env(arm, "/private", base)
            for k in ("ORCH_ROLE", "ORCH_RUN", "ORCH_WORKER", "HC_TERMINAL_ID", "HERDR_ENV", "HERDR_PANE_ID", "ORCH_MUX"):
                self.assertNotIn(k, env)
            self.assertEqual((env["HOME"], env["PATH"], env["CLAUDE_CONFIG_DIR"]), ("/h", "/bin", "/c"))
            for k in ("ORCH_AUTO_UPDATE", "ORCH_AUTO_PRUNE", "ORCH_AUTO_MEASURE"):
                self.assertEqual(env[k], "0")
            self.assertEqual(env["ORCH_HEAD_GUARD"], "1"); self.assertEqual(env["ORCH_HOME"], "/private")
            self.assertEqual(env.get(hd.SWITCH_ENV), "20" if arm == "direct" else None)

    def test_transcript_prefers_config_dir(self):
        with tempfile.TemporaryDirectory() as home, tempfile.TemporaryDirectory() as cfg, \
                tempfile.TemporaryDirectory() as ws:
            d = Path(cfg, "projects", hd.escape_project(Path(ws).resolve())); d.mkdir(parents=True)
            (d / "sid.jsonl").write_text("{}")
            self.assertEqual(hd.transcript_path(ws, "sid", home, cfg), d / "sid.jsonl")
            odd = Path(cfg, "projects", "other-escape"); odd.mkdir()
            (odd / "sid2.jsonl").write_text("{}")
            self.assertEqual(hd.transcript_path(ws, "sid2", home, cfg), odd / "sid2.jsonl")

    def test_worker_usage_partial_is_null(self):
        with tempfile.TemporaryDirectory() as home:
            def task(name, body):
                t = Path(home, "runs", "r1", "tasks", name); t.mkdir(parents=True)
                (t / "task.json").write_text(json.dumps(body))
            task("t1", {"usage": {"input_tokens": 17}})
            w = hd.worker_usage(home)
            self.assertEqual(w["input"], 17); self.assertIsNone(w["output"]); self.assertIsNone(w["cached_input"])
            self.assertEqual(w["workers_missing_usage"], {"input": 0, "output": 1, "cached_input": 1})
            task("t2", {"usage": {"note": "x"}})
            w = hd.worker_usage(home)
            self.assertIsNone(w["input"]); self.assertEqual(w["workers_missing_usage"]["input"], 1)
            self.assertEqual(w["tasks"], 2)

    def test_cleanup_runs_after_collection_timeout_and_failure_is_recorded(self):
        rows = hd.plan(1, 1, 1)[:1]
        calls = []

        def fake(cmd, **kw):
            calls.append(cmd)
            if cmd[0] == "claude":
                home = Path(kw["env"]["ORCH_HOME"]); (home / "runs" / "r1").mkdir(parents=True)
                ws = Path(kw["cwd"]); d = Path(kw["env"]["HOME"], ".claude", "projects", hd.escape_project(ws.resolve()))
                d.mkdir(parents=True); (d / "sid.jsonl").write_text("{}")
                return subprocess.CompletedProcess(cmd, 0, json.dumps({"type": "result", "session_id": "sid"}), "")
            if cmd[1] == "__measure-head":
                raise subprocess.TimeoutExpired(cmd, 120)
            return subprocess.CompletedProcess(cmd, 1, "", "close failed")
        with tempfile.TemporaryDirectory() as tmp, patch.dict("os.environ", {"HOME": tmp}):
            hd.run_all(Path(tmp, "out"), rows, runner=fake)
            r = json.loads(Path(tmp, "out", "attempt-0000", "result.json").read_text())
            self.assertIn(["orch", "run", "end", "--run", "r1"], calls)
            self.assertEqual(r["status"], "cleanup_failed")
            self.assertEqual(r["cleanup"][0]["exit_code"], 1)
            self.assertEqual(r["measure"]["error_type"], "TimeoutExpired")
            self.assertTrue(Path(tmp, "out", "attempt-0000", "cleanup.json").exists())

    def test_interrupt_leaves_attempt_for_resume(self):
        rows = hd.plan(1, 1, 1)
        real, calls, fired = hd.run_attempt, [], []

        def interrupting(attempt, row, *a):
            calls.append(row["arm"])
            if not fired:
                fired.append(1)
                raise KeyboardInterrupt
            return dict(**row, status="done")
        with tempfile.TemporaryDirectory() as tmp, patch.object(hd, "run_attempt", interrupting):
            with self.assertRaises(KeyboardInterrupt):
                hd.run_all(tmp, rows)
            self.assertFalse(Path(tmp, "attempt-0000", "result.json").exists())
            self.assertTrue(Path(tmp, "attempt-0000", "intent.json").exists())
            calls.clear()
            hd.run_all(tmp, rows)
            self.assertEqual(len(calls), 2)
            self.assertEqual(len(list(Path(tmp).glob("attempt-0000.stale-*"))), 1)
        self.assertIs(hd.run_attempt, real)

    def _fake_orch(self, tmp, honors_switch=True):
        b = Path(tmp, "bin", "orch"); b.parent.mkdir()
        cond = f'[ -n "${hd.SWITCH_ENV}" ]' if honors_switch else "false"
        b.write_text("#!/bin/sh\ncat >/dev/null\nif " + cond + "; then exit 0; fi\n"
                     "echo '{\"hookSpecificOutput\":{\"permissionDecision\":\"deny\"}}'\n")
        b.chmod(0o755)
        return b

    def _settings(self, home, binary):
        s = Path(home, ".claude", "settings.json"); s.parent.mkdir(parents=True)
        s.write_text(json.dumps({"hooks": {"PreToolUse": [{"matcher": "Edit", "hooks": [
            {"type": "command", "command": f"'{binary}' hook claude"}]}]}}))

    def test_preflight(self):
        with tempfile.TemporaryDirectory() as tmp:
            b = self._fake_orch(tmp)
            base = {"HOME": tmp, "PATH": "/usr/bin:/bin"}
            with self.assertRaises(hd.PreflightError):  # no settings
                hd.preflight(str(b), base)
            self._settings(tmp, b)
            m = hd.preflight(str(b), base)
            self.assertTrue(m["switch_off"]["denied"]); self.assertFalse(m["switch_on"]["denied"])
            self.assertEqual(m["orch"], str(b))
            with self.assertRaises(hd.PreflightError):  # settings point to another binary
                hd.preflight("/usr/bin/true", base)
        with tempfile.TemporaryDirectory() as tmp:
            b = self._fake_orch(tmp, honors_switch=False)
            self._settings(tmp, b)
            with self.assertRaisesRegex(hd.PreflightError, "allow"):
                hd.preflight(str(b), {"HOME": tmp, "PATH": "/usr/bin:/bin"})

    def test_dry_run_never_calls_models(self):
        with tempfile.TemporaryDirectory() as tmp, patch("subprocess.run", side_effect=AssertionError("model")), \
                contextlib.redirect_stdout(io.StringIO()) as out:
            self.assertEqual(hd.main(["run", "--dry-run", "--root", tmp]), 0)
        self.assertIn("24 attempts", out.getvalue())
        self.assertIn("claude-fable-5-2", out.getvalue())


if __name__ == "__main__":
    unittest.main()
