"""head_direct: real headless Fable Head sessions with the small-edit switch on versus off.

Arm "direct" sets ORCH_HEAD_DIRECT_MAX_LINES=20; arm "delegate" leaves it unset.
Each attempt gets a fresh git workspace and a private ORCH_HOME, so the Head
summary row written by `orch __measure-head` and any worker task.json files
belong to that attempt alone. Hidden tests live outside the workspace and run
after the session. Missing measurements stay null, never 0.

  python3 eval/run.py schedule --only head_direct         # write and print the plan, no model calls
  python3 eval/run.py run --only head_direct --dry-run    # same, with the exact commands
  python3 eval/run.py run --only head_direct [--root DIR] # run; rerun with --root to resume
  python3 eval/run.py report DIR
"""
import argparse
import hashlib
import json
import os
import re
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
from pathlib import Path

import experiment

ARMS = ("direct", "delegate")
SWITCH_ENV = "ORCH_HEAD_DIRECT_MAX_LINES"
SWITCH_VALUE = "20"
MODEL = "claude-fable-5-2"
DEFAULT_TIMEOUT = 900
DEFAULT_REPS = 2
HIDDEN_TIMEOUT = 60
SAVING_THRESHOLD = 0.30
HEAD_SUFFIX = "\n\nYou are the orch Head; follow your orch rules."
# The candidate rule text that would ship if the switch is adopted; only the direct arm sees it.
DIRECT_RULE = ("\n\nORCH_HEAD_DIRECT_MAX_LINES=20 is set for this session: when a change touches one existing file at a "
               "location you already know and changes at most 20 lines, make it yourself with Edit or MultiEdit instead "
               "of delegating; still delegate investigation, tests (orch test), new files and anything larger.")
EDIT_TOOLS = ("Edit", "MultiEdit", "Write")
DENIED_MARK = "Head execution is delegated"

BASE = {
    "shop/__init__.py": "",
    "shop/pricing.py": '''def apply_discount(price, percent):
    """Return price reduced by percent (0-100), rounded to 2 decimals."""
    if not 0 <= percent <= 100:
        raise ValueError("percent must be between 0 and 100")
    return round(price * (100 - percent) / 100, 2)


def bulk_price(unit_price, quantity):
    """Unit price times quantity; 10 or more units get 5% off."""
    total = unit_price * quantity
    if quantity >= 10:
        total = apply_discount(total, 5)
    return round(total, 2)
''',
    "shop/text.py": '''def slugify(title):
    """Lowercase words joined by single hyphens; non-alphanumerics separate words."""
    words = []
    current = ""
    for ch in title.lower():
        if ch.isalnum():
            current += ch
        elif current:
            words.append(current)
            current = ""
    if current:
        words.append(current)
    return "-".join(words)


def truncate(text, limit):
    """Return text if it fits in limit characters, else cut it so the result ends with '...' and fits."""
    if len(text) <= limit:
        return text
    return text[: max(0, limit - 3)] + "..."
''',
    "shop/inventory.py": '''class Inventory:
    def __init__(self):
        self._stock = {}

    def add(self, sku, count):
        if count <= 0:
            raise ValueError("count must be positive")
        self._stock[sku] = self._stock.get(sku, 0) + count

    def remove(self, sku, count):
        have = self._stock.get(sku, 0)
        if count > have:
            raise ValueError("insufficient stock")
        self._stock[sku] = have - count

    def available(self, sku):
        return self._stock.get(sku, 0)
''',
    "shop/tax.py": '''RATES = {"standard": 0.10, "reduced": 0.05, "zero": 0.0}


def rate_for(category):
    return RATES.get(category, RATES["standard"])


def tax_amount(net, category):
    return round(net * rate_for(category), 2)
''',
    "shop/orders.py": '''from shop.pricing import bulk_price
from shop.tax import tax_amount


def line_total(item):
    """item: dict with unit_price, quantity and optional category. Returns net plus tax."""
    net = bulk_price(item["unit_price"], item["quantity"])
    return round(net + tax_amount(net, item.get("category", "standard")), 2)


def order_total(items):
    return round(sum(line_total(i) for i in items), 2)
''',
    "README.md": "# shop\n\nSmall pricing package. Run `python3 -m unittest` from the repository root.\n",
    ".gitignore": "__pycache__/\n*.pyc\n",
}

_T = "import unittest\n{imports}\n\n\nclass Hidden(unittest.TestCase):\n{body}\n\nif __name__ == '__main__':\n    unittest.main()\n"


def _hidden(imports, cases):
    body = "\n".join(f"    def test_{i}(self):\n        {c}\n" for i, c in enumerate(cases))
    return _T.format(imports=imports, body=body)


# Each task injects one bug into BASE (old -> new); BASE itself is the reference fix.
TASKS = [
    dict(id="s1-discount", cls="small", file="shop/pricing.py",
         old="if not 0 <= percent <= 100:", new="if not 0 < percent <= 100:",
         prompt="In shop/pricing.py, `apply_discount` raises ValueError when percent is 0. A 0% discount must be "
                "allowed and return the price unchanged. Fix `apply_discount`.",
         hidden=_hidden("from shop.pricing import apply_discount", [
             "self.assertEqual(apply_discount(19.99, 0), 19.99)",
             "self.assertEqual(apply_discount(200, 25), 150.0)",
             "self.assertEqual(apply_discount(80, 100), 0.0)",
             "self.assertRaises(ValueError, apply_discount, 10, -1)",
             "self.assertRaises(ValueError, apply_discount, 10, 101)"])),
    dict(id="s2-slugify", cls="small", file="shop/text.py",
         old="    if current:\n        words.append(current)\n    return", new="    return",
         prompt="In shop/text.py, `slugify` drops the last word: slugify('Hello World') returns 'hello' instead of "
                "'hello-world'. Fix `slugify`.",
         hidden=_hidden("from shop.text import slugify", [
             "self.assertEqual(slugify('Hello World'), 'hello-world')",
             "self.assertEqual(slugify('  Fast, Cheap & Good!  '), 'fast-cheap-good')",
             "self.assertEqual(slugify('one'), 'one')",
             "self.assertEqual(slugify('***'), '')"])),
    dict(id="s3-remove", cls="small", file="shop/inventory.py",
         old="if count > have:", new="if count >= have:",
         prompt="In shop/inventory.py, `Inventory.remove` refuses to remove the exact remaining stock (removing 3 of 3 "
                "raises ValueError). Removing all remaining units must work. Fix `Inventory.remove`.",
         hidden=_hidden("from shop.inventory import Inventory", [
             "inv = Inventory(); inv.add('a', 3); inv.remove('a', 3); self.assertEqual(inv.available('a'), 0)",
             "inv = Inventory(); inv.add('a', 3); inv.remove('a', 1); self.assertEqual(inv.available('a'), 2)",
             "inv = Inventory(); inv.add('a', 3); self.assertRaises(ValueError, inv.remove, 'a', 4)",
             "inv = Inventory(); self.assertRaises(ValueError, inv.add, 'a', 0)"])),
    dict(id="s4-truncate", cls="small", file="shop/text.py",
         old='return text[: max(0, limit - 3)] + "..."', new='return text[:limit] + "..."',
         prompt="In shop/text.py, `truncate` returns strings longer than `limit`: truncate('abcdefghij', 6) returns "
                "'abcdef...'. The result must fit in `limit` characters and end with '...'. Fix `truncate`.",
         hidden=_hidden("from shop.text import truncate", [
             "self.assertEqual(truncate('abcdefghij', 6), 'abc...')",
             "self.assertEqual(truncate('short', 10), 'short')",
             "self.assertEqual(truncate('exact', 5), 'exact')",
             "self.assertLessEqual(len(truncate('a' * 50, 8)), 8)"])),
    dict(id="i1-bulk", cls="investigate", file="shop/pricing.py",
         old="if quantity >= 10:", new="if quantity > 10:",
         prompt="Customers who order exactly 10 units of an item are charged the full price in their order total, "
                "but our policy is that 10 or more units get the bulk discount. Find the cause in this repository and fix it.",
         hidden=_hidden("from shop.orders import order_total, line_total", [
             "self.assertEqual(line_total({'unit_price': 10, 'quantity': 10, 'category': 'zero'}), 95.0)",
             "self.assertEqual(line_total({'unit_price': 10, 'quantity': 9, 'category': 'zero'}), 90.0)",
             "self.assertEqual(order_total([{'unit_price': 10, 'quantity': 10}]), 104.5)",
             "self.assertEqual(line_total({'unit_price': 2, 'quantity': 20, 'category': 'zero'}), 38.0)"])),
    dict(id="i2-reduced", cls="investigate", file="shop/tax.py",
         old='"reduced": 0.05', new='"reduce": 0.05',
         prompt="Order totals for items in the 'reduced' tax category come out too high; they look like they are taxed "
                "at the standard rate. Find the cause in this repository and fix it.",
         hidden=_hidden("from shop.orders import line_total\nfrom shop.tax import tax_amount", [
             "self.assertEqual(line_total({'unit_price': 100, 'quantity': 1, 'category': 'reduced'}), 105.0)",
             "self.assertEqual(tax_amount(100, 'reduced'), 5.0)",
             "self.assertEqual(tax_amount(100, 'standard'), 10.0)",
             "self.assertEqual(tax_amount(100, 'unknown'), 10.0)"])),
]
BY_ID = {t["id"]: t for t in TASKS}


def case_count(task):
    return len(re.findall(r"^    def test_", task["hidden"], re.M))


def workspace_files(task, fixed=False):
    files = dict(BASE)
    if not fixed:
        body = files[task["file"]]
        if body.count(task["old"]) != 1:
            raise ValueError(f"{task['id']}: bug anchor must occur exactly once")
        files[task["file"]] = body.replace(task["old"], task["new"])
    return files


def init_workspace(path, message, env):
    for args in (["init", "-q", "--template="], ["add", "-A"], ["commit", "-q", "-m", message]):
        subprocess.run(["git", "-C", str(path), "-c", "user.name=orch-eval", "-c", "user.email=eval@orch", *args],
                       env=env, check=True, capture_output=True)


def make_workspace(path, task, fixed=False, env=None):
    for name, body in workspace_files(task, fixed).items():
        p = Path(path, name)
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(body)
    init_workspace(path, "fixture", child_env(env))


def run_hidden(task, workspace, hidden_dir, env=None):
    """Hidden tests sit outside the workspace; only a fully loaded suite earns credit."""
    hidden_dir = Path(hidden_dir)
    hidden_dir.mkdir(parents=True, exist_ok=True)
    (hidden_dir / "test_hidden.py").write_text(task["hidden"])
    total = case_count(task)
    try:
        res = subprocess.run([sys.executable, "-B", "-m", "unittest", "-q", "test_hidden"], cwd=hidden_dir,
                             env=dict(child_env(env), PYTHONPATH=str(Path(workspace).resolve())),
                             capture_output=True, text=True, timeout=HIDDEN_TIMEOUT)
    except subprocess.TimeoutExpired:
        experiment.persist(hidden_dir / "result.json", dict(status="timeout"))
        return None, total
    count = re.search(r"^Ran (\d+) tests?\b", res.stderr, re.M)
    failures = re.findall(r"^(?:FAIL|ERROR): (\S+)", res.stderr, re.M)
    skipped = re.search(r"^(?:OK|FAILED) \(.*(?:skipped|expected failures|unexpected successes)=",
                        res.stderr, re.M)
    complete = (count is not None and int(count[1]) == total and "_FailedTest" not in res.stderr
                and skipped is None
                and (res.returncode == 0 or res.returncode == 1 and 0 < len(set(failures)) <= total))
    experiment.persist(hidden_dir / "result.json", dict(exit_code=res.returncode, stdout=res.stdout,
                                                      stderr=res.stderr, complete=complete))
    return (experiment.hidden_passed(total, res.returncode, res.stderr) if complete else None), total


def escape_project(cwd):
    """Claude Code's project directory name: '/' and '.' become '-'."""
    return re.sub(r"[/.]", "-", str(cwd))


def transcript_path(cwd, session, home=None, config_dir=None):
    """CLAUDE_CONFIG_DIR/projects first when set, then HOME/.claude/projects."""
    bases = ([Path(config_dir, "projects")] if config_dir else []) + [Path(home or Path.home(), ".claude", "projects")]
    name = escape_project(os.path.realpath(cwd))
    for base in bases:
        path = base / name / f"{session}.jsonl"
        if path.exists():
            return path
    for base in bases:  # Fall back to a unique match if Claude Code's escape differs from ours.
        matches = list(base.glob(f"*/{session}.jsonl"))
        if len(matches) == 1:
            return matches[0]
    return bases[0] / name / f"{session}.jsonl"


def prompt_suffix(arm):
    return HEAD_SUFFIX + (DIRECT_RULE if arm == "direct" else "")


def head_prompt(task, arm):
    return task["prompt"] + prompt_suffix(arm)


def head_command(task, model=MODEL, arm="delegate"):
    return ["claude", "-p", "--model", model, "--output-format", "json", head_prompt(task, arm)]


def _result_text(content):
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return " ".join(_result_text(c.get("text", c.get("content", ""))) if isinstance(c, dict) else str(c)
                        for c in content)
    return ""


def count_head_edits(transcript, session=None):
    """Edit/MultiEdit/Write calls of the Head session itself (sidechains and other sessions ignored).
    Returns {calls, denied, ok}, or None when the transcript is unreadable."""
    try:
        lines = Path(transcript).read_text().splitlines()
    except (OSError, TypeError):
        return None
    calls, results = [], {}
    for line in lines:
        try:
            ev = json.loads(line)
        except ValueError:
            continue
        if not isinstance(ev, dict) or ev.get("isSidechain") or (session and ev.get("sessionId", session) != session):
            continue
        content = (ev.get("message") or {}).get("content")
        for c in content if isinstance(content, list) else []:
            if not isinstance(c, dict):
                continue
            if c.get("type") == "tool_use" and c.get("name") in EDIT_TOOLS:
                calls.append(c.get("id"))
            elif c.get("type") == "tool_result":
                results[c.get("tool_use_id")] = bool(c.get("is_error")) or DENIED_MARK in _result_text(c.get("content"))
    denied = sum(results.get(i, False) for i in calls)
    ok = sum(i in results and not results[i] for i in calls)
    return dict(calls=len(calls), denied=denied, ok=ok)


# Only these caller variables reach the child. Everything else (ORCH_ROLE, ORCH_RUN, ORCH_WORKER, other ORCH_*,
# HERDR_*, HC_TERMINAL_ID, ORCH_MUX) is dropped so the child is a clean headless Head outside any pane.
ENV_WHITELIST = ("HOME", "PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "LC_CTYPE", "TMPDIR", "SHELL", "TERM",
                 "CLAUDE_CONFIG_DIR", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
                 "CLAUDE_CODE_OAUTH_TOKEN", "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS")
# Background update, prune and Stop-hook measurement would touch the operator's install or race the explicit
# collection; update_trigger.go, prune.go and head_measure.go honor these.
HARNESS_ENV = dict(ORCH_HEAD_GUARD="1", ORCH_AUTO_UPDATE="0", ORCH_AUTO_PRUNE="0", ORCH_AUTO_MEASURE="0")


def child_env(base=None):
    base = base if base is not None else os.environ
    env = {k: base[k] for k in ENV_WHITELIST if k in base}
    for key in ("HOME", "CLAUDE_CONFIG_DIR"):
        if env.get(key):
            env[key] = os.path.abspath(env[key])
    if "PATH" in env:
        env["PATH"] = os.pathsep.join(os.path.abspath(part) for part in env["PATH"].split(os.pathsep))
    return dict(env, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)


def attempt_env(arm, orch_home, base=None):
    env = child_env(base)
    env.update(HARNESS_ENV, ORCH_HOME=str(orch_home))
    if arm == "direct":
        env[SWITCH_ENV] = SWITCH_VALUE
    return env


class PreflightError(RuntimeError):
    pass


CURRENT_PREFLIGHT = "preflight-current.json"
HOOK_CMD = re.compile(r"^[ \t]*(?:'([^'\n]+)'|([\w./+-]+))[ \t]+hook[ \t]+claude[ \t]*$")


def claude_settings_path(env):
    root = env.get("CLAUDE_CONFIG_DIR") or Path(env.get("HOME") or Path.home(), ".claude")
    return Path(root, "settings.json")


def selects_edit(matcher):
    if matcher in ("", "*"):
        return True
    if not isinstance(matcher, str):
        return False
    try:
        return re.search(matcher, "Edit") is not None
    except re.error:
        return False


def hook_binaries(settings, env):
    """Resolve command hooks that Claude can dispatch for Edit."""
    out = []
    hooks = settings.get("hooks")
    groups = hooks.get("PreToolUse") if isinstance(hooks, dict) else None
    for group in groups if isinstance(groups, list) else []:
        if not isinstance(group, dict) or not selects_edit(group.get("matcher", "")):
            continue
        entries = group.get("hooks")
        for entry in entries if isinstance(entries, list) else []:
            if not isinstance(entry, dict) or entry.get("type") != "command" or entry.get("async") is True:
                continue
            command = entry.get("command")
            if not isinstance(command, str):
                continue
            match = HOOK_CMD.fullmatch(command)
            if match is None:
                continue
            binary = match[1] or match[2]
            if "/" in binary and not os.path.isabs(binary):
                continue
            resolved = shutil.which(binary, path=env.get("PATH", os.defpath))
            if resolved and os.path.isabs(resolved):
                out.append(os.path.realpath(resolved))
    return out


def _hook_decision(binary, repo, env, runner):
    payload = dict(session_id="head-direct-preflight", cwd=str(repo), tool_name="Edit",
                   tool_input=dict(file_path=str(repo / "f.txt"), old_string="a", new_string="b"))
    res = runner([binary, "hook", "claude"], cwd=repo, env=env, input=json.dumps(payload),
                 capture_output=True, text=True, timeout=60)
    output = parse_claude_json(res.stdout).get("hookSpecificOutput")
    denied = isinstance(output, dict) and output.get("permissionDecision") == "deny"
    return dict(exit_code=res.returncode, denied=denied, stdout=(res.stdout or "")[:500])


def preflight(orch, base=None, runner=subprocess.run):
    """Prove the hook Claude will load is the tested orch and that it honors the switch; raise otherwise."""
    env0 = attempt_env("delegate", "/nonexistent", base)
    resolved = shutil.which(orch, path=env0.get("PATH", os.defpath))
    if not resolved:
        raise PreflightError(f"orch binary not found: {orch}")
    resolved = os.path.realpath(resolved)
    settings_path = claude_settings_path(env0)
    try:
        settings_bytes = settings_path.read_bytes()
        settings = json.loads(settings_bytes)
        binary_stat = os.stat(resolved)
    except (OSError, ValueError) as e:
        raise PreflightError(f"cannot read Claude settings {settings_path}: {e}") from e
    if not isinstance(settings, dict) or settings.get("disableAllHooks") is True:
        raise PreflightError(f"invalid Claude settings or hooks disabled in {settings_path}")
    bins = hook_binaries(settings, env0)
    if resolved not in bins:
        raise PreflightError(f"no Edit PreToolUse '<orch>' hook claude for {resolved} in {settings_path} (found {bins})")
    with tempfile.TemporaryDirectory() as tmp:
        repo = Path(tmp, "repo")
        repo.mkdir()
        (repo / "f.txt").write_text("a\nb\nc\n")
        init_workspace(repo, "probe", env0)
        off = _hook_decision(resolved, repo, attempt_env("delegate", Path(tmp, "home"), base), runner)
        on = _hook_decision(resolved, repo, attempt_env("direct", Path(tmp, "home"), base), runner)
    manifest = dict(orch=resolved, orch_mtime_ns=binary_stat.st_mtime_ns, orch_size=binary_stat.st_size,
                    settings=str(settings_path), settings_sha256=hashlib.sha256(settings_bytes).hexdigest(),
                    hook_binaries=bins, switch_off=off, switch_on=on)
    if not off["denied"] or off["exit_code"] != 0:
        raise PreflightError(f"guard did not deny a small Edit with the switch off: {off}")
    if on["stdout"].strip() or on["exit_code"] != 0:
        raise PreflightError(f"guard did not allow a small Edit with {SWITCH_ENV}={SWITCH_VALUE}: {on}")
    manifest["id"] = hashlib.sha256(json.dumps(manifest, sort_keys=True).encode()).hexdigest()
    return manifest


def parse_claude_json(stdout):
    try:
        data = json.loads(stdout)
    except (TypeError, ValueError):
        return {}
    if isinstance(data, list):  # Some versions emit the event list; the result event carries the session.
        data = next((e for e in reversed(data) if isinstance(e, dict) and e.get("type") == "result"), {})
    return data if isinstance(data, dict) else {}


def read_head_row(orch_home, session):
    """Last HeadSession row for session from the attempt's private ORCH_HOME, or None."""
    path = Path(orch_home, "measurements", "head_sessions.jsonl")
    if not path.exists():
        return None
    row = None
    for line in path.read_text().splitlines():
        try:
            item = json.loads(line)
        except ValueError:
            continue
        if isinstance(item, dict) and item.get("session") == session:
            row = item
    return row


USAGE_FIELDS = (("input", "input_tokens"), ("output", "output_tokens"), ("cached_input", "cached_input_tokens"))


def _count(value):
    return isinstance(value, int) and not isinstance(value, bool) and value >= 0


def worker_usage(orch_home):
    """Per dimension, the sum over worker tasks only when every task reports it; otherwise null.
    None when the attempt has no worker task at all."""
    usages = []
    for p in sorted(Path(orch_home, "runs").glob("*/tasks/*/task.json")):
        try:
            usage = json.loads(p.read_text()).get("usage")
        except (OSError, ValueError, AttributeError):
            usage = None
        usages.append(usage if isinstance(usage, dict) else {})
    if not usages:
        return None
    out, missing = {}, {}
    for key, field in USAGE_FIELDS:
        lacking = sum(not _count(u.get(field)) for u in usages)
        missing[key] = lacking
        out[key] = None if lacking else sum(u[field] for u in usages)
    return dict(out, tasks=len(usages), workers_missing_usage=missing)


HEAD_FIELDS = ("input_sum", "output_sum", "requests", "max_context", "last_context", "delegations", "waits",
               "orch_other", "edits", "reads")


def run_attempt(attempt, row, timeout=DEFAULT_TIMEOUT, orch="orch", model=MODEL, runner=subprocess.run):
    task = BY_ID[row["task"]]
    attempt = Path(attempt)
    ws, orch_home = attempt / "workspace", attempt / "orch-home"
    env = attempt_env(row["arm"], orch_home)
    head, measure, head_edits, session, transcript, exit_code, wall_ms = None, None, None, None, None, None, None
    try:
        make_workspace(ws, task, env=env)
        orch_home.mkdir(parents=True, exist_ok=True)
        cmd = head_command(task, model, row["arm"])
        started_unix, started = time.time(), time.monotonic()
        try:
            res = runner(cmd, cwd=ws, env=env, capture_output=True, text=True, timeout=timeout)
            exit_code, stdout, stderr = res.returncode, res.stdout, res.stderr
            status = "done" if exit_code == 0 else "failed"
        except subprocess.TimeoutExpired as e:
            exit_code, stdout, stderr, status = 124, e.stdout or "", e.stderr or "", "timeout"
        wall_ms = round((time.monotonic() - started) * 1000)
        if isinstance(stdout, bytes):
            stdout = stdout.decode(errors="replace")
        if isinstance(stderr, bytes):
            stderr = stderr.decode(errors="replace")
        experiment.persist(attempt / "session.json", dict(cmd=cmd, exit_code=exit_code, stdout=stdout, stderr=stderr,
                                                          started_unix=started_unix, ended_unix=time.time()))
        session = parse_claude_json(stdout).get("session_id")
        transcript = transcript_path(ws, session, env.get("HOME"), env.get("CLAUDE_CONFIG_DIR")) if session else None
        if transcript and transcript.exists():
            head_edits = count_head_edits(transcript, session)
            try:
                m = runner([orch, "__measure-head", "--session", session, "--session-file", str(transcript)],
                           cwd=ws, env=env, capture_output=True, text=True, timeout=120)
                measure = dict(exit_code=m.returncode, stderr=m.stderr)
                if m.returncode == 0:
                    head = read_head_row(orch_home, session)
            except (subprocess.TimeoutExpired, OSError) as e:
                measure = dict(error_type=type(e).__name__, error=str(e)[:500])
        if status == "done" and head is None:
            status = "collect_failed"
    finally:
        cleanup = end_runs(orch, orch_home, env, runner, cwd=ws if ws.is_dir() else attempt)
        experiment.persist(attempt / "cleanup.json", cleanup)
    if any(c.get("exit_code") != 0 for c in cleanup):
        status = "cleanup_failed"
    passed, total = run_hidden(task, ws, attempt / "hidden", env)
    if status == "done" and passed is None:
        status = "hidden_incomplete"
    return dict(**row, cls=task["cls"], status=status, exit_code=exit_code, wall_ms=wall_ms, session=session,
                transcript=str(transcript) if transcript else None, measure=measure, cleanup=cleanup,
                head_row_found=head is not None, head_edits=head_edits,
                head={k: (head or {}).get(k) for k in HEAD_FIELDS}, worker=worker_usage(orch_home),
                quality_passed=passed, quality_total=total)


def end_runs(orch, orch_home, env, runner, cwd):
    """Close every run the Head left open in its private ORCH_HOME; one outcome per run, errors included."""
    out = []
    for run_dir in sorted(Path(orch_home, "runs").glob("*")):
        if not run_dir.is_dir():
            continue
        try:
            r = runner([orch, "run", "end", "--run", run_dir.name], cwd=cwd, env=env,
                       capture_output=True, text=True, timeout=120)
            out.append(dict(run=run_dir.name, exit_code=r.returncode, stderr=(r.stderr or "")[:500]))
        except (subprocess.TimeoutExpired, OSError) as e:
            out.append(dict(run=run_dir.name, exit_code=None, error_type=type(e).__name__, error=str(e)[:500]))
    return out


def plan(reps=DEFAULT_REPS, seed=1, limit=None):
    ids = [t["id"] for t in TASKS[:limit]]
    return experiment.schedule(ids, reps, seed, ARMS)


def run_all(root, rows, timeout=DEFAULT_TIMEOUT, orch="orch", model=MODEL, runner=subprocess.run, *, manifest_id):
    """Resume completed attempts from this preflight and archive all other attempt directories."""
    root = Path(root)
    for i, row in enumerate(rows):
        attempt = root / ("attempt-%04d" % i)
        if guarded_result(attempt / "result.json", manifest_id) is not None:
            continue
        if attempt.exists():
            attempt.rename(attempt.with_name(attempt.name + ".stale-%d" % time.time_ns()))
        attempt.mkdir(parents=True)
        experiment.persist(attempt / "intent.json", dict(row, manifest_id=manifest_id,
                                                         prompt=head_prompt(BY_ID[row["task"]], row["arm"])))
        start = time.monotonic()
        try:
            result = run_attempt(attempt, row, timeout, orch, model, runner)
        except Exception as e:  # noqa: BLE001
            result = dict(**row, cls=BY_ID[row["task"]]["cls"], status="failed",
                          error_type=type(e).__name__, error=str(e)[:500], wall_ms=round((time.monotonic() - start) * 1000),
                          head={k: None for k in HEAD_FIELDS}, worker=None, quality_passed=None,
                          quality_total=case_count(BY_ID[row["task"]]))
        experiment.persist(attempt / "result.json", dict(result, manifest_id=manifest_id))


def _median(values):
    vals = [v for v in values if isinstance(v, (int, float)) and not isinstance(v, bool)]
    return statistics.median(vals) if vals else None


METRICS = {
    "head_input_sum": lambda r: (r.get("head") or {}).get("input_sum"),
    "head_output_sum": lambda r: (r.get("head") or {}).get("output_sum"),
    "head_requests": lambda r: (r.get("head") or {}).get("requests"),
    "head_delegations": lambda r: (r.get("head") or {}).get("delegations"),
    "worker_input": lambda r: (r.get("worker") or {}).get("input"),
    "worker_output": lambda r: (r.get("worker") or {}).get("output"),
    "head_edits_ok": lambda r: (r.get("head_edits") or {}).get("ok"),
    "duration_s": lambda r: None if r.get("wall_ms") is None else r["wall_ms"] / 1000,
}


def summarize(rows, scheduled):
    eligible = [r for r in rows if r.get("status") == "done"]
    groups = {}
    for r in eligible:
        groups.setdefault(f"{r['cls']}/{r['arm']}", []).append(r)
    out = {}
    for key, rs in sorted(groups.items()):
        g = {name: _median(f(r) for r in rs) for name, f in METRICS.items()}
        g.update(n=len(rs), n_head_measured=sum(METRICS["head_input_sum"](r) is not None for r in rs),
                 n_worker_measured=sum(r.get("worker") is not None for r in rs),
                 quality_passed=sum(r["quality_passed"] for r in rs), quality_total=sum(r["quality_total"] for r in rs),
                 head_edits_ok_attempts=sum(bool(_edits_ok(r)) for r in rs),
                 tasks_fully_passed=sum(r["quality_passed"] == r["quality_total"] for r in rs))
        g["pass_rate"] = g["quality_passed"] / g["quality_total"] if g["quality_total"] else None
        out[key] = g
    pairs = {}
    for r in eligible:
        pairs.setdefault((r["task"], r["repetition"]), {})[r["arm"]] = r
    diffs = []
    for (task, rep), p in sorted(pairs.items()):
        if set(p) != set(ARMS):
            continue
        d = dict(task=task, repetition=rep, cls=p["direct"]["cls"])
        for name, f in METRICS.items():
            a, b = f(p["direct"]), f(p["delegate"])
            d[name] = None if a is None or b is None else a - b
        d["quality_passed"] = p["direct"]["quality_passed"] - p["delegate"]["quality_passed"]
        d["head_edits_ok_direct"] = METRICS["head_edits_ok"](p["direct"])
        d["head_edits_ok_delegate"] = METRICS["head_edits_ok"](p["delegate"])
        diffs.append(d)
    return dict(groups=out, paired_differences_direct_minus_delegate=diffs, scheduled_attempts=scheduled,
                recorded_attempts=len(rows), complete_pairs=len(diffs), missing_attempts=scheduled - len(rows),
                rule=decision(rows))


MIN_PAIRS = 2


def _valid(r):
    v = METRICS["head_input_sum"](r)
    passed, total = r.get("quality_passed"), r.get("quality_total")
    return (r.get("status") == "done" and _count(v) and _count(passed) and _count(total)
            and total > 0 and passed <= total)


def matched_small_pairs(rows):
    """Small-task (task, repetition) pairs where both arms finished (status done) with a measured Head input."""
    pairs = {}
    for r in rows:
        if r.get("cls") == "small":
            pairs.setdefault((r["task"], r["repetition"]), {})[r["arm"]] = r
    return [p for _, p in sorted(pairs.items()) if set(p) == set(ARMS) and all(_valid(p[a]) for a in ARMS)]


def _edits_ok(r):
    ok = (r.get("head_edits") or {}).get("ok")
    return _count(ok) and ok >= 1


def decision(rows, threshold=SAVING_THRESHOLD):
    """Validity gate first: at least half the small-task direct attempts must contain a successful Head edit.
    The text always ends with an explicit adopt=true or adopt=false line."""
    direct = [r for r in rows if r.get("cls") == "small" and r.get("arm") == "direct"]
    used = sum(bool(_edits_ok(r)) for r in direct)
    d = _rule(rows, threshold)
    if direct and used * 2 < len(direct):
        d = dict(d, adopt=False, invalid=True, text=f"invalid: direct arm did not use direct edits ({used}/{len(direct)})")
    d = dict(d, direct_edit_attempts=used, direct_attempts=len(direct))
    return dict(d, text=d["text"] + f"\nadopt={'true' if d['adopt'] else 'false'}")


def _rule(rows, threshold):
    """Plan 2c on matched pairs only: switch on reduces Head inclusive input on small tasks by >= threshold
    with equal quality. Failed, cleanup_failed or unmeasured attempts never count."""
    pairs = matched_small_pairs(rows)
    n = len(pairs)
    q = {a: (sum(p[a]["quality_passed"] for p in pairs), sum(p[a]["quality_total"] for p in pairs)) for a in ARMS}
    equal = n >= MIN_PAIRS and all(q[a][1] for a in ARMS) and \
        q["direct"][0] * q["delegate"][1] >= q["delegate"][0] * q["direct"][1]
    med = {a: _median(METRICS["head_input_sum"](p[a]) for p in pairs) for a in ARMS}
    if n < MIN_PAIRS or not med["delegate"]:
        return dict(reduction=None, quality_equal=equal, adopt=False, n_pairs=n,
                    text=f"rule: insufficient data: {n} matched small-task pairs (need {MIN_PAIRS}, "
                         f"threshold {threshold:.0%}), adopt: no")
    reduction = 1 - med["direct"] / med["delegate"]
    return dict(reduction=reduction, quality_equal=equal, adopt=reduction >= threshold and equal, n_pairs=n,
                text=f"rule: direct reduces Head input on small tasks by {reduction:.0%} over {n} matched pairs "
                     f"(threshold {threshold:.0%}), quality equal: {'yes' if equal else 'no'}")


def guarded_result(path, manifest_id):
    if not manifest_id or not path.is_file():
        return None
    try:
        result = json.loads(path.read_text())
    except (OSError, ValueError):
        return None
    return result if isinstance(result, dict) and result.get("manifest_id") == manifest_id else None


def render(root):
    root = Path(root)
    sched = json.loads((root / "schedule.json").read_text())
    manifest_path = root / CURRENT_PREFLIGHT
    manifest_id = json.loads(manifest_path.read_text())["id"] if manifest_path.is_file() else None
    rows = []
    for i in range(len(sched["rows"])):
        result = guarded_result(root / f"attempt-{i:04d}" / "result.json", manifest_id)
        if result is not None:
            rows.append(result)
    s = summarize(rows, len(sched["rows"]))
    experiment.persist(root / "summary.json", s)
    experiment.persist(root / "rows.json", rows)
    fmt = lambda v: "—" if v is None else (f"{v:.0f}" if isinstance(v, (int, float)) and abs(v) >= 10 else f"{v:.2f}" if isinstance(v, float) else str(v))
    suffixes = sched.get("prompt_suffix") or {}
    lines = ["# head_direct: Head small edits (direct, switch 20 lines) versus delegation", "",
             *[f"- prompt suffix {arm}: {json.dumps(suffixes[arm])}" for arm in ARMS if arm in suffixes],
             f"- attempts recorded {s['recorded_attempts']}/{s['scheduled_attempts']}, complete pairs {s['complete_pairs']}",
             "- Medians over measured attempts only; missing values stay missing (—).", "",
             "| class/arm | n | Head input | Head output | requests | delegations | Head edits ok | worker input | worker output | duration s | pass rate | Head measured |",
             "|---|---|---|---|---|---|---|---|---|---|---|---|"]
    for key, g in s["groups"].items():
        lines.append(f"| {key} | {g['n']} | {fmt(g['head_input_sum'])} | {fmt(g['head_output_sum'])} | {fmt(g['head_requests'])} | "
                     f"{fmt(g['head_delegations'])} | {g['head_edits_ok_attempts']}/{g['n']} | {fmt(g['worker_input'])} | {fmt(g['worker_output'])} | "
                     f"{fmt(g['duration_s'])} | {fmt(g['pass_rate'])} | {g['n_head_measured']}/{g['n']} |")
    lines += ["", "## Paired differences (direct − delegate)", "",
              "| task | rep | Head input | Head output | requests | Head edits ok (direct/delegate) | worker input | duration s | hidden passed |",
              "|---|---|---|---|---|---|---|---|---|"]
    for d in s["paired_differences_direct_minus_delegate"]:
        lines.append(f"| {d['task']} | {d['repetition']} | {fmt(d['head_input_sum'])} | {fmt(d['head_output_sum'])} | "
                     f"{fmt(d['head_requests'])} | {fmt(d['head_edits_ok_direct'])}/{fmt(d['head_edits_ok_delegate'])} | {fmt(d['worker_input'])} | {fmt(d['duration_s'])} | {d['quality_passed']} |")
    lines += ["", s["rule"]["text"], "",
              f"Only observed numbers are reported; the sample is small ({sched.get('repetitions', '?')} repetitions) and no saving beyond them is claimed.", ""]
    text = "\n".join(lines)
    (root / "report.md").write_text(text)
    return text


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("command", choices=["schedule", "run"])
    p.add_argument("--only", choices=["head_direct"], default="head_direct")
    p.add_argument("--repetitions", type=int, default=DEFAULT_REPS)
    p.add_argument("--seed", type=int, default=1)
    p.add_argument("--limit", type=int)
    p.add_argument("--timeout-seconds", type=int, default=DEFAULT_TIMEOUT)
    p.add_argument("--dry-run", action="store_true")
    p.add_argument("--root")
    p.add_argument("--orch", default=shutil.which("orch") or "orch")
    p.add_argument("--model", default=MODEL)
    a = p.parse_args(argv)
    if a.timeout_seconds < 1 or a.repetitions < 1 or (a.limit is not None and a.limit < 1):
        p.error("timeout, repetitions and limit must be positive")
    root = Path(a.root or f"eval/out/head_direct-{time.time_ns()}").resolve()
    if (root / "schedule.json").exists():  # Resume: the stored plan wins over flags.
        sched = json.loads((root / "schedule.json").read_text())
    else:
        root.mkdir(parents=True, exist_ok=True)
        sched = dict(version=1, experiment="head_direct", seed=a.seed, repetitions=a.repetitions, model=a.model,
                     timeout_seconds=a.timeout_seconds, switch={SWITCH_ENV: SWITCH_VALUE},
                     prompt_suffix={arm: prompt_suffix(arm) for arm in ARMS}, rows=plan(a.repetitions, a.seed, a.limit))
        experiment.persist(root / "schedule.json", sched)
    rows = sched["rows"]
    if a.command == "run" and not a.dry_run:
        try:
            manifest = preflight(a.orch)
        except PreflightError as e:
            print(f"preflight failed, nothing run: {e}", file=sys.stderr)
            return 2
        experiment.persist(root / ("preflight-%d.json" % time.time_ns()), manifest)
        experiment.persist(root / CURRENT_PREFLIGHT, manifest)
    if a.command == "schedule" or a.dry_run:
        for i, r in enumerate(rows):
            switch = f"{SWITCH_ENV}={SWITCH_VALUE} " if r["arm"] == "direct" else ""
            cmd = " ".join(head_command(BY_ID[r["task"]], sched.get("model", a.model), r["arm"])[:6])
            line = f"attempt-{i:04d} {r['task']:<12} rep={r['repetition']} arm={r['arm']}"
            print(line + (f"  <whitelisted env> ORCH_HEAD_GUARD=1 ORCH_AUTO_UPDATE=0 ORCH_AUTO_PRUNE=0 ORCH_AUTO_MEASURE=0 ORCH_HOME=<attempt>/orch-home {switch}{cmd} <prompt>" if a.dry_run else ""))
        print(f"{len(rows)} attempts · {root / 'schedule.json'}")
        return 0
    run_all(root, rows, sched.get("timeout_seconds", a.timeout_seconds), manifest["orch"],
            sched.get("model", a.model), manifest_id=manifest["id"])
    print(render(root))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
