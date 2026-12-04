#!/usr/bin/env python3
"""Recall reuse evaluation: baseline scan vs repo-filter-first vs persistent incremental.

Standalone, Python 3 standard library only. No production change, never invokes orch unless
--verify-cli is given explicitly (the Head authorises that run, normally through `orch test`).

Mirrors recall.go (recallSearch): run dirs -> run.json (cwd, repo, tasks, workers) ->
tasks/*/task.json -> candidates (ask/do answer.md exact kind, results/*.md "result",
knowledge.md/findings.md "knowledge") -> roots precedence taskCwds > resultRepos > runRepos ->
terms = lowercase fields, all terms must occur in the file, a line counts when any term occurs,
snippets keep raw case (first 3 lines, TrimSpace, 160 runes) -> sort matching_lines desc,
date desc, path asc -> limit. The date is the file mtime.

Modes (each runs in its own child process so reuse across invocations is real):
  baseline       faithful port: read every candidate, then filter by repo.
  filter_first   resolve repo scope from metadata first, read only in-scope candidates.
  incremental    persistent sqlite state (--state, must be outside the source tree and the runs
                 directory): per-run manifests (run.json/task.json/results identity), per-file
                 identity (dev, ino, size, mtime_ns, ctime_ns), per (file, query) derived summary
                 (match flag, matching-line count, <=3 snippets of <=160 runes; no raw text), repo
                 resolution cache fingerprinted by ancestor .git state, refresh metadata.

Usage
  recall_reuse.py bench --lo 20261127-142941 --hi 20261204-142941 --state DIR \\
        --query needle [--query other ...] [--runs ~/.orch/runs] [--cwd .] [--limit 10] [--all-repos]
  recall_reuse.py bench ... --verify-cli [--orch PATH]   # also compares with compiled `orch recall`
  recall_reuse.py selftest                               # fixtures vs own oracle, incl. reuse
"""
import argparse
import calendar
import contextlib
import fcntl
import hashlib
import json
import os
import posixpath
import re
import shutil
import sqlite3
import stat
import subprocess
import sys
import tempfile
import time

SCHEMA = 1
ID_PREFIX = 15  # YYYYMMDD-HHMMSS
SNIPPET_LINES = 3
SNIPPET_RUNES = 160
DEFAULT_RACY_NS = 1_000_000_000
SCRIPT = os.path.abspath(__file__)
SOURCE_ROOT = os.path.dirname(os.path.dirname(SCRIPT))

GO_SPACE = ("\t\n\v\f\r \x85\xa0\u1680\u2028\u2029\u202f\u205f\u3000"
            + "".join(chr(c) for c in range(0x2000, 0x200B)))


GO_SPLIT = re.compile("[" + re.escape(GO_SPACE) + "]+")


def go_trim(s):
    return s.strip(GO_SPACE)


def go_lower(s):
    """strings.ToLower: per-rune unicode.ToLower, no context rules (final sigma stays sigma)."""
    out = []
    for ch in s:
        lo = ch.lower()
        out.append(lo if len(lo) == 1 else ("i" if ch == "\u0130" else ch))
    return "".join(out)


def clean(p):
    r = posixpath.normpath(p)
    if r.startswith("//"):
        r = "/" + r.lstrip("/")
    return r


def gojoin(*parts):
    parts = [x for x in parts if x != ""]
    return clean("/".join(parts)) if parts else ""


def sget(o, k):
    v = o.get(k) if isinstance(o, dict) else None
    return v if isinstance(v, str) else ""


def racy_ns():
    try:
        return int(os.environ.get("RECALL_REUSE_RACY_NS", DEFAULT_RACY_NS))
    except ValueError:
        return DEFAULT_RACY_NS


class Ctr:
    """Work counters. content_reads_ok = successful reads of candidate files."""
    FIELDS = ("content_reads_ok", "content_reads_fail", "content_bytes", "meta_reads_ok",
              "meta_reads_fail", "stats", "git_calls")

    def __init__(self):
        for f in self.FIELDS:
            setattr(self, f, 0)

    def as_dict(self):
        return {f: getattr(self, f) for f in self.FIELDS}


class Phases:
    def __init__(self):
        self.t = {}

    @contextlib.contextmanager
    def __call__(self, name):
        s = time.perf_counter()
        try:
            yield
        finally:
            self.t[name] = self.t.get(name, 0.0) + time.perf_counter() - s


def ident_of(st):
    return [st.st_dev, st.st_ino, st.st_size, st.st_mtime_ns, st.st_ctime_ns]


def stat_ident(path, ctr, follow=True):
    ctr.stats += 1
    try:
        return ident_of(os.stat(path) if follow else os.lstat(path))
    except OSError:
        return None


def read_file(path, ctr, content):
    try:
        with open(path, "rb") as f:
            b = f.read()
    except OSError:
        if content:
            ctr.content_reads_fail += 1
        else:
            ctr.meta_reads_fail += 1
        return None
    if content:
        ctr.content_reads_ok += 1
        ctr.content_bytes += len(b)
    else:
        ctr.meta_reads_ok += 1
    return b


def read_json(path, ctr):
    b = read_file(path, ctr, False)
    if b is None:
        return None
    try:
        return json.loads(b)
    except ValueError:
        return None


# ---------- recall.go mirror: metadata ----------

def recall_repo(cwd, ctr):
    if cwd == "":
        return ""
    ctr.git_calls += 1
    try:
        out = subprocess.run(["git", "-C", cwd, "rev-parse", "--show-toplevel"],
                             stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                             stderr=subprocess.DEVNULL)
        if out.returncode == 0:
            return out.stdout.decode("utf-8", "replace").strip()
    except OSError:
        pass
    return clean(os.path.abspath(cwd))


def cohort(runs, lo, hi, require_run_json):
    names = []
    try:
        entries = sorted(os.scandir(runs), key=lambda e: e.name)
    except OSError:
        return names
    for e in entries:
        try:
            if not e.is_dir(follow_symlinks=False):
                continue
        except OSError:
            continue
        pre = e.name[:ID_PREFIX]
        if not (lo <= pre < hi):
            continue
        if require_run_json and not os.path.exists(os.path.join(runs, e.name, "run.json")):
            continue
        names.append(e.name)
    return names


def list_run(rundir, ctr):
    """Metadata listing (stats only): identity of run.json, task.json files and results/*.md names."""
    listing = {"run_json": stat_ident(os.path.join(rundir, "run.json"), ctr), "tasks": [], "results": []}
    tdir = os.path.join(rundir, "tasks")
    try:
        tnames = sorted(e.name for e in os.scandir(tdir))
    except OSError:
        tnames = []
    for n in tnames:
        tj = os.path.join(tdir, n, "task.json")
        ctr.stats += 1
        if os.path.lexists(tj):
            listing["tasks"].append([n, stat_ident(tj, ctr)])
    try:
        listing["results"] = sorted(e.name for e in os.scandir(os.path.join(rundir, "results"))
                                    if e.name.endswith(".md"))
    except OSError:
        pass
    return listing


def task_json_valid(t):
    if not isinstance(t, dict):
        return t is None
    return all(not isinstance(t.get(k), (list, dict, int, float, bool)) for k in ("task", "kind", "cwd"))


def build_manifest(rundir, listing, ctr):
    """-> {"cands": [[path, kind, roots]]}. Mirrors recallSearch precedence exactly."""
    r = read_json(os.path.join(rundir, "run.json"), ctr)
    if not isinstance(r, dict):
        r = {}
    run_repos, seen = [], set()

    def add_repo(p):
        if p != "" and p not in seen:
            seen.add(p)
            run_repos.append(p)

    task_cwds, cands = {}, {}

    def add_task(t, p):
        if isinstance(t, dict) and sget(t, "kind") in ("ask", "do"):
            task_cwds[p] = sget(t, "cwd")
            cands[p] = sget(t, "kind")
            add_repo(sget(t, "cwd"))

    add_repo(sget(r, "cwd"))
    add_repo(sget(r, "repo"))
    tasks = r.get("tasks")
    for t in tasks if isinstance(tasks, list) else []:
        if isinstance(t, dict):
            add_task(t, gojoin(rundir, "tasks", sget(t, "task"), "answer.md"))
    for n, _ in listing["tasks"]:
        tj = os.path.join(rundir, "tasks", n, "task.json")
        t = read_json(tj, ctr)
        if isinstance(t, dict) and task_json_valid(t):
            add_task(t, gojoin(rundir, "tasks", n, "answer.md"))
    result_repos = {}
    workers = r.get("workers")
    for w in workers if isinstance(workers, list) else []:
        if not isinstance(w, dict):
            continue
        root = sget(w, "cwd")
        if sget(w, "worktree") != "":
            root = sget(w, "worktree")
        add_repo(root)
        result_repos[gojoin(rundir, "results", sget(w, "name") + ".md")] = root
        if sget(w, "result") != "":
            p = sget(w, "result")
            if not p.startswith("/"):
                p = gojoin(rundir, p)
            result_repos[clean(p)] = root
    for n in listing["results"]:
        cands[gojoin(rundir, "results", n)] = "result"
    cands[gojoin(rundir, "knowledge.md")] = "knowledge"
    cands[gojoin(rundir, "findings.md")] = "knowledge"
    out = []
    for p, kind in cands.items():
        if p in task_cwds:
            roots = [task_cwds[p]]
        elif p in result_repos:
            roots = [result_repos[p]]
        else:
            roots = list(run_repos)
        out.append([p, kind, roots])
    return {"cands": out}


def in_scope(roots, repo, resolve):
    return any(p != "" and resolve(p) == repo for p in roots)


# ---------- recall.go mirror: content ----------

def parse_terms(query):
    return [t for t in GO_SPLIT.split(go_lower(query)) if t]


def evaluate(data, terms):
    """-> None (no match) or [matching_lines, snippets]. Snippets keep raw case."""
    text = data.decode("utf-8", "replace")
    low = go_lower(text)
    if not terms or not all(t in low for t in terms):
        return None
    n, lines = 0, []
    for line in text.split("\n"):
        ll = go_lower(line)
        if any(t in ll for t in terms):
            n += 1
            if len(lines) < SNIPPET_LINES:
                lines.append(go_trim(line)[:SNIPPET_RUNES])
    return [n, lines]


def finish(hits, limit):
    hits.sort(key=lambda h: (-h["matching_lines"], -h["date_ns"], h["path"]))
    return hits[:limit]


def make_hit(path, kind, mtime_ns, ev):
    return {"path": path, "date_ns": mtime_ns, "kind": kind, "lines": ev[1], "matching_lines": ev[0]}


def scan(runs, names, query, cwd, all_repos, limit, filter_first, ctr, ph):
    """baseline (filter_first=False) or repo-filter-first. One recallSearch call, fresh repo memo."""
    terms = parse_terms(query)
    memo = {}

    def resolve(p):
        if p not in memo:
            with ph("repo"):
                memo[p] = recall_repo(p, ctr)
        return memo[p]

    repo = "" if all_repos else resolve(cwd)
    hits = []
    for name in names:
        rundir = os.path.join(runs, name)
        with ph("refresh"):
            listing = list_run(rundir, ctr)
            manifest = build_manifest(rundir, listing, ctr)
        for path, kind, roots in manifest["cands"]:
            if filter_first:
                if not all_repos and not in_scope(roots, repo, resolve):
                    continue
            with ph("read"):
                data = read_file(path, ctr, True)
                ev = evaluate(data, terms) if data is not None else None
            if ev is None:
                continue
            if not filter_first and not all_repos and not in_scope(roots, repo, resolve):
                continue
            ident = stat_ident(path, ctr)
            if ident is None:
                continue
            hits.append(make_hit(path, kind, ident[3], ev))
    return finish(hits, limit)


def corpus_snapshot(runs, names):
    """identity of every metadata file and candidate: path -> ident (metadata only, own counters)."""
    ctr = Ctr()
    snap = {}
    for name in names:
        rundir = os.path.join(runs, name)
        listing = list_run(rundir, ctr)
        snap[os.path.join(rundir, "run.json")] = listing["run_json"]
        for n, ident in listing["tasks"]:
            snap[os.path.join(rundir, "tasks", n, "task.json")] = ident
        for p, _, _ in build_manifest(rundir, listing, ctr)["cands"]:
            snap[p] = stat_ident(p, ctr)
    return snap


def snap_hash(snap):
    h = hashlib.sha256()
    for k in sorted(snap):
        h.update(("%s\x00%s\n" % (k, json.dumps(snap[k]))).encode())
    return h.hexdigest()


def snap_diff(a, b, limit=10):
    out = {"added": [], "removed": [], "changed": []}
    for k in sorted(set(a) | set(b)):
        if k not in a:
            out["added"].append(k)
        elif k not in b:
            out["removed"].append(k)
        elif a[k] != b[k]:
            out["changed"].append(k)
    return {k: {"count": len(v), "sample": v[:limit]} for k, v in out.items()}


# ---------- persistent state ----------

DDL = """
CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT);
CREATE TABLE IF NOT EXISTS runs(name TEXT PRIMARY KEY, sig TEXT, manifest TEXT);
CREATE TABLE IF NOT EXISTS files(path TEXT PRIMARY KEY, run TEXT, kind TEXT, ident TEXT);
CREATE TABLE IF NOT EXISTS repos(path TEXT PRIMARY KEY, root TEXT, fp TEXT);
CREATE TABLE IF NOT EXISTS qcache(path TEXT, qkey TEXT, ident TEXT, trusted INTEGER,
  matched INTEGER, n INTEGER, lines TEXT, PRIMARY KEY(path, qkey));
CREATE TABLE IF NOT EXISTS scopes(qkey TEXT, scope TEXT, uses INTEGER, last_ns INTEGER,
  PRIMARY KEY(qkey, scope));
"""
DB_NAME = "recall_reuse.sqlite3"


MARKER = ".recall_reuse_state"
LOCK_NAME = ".recall_reuse_lock"
STATE_FILES = tuple(DB_NAME + x for x in ("", "-journal", "-wal", "-shm"))


def inside(path, root):
    path, root = os.path.realpath(path), os.path.realpath(root)
    return path == root or path.startswith(root + os.sep)


def read_marker(state):
    try:
        with open(os.path.join(state, MARKER), "r", encoding="utf-8") as f:
            return f.read().strip()
    except OSError:
        return None


def check_state_dir(state, runs, scratch=False):
    """Validate (and on first use create) an exclusively owned state directory.
    `runs` must be the ORIGINAL runs root. A directory is accepted only when it is new/empty (an
    ownership marker is then written) or already carries our marker; foreign content, symlinked
    directories and symlinked or non-regular database/sidecar files are rejected."""
    for root, label in ((SOURCE_ROOT, "source tree"), (runs, "runs directory")):
        if inside(state, root):
            raise SystemExit("--state %s is inside the %s %s; choose a directory outside"
                             % (state, label, os.path.realpath(root)))
    if os.path.islink(state):
        raise SystemExit("--state %s is a symlink; refusing" % state)
    os.makedirs(state, exist_ok=True)
    kind = read_marker(state)
    if kind is None:
        if os.listdir(state):
            raise SystemExit("--state %s is not empty and not owned by recall_reuse; use a fresh directory"
                             % state)
        flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0)
        with os.fdopen(os.open(os.path.join(state, MARKER), flags, 0o600), "w") as f:
            f.write("scratch\n" if scratch else "state\n")
    elif kind not in ("state", "scratch"):
        raise SystemExit("--state %s has an unknown ownership marker" % state)
    for n in STATE_FILES:
        p = os.path.join(state, n)
        try:
            st = os.lstat(p)
        except FileNotFoundError:
            continue
        if not stat.S_ISREG(st.st_mode):
            raise SystemExit("state file %s is a symlink or not a regular file; refusing" % p)
    return os.path.realpath(state)


@contextlib.contextmanager
def state_lock(state):
    """Exclusive, non-blocking lock so two processes never mutate one state directory together."""
    fd = os.open(os.path.join(state, LOCK_NAME), os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0), 0o600)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            raise SystemExit("state %s is in use by another process" % state)
        yield
    finally:
        os.close(fd)


def reset_state(state):
    """Delete the database and sidecars. Only an owned scratch directory (marker 'scratch') may be reset."""
    if read_marker(state) != "scratch":
        raise SystemExit("refusing to reset %s: not a scratch state directory created by bench" % state)
    for n in STATE_FILES:
        with contextlib.suppress(FileNotFoundError):
            os.unlink(os.path.join(state, n))


_GIT_ENV_FP = []


def git_env_fp():
    """Process-wide inputs of `git rev-parse` that are not in the tree: GIT_* environment and global config files."""
    if not _GIT_ENV_FP:
        env = sorted((k, v) for k, v in os.environ.items() if k.startswith("GIT_"))
        files = [os.path.expanduser("~/.gitconfig"),
                 os.path.join(os.environ.get("XDG_CONFIG_HOME") or os.path.expanduser("~/.config"), "git", "config"),
                 "/etc/gitconfig"] + [v for k, v in env if k.startswith("GIT_CONFIG")]
        ids = []
        for f in files:
            try:
                st = os.stat(f)
                ids.append([f, st.st_size, st.st_mtime_ns])
            except OSError:
                ids.append([f, None])
        _GIT_ENV_FP.append(hashlib.sha256(json.dumps([env, ids]).encode()).hexdigest())
    return _GIT_ENV_FP[0]


def git_fp(path, gitcache, ctr):
    """Fingerprint of everything a `git rev-parse --show-toplevel` answer depends on that we track:
    whether path is a directory and, for path and every ancestor, the .git entry (type, ino, size,
    mtime) plus existence of a worktree .git file's gitdir target."""
    parts = [git_env_fp(), os.path.isdir(path)]
    cur = os.path.abspath(path)
    while True:
        if cur not in gitcache:
            g = os.path.join(cur, ".git")
            ctr.stats += 1
            try:
                st = os.lstat(g)
                ent = [st.st_mode & 0o170000, st.st_ino, st.st_size, st.st_mtime_ns]
                if os.path.isfile(g):
                    try:
                        with open(g, "rb") as f:
                            first = f.read(4096).decode("utf-8", "replace").strip()
                        if first.startswith("gitdir:"):
                            target = first[7:].strip()
                            if not os.path.isabs(target):
                                target = os.path.join(cur, target)
                            ent.append(os.path.exists(target))
                    except OSError:
                        ent.append(None)
            except OSError:
                ent = None
            gitcache[cur] = ent
        parts.append(gitcache[cur])
        parent = os.path.dirname(cur)
        if parent == cur:
            break
        cur = parent
    return json.dumps(parts, separators=(",", ":"))


class Drift(Exception):
    pass


def run_incremental(a, names, queries, ctr, ph, info, verify):
    """verify() runs after all reads and before the state commit; it raises Drift on any change."""
    state = check_state_dir(a.state, a.source_runs or a.runs)
    with state_lock(state):
        return run_incremental_locked(a, state, names, queries, ctr, ph, info, verify)


def run_incremental_locked(a, state, names, queries, ctr, ph, info, verify):
    runs = a.runs
    key = json.dumps({"schema": SCHEMA, "runs": os.path.realpath(runs), "lo": a.lo, "hi": a.hi,
                      "require_run_json": a.require_run_json}, sort_keys=True)
    now = time.time_ns()
    with ph("load"):
        db = sqlite3.connect(os.path.join(state, DB_NAME))
        db.executescript(DDL)
        meta = dict(db.execute("SELECT key, value FROM meta"))
        if meta.get("key") != key:
            info["state_reset"] = bool(meta)
            for t in ("meta", "runs", "files", "repos", "qcache", "scopes"):
                db.execute("DELETE FROM %s" % t)
            meta = {}
        else:
            info["state_reset"] = False
        old_runs = {n: (s, m) for n, s, m in db.execute("SELECT name, sig, manifest FROM runs")}
        old_files = {p: (r, i) for p, r, i in db.execute("SELECT path, run, ident FROM files")}
        old_repos = {p: (r, f) for p, r, f in db.execute("SELECT path, root, fp FROM repos")}
    info["state_warm"] = bool(meta)
    info["prev_refresh_count"] = int(meta.get("refresh_count", 0))

    # refresh: metadata only, no candidate content reads
    new_runs, changed_runs, wr_runs, manifests = 0, 0, [], {}
    with ph("refresh"):
        for name in names:
            rundir = os.path.join(runs, name)
            listing = list_run(rundir, ctr)
            sig = json.dumps(listing, separators=(",", ":"))
            old = old_runs.get(name)
            if old and old[0] == sig:
                manifests[name] = json.loads(old[1])
                continue
            manifests[name] = build_manifest(rundir, listing, ctr)
            wr_runs.append((name, sig, json.dumps(manifests[name], separators=(",", ":"))))
            if old:
                changed_runs += 1
            else:
                new_runs += 1
        deleted_runs = [n for n in old_runs if n not in manifests]
        cur_files, cands = {}, []
        for name in names:
            for path, kind, roots in manifests[name]["cands"]:
                ident = stat_ident(path, ctr)
                cands.append((path, kind, roots, ident))
                if ident is not None:
                    cur_files[path] = (name, kind, json.dumps(ident))
        up_files = [(p, r, k, i) for p, (r, k, i) in cur_files.items()
                    if p not in old_files or old_files[p][1] != i or old_files[p][0] != r]
        new_cands = sum(1 for p, _, _, _ in up_files if p not in old_files)
        changed_cands = len(up_files) - new_cands
        del_files = [p for p in old_files if p not in cur_files]
    info.update({"runs_total": len(names), "runs_new": new_runs, "runs_changed": changed_runs,
                 "runs_deleted": len(deleted_runs), "cands_total": len(cands),
                 "cands_present": len(cur_files), "cands_new": new_cands,
                 "cands_changed": changed_cands, "cands_deleted": len(del_files)})

    gitcache, repo_pending = {}, {}
    memo = {}
    hits_c = {"repo_cache_hit": 0, "repo_cache_miss": 0, "q_hit": 0, "q_miss": 0}

    def resolve(p):
        if p in memo:
            return memo[p]
        with ph("repo"):
            fp = git_fp(p, gitcache, ctr)
            row = old_repos.get(p)
            if row and row[1] == fp:
                hits_c["repo_cache_hit"] += 1
                memo[p] = row[0]
            else:
                hits_c["repo_cache_miss"] += 1
                memo[p] = recall_repo(p, ctr)
                repo_pending[p] = (memo[p], fp)
        return memo[p]

    results, q_pending, scope_rows = [], [], []
    qdb = {}
    for query in queries:
        terms = parse_terms(query)
        qkey = json.dumps(sorted(set(terms)), ensure_ascii=False)
        with ph("load"):
            qc = {p: (i, t, m, n, l) for p, i, t, m, n, l in db.execute(
                "SELECT path, ident, trusted, matched, n, lines FROM qcache WHERE qkey=?", (qkey,))}
        with ph("query"):
            repo = "" if a.all_repos else resolve(a.cwd)
        hits = []
        for path, kind, roots, ident in cands:
            if ident is None:
                continue
            with ph("query"):
                if not a.all_repos and not in_scope(roots, repo, resolve):
                    continue
                row = qc.get(path)
                ij = json.dumps(ident)
                if row and row[0] == ij and row[1]:
                    hits_c["q_hit"] += 1
                    ev = [row[3], json.loads(row[4])] if row[2] else None
                    cached = True
                else:
                    cached = False
            if not cached:
                hits_c["q_miss"] += 1
                with ph("read"):
                    t0 = time.time_ns()
                    data = read_file(path, ctr, True)
                    ev = evaluate(data, terms) if data is not None else None
                    post = stat_ident(path, ctr)
                if post != ident:
                    raise Drift("candidate changed while being read: " + path)
                if data is not None:
                    trusted = 1 if t0 - max(ident[3], ident[4]) > racy_ns() else 0
                    q_pending.append((path, qkey, ij, trusted, 1 if ev else 0,
                                      ev[0] if ev else 0,
                                      json.dumps(ev[1], ensure_ascii=False) if ev else "[]"))
            if ev is not None:
                hits.append(make_hit(path, kind, ident[3], ev))
        with ph("query"):
            results.append(finish(hits, a.limit))
        scope_rows.append((qkey, "all" if a.all_repos else repo, now))
        qdb[query] = qkey

    with ph("store"):
        with db:
            with ph("verify"):
                verify()
            if deleted_runs:
                db.executemany("DELETE FROM qcache WHERE path IN (SELECT path FROM files WHERE run=?)",
                               [(n,) for n in deleted_runs])
                db.executemany("DELETE FROM files WHERE run=?", [(n,) for n in deleted_runs])
                db.executemany("DELETE FROM runs WHERE name=?", [(n,) for n in deleted_runs])
            if del_files:
                db.executemany("DELETE FROM qcache WHERE path=?", [(p,) for p in del_files])
                db.executemany("DELETE FROM files WHERE path=?", [(p,) for p in del_files])
            db.executemany("INSERT OR REPLACE INTO runs VALUES(?,?,?)", wr_runs)
            db.executemany("INSERT OR REPLACE INTO files VALUES(?,?,?,?)", up_files)
            db.executemany("INSERT OR REPLACE INTO repos VALUES(?,?,?)",
                           [(p, r, f) for p, (r, f) in repo_pending.items()])
            db.executemany("INSERT OR REPLACE INTO qcache VALUES(?,?,?,?,?,?,?)", q_pending)
            for qkey, scope, ns in scope_rows:
                db.execute("INSERT INTO scopes VALUES(?,?,1,?) ON CONFLICT(qkey,scope) DO UPDATE "
                           "SET uses=uses+1, last_ns=excluded.last_ns", (qkey, scope, ns))
            m = {"key": key, "schema": str(SCHEMA), "created_ns": meta.get("created_ns", str(now)),
                 "last_refresh_ns": str(now), "refresh_count": str(int(meta.get("refresh_count", 0)) + 1),
                 "last_refresh": json.dumps(info, sort_keys=True)}
            db.executemany("INSERT OR REPLACE INTO meta VALUES(?,?)", list(m.items()))
        db.close()
    info.update(hits_c)
    info["qcache_rows_written"] = len(q_pending)
    info["state_bytes"] = os.path.getsize(os.path.join(state, DB_NAME))
    return results


# ---------- child process ----------

def names_hash(names):
    return hashlib.sha256("\n".join(names).encode()).hexdigest()


def child(a):
    ctr, ph, info = Ctr(), Phases(), {}
    names = cohort(a.runs, a.lo, a.hi, a.require_run_json)
    fp_start = snap_hash(corpus_snapshot(a.runs, names))
    end = {}

    def verify():
        """Whole-run stability: same cohort membership and identical identities of every file."""
        if cohort(a.runs, a.lo, a.hi, a.require_run_json) != names:
            raise Drift("cohort membership changed during the run")
        end["fp"] = snap_hash(corpus_snapshot(a.runs, names))
        if end["fp"] != fp_start:
            raise Drift("corpus identities changed during the run")

    try:
        if a.reset_state:
            reset_state(check_state_dir(a.state, a.source_runs or a.runs))
        t0 = time.perf_counter()
        queries = a.query
        if a.mode == "incremental":
            results = run_incremental(a, names, queries, ctr, ph, info, verify)
        else:
            results = [scan(a.runs, names, q, a.cwd, a.all_repos, a.limit, a.mode == "filter_first", ctr, ph)
                       for q in queries]
            verify()
        elapsed = time.perf_counter() - t0
    except Drift as e:
        print("DRIFT: %s; nothing published, state not committed" % e, file=sys.stderr)
        return 3
    json.dump({"mode": a.mode, "elapsed_s": elapsed, "phases_s": ph.t, "counters": ctr.as_dict(),
               "info": info, "queries": queries, "results": results, "corpus_fp_start": fp_start,
               "corpus_fp_end": end["fp"], "runs": len(names), "names_hash": names_hash(names)}, sys.stdout)
    return 0


def run_child(a, mode, reset=False):
    cmd = [sys.executable, "-I", "-B", SCRIPT, "child", "--mode", mode, "--runs", a.runs, "--cwd", a.cwd,
           "--lo", a.lo, "--hi", a.hi, "--limit", str(a.limit), "--state", a.state,
           "--source-runs", a.source_runs or a.runs]
    if a.all_repos:
        cmd.append("--all-repos")
    if not a.require_run_json:
        cmd.append("--allow-missing-run-json")
    if reset:
        cmd.append("--reset-state")
    for q in a.query:
        cmd += ["--query", q]
    s = time.perf_counter()
    p = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    wall = time.perf_counter() - s
    if p.returncode != 0:
        raise SystemExit("child %s failed: %s" % (mode, p.stderr.decode("utf-8", "replace")))
    out = json.loads(p.stdout)
    out["wall_s"] = wall
    return out


# ---------- frozen corpus + CLI verification ----------

def remove_tree(root, top):
    """Remove only what this script created under top; never follows symlinks."""
    root = os.path.abspath(root)
    if not root.startswith(os.path.abspath(top) + os.sep) and root != os.path.abspath(top):
        raise SystemExit("refusing to remove outside temp root: " + root)
    for d, dirs, files in os.walk(root, topdown=False, followlinks=False):
        for n in files:
            os.unlink(os.path.join(d, n))
        for n in dirs:
            p = os.path.join(d, n)
            if os.path.islink(p):
                os.unlink(p)
            else:
                os.rmdir(p)
    os.rmdir(root)


def freeze_corpus(runs, names, home):
    """Real dirs under home/runs/<id>, symlinks to run.json, tasks, results, knowledge.md, findings.md."""
    os.makedirs(os.path.join(home, "runs"))
    for name in names:
        d = os.path.join(home, "runs", name)
        os.mkdir(d)
        for item in ("run.json", "tasks", "results", "knowledge.md", "findings.md"):
            src = os.path.join(runs, name, item)
            if os.path.lexists(src):
                os.symlink(src, os.path.join(d, item))


GO_TS = re.compile(r"^(\d{4})-(\d\d)-(\d\d)T(\d\d):(\d\d):(\d\d)(\.\d+)?(Z|[+-]\d\d:\d\d)$")


def go_time_ns(s):
    m = GO_TS.match(s)
    if not m:
        raise ValueError("unparsable date " + s)
    y, mo, d, h, mi, se, frac, tz = m.groups()
    secs = calendar.timegm((int(y), int(mo), int(d), int(h), int(mi), int(se)))
    if tz != "Z":
        off = (int(tz[1:3]) * 3600 + int(tz[4:6]) * 60) * (1 if tz[0] == "+" else -1)
        secs -= off
    return secs * 1_000_000_000 + (int((frac or ".")[1:].ljust(9, "0")[:9]))


def norm(h):
    return [h["path"], h["date_ns"], h["kind"], h["lines"], h["matching_lines"]]


def cli_hits(cmd_out):
    hits = json.loads(cmd_out)
    return [{"path": h["path"], "date_ns": go_time_ns(h["date"]), "kind": h["kind"],
             "lines": h["lines"], "matching_lines": h["matching_lines"]} for h in hits]


def compare_lists(x, y):
    if [norm(h) for h in x] == [norm(h) for h in y]:
        return {"equal": True}
    for i in range(max(len(x), len(y))):
        xi = norm(x[i]) if i < len(x) else None
        yi = norm(y[i]) if i < len(y) else None
        if xi != yi:
            return {"equal": False, "first_diff_index": i, "left": xi, "right": yi,
                    "left_len": len(x), "right_len": len(y)}
    return {"equal": False}


def verify_cli(a, home, frozen_runs, baseline):
    env = dict(os.environ, ORCH_HOME=home, ORCH_AUTO_UPDATE="0", ORCH_AUTO_PRUNE="0",
               PWD=os.path.abspath(a.cwd))
    out = []
    for i, q in enumerate(a.query):
        cmd = [a.orch, "recall", "--limit", str(a.limit)] + (["--all-repos"] if a.all_repos else []) + \
              ["--json", "--", q]
        s = time.perf_counter()
        p = subprocess.run(cmd, cwd=a.cwd, env=env, stdin=subprocess.DEVNULL,
                           stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        wall = time.perf_counter() - s
        rec = {"query": q, "exit": p.returncode, "wall_s": wall, "cmd": cmd}
        if p.returncode != 0:
            rec["stderr"] = p.stderr.decode("utf-8", "replace")[:500]
            rec["equal"] = False
        else:
            hits = cli_hits(p.stdout)
            rec["hits"] = len(hits)
            rec.update(compare_lists(baseline[i], hits))
        out.append(rec)
    return out


# ---------- bench ----------

def summarize(r):
    c, i = r["counters"], r["info"]
    return {"mode": r["mode"], "wall_s": round(r["wall_s"], 4), "elapsed_s": round(r["elapsed_s"], 4),
            "phases_s": {k: round(v, 4) for k, v in sorted(r["phases_s"].items())},
            "content_reads_ok": c["content_reads_ok"], "content_reads_fail": c["content_reads_fail"],
            "content_bytes": c["content_bytes"], "meta_reads_ok": c["meta_reads_ok"],
            "stats": c["stats"], "git_calls": c["git_calls"], "hits": [len(x) for x in r["results"]],
            "incremental": i}


STAGED_ITEMS = ("run.json", "tasks", "results", "knowledge.md", "findings.md")


def staged_entries(runs, names):
    """Which of the staged items exist in each source run dir (entries a frozen tree could hide)."""
    return {n: [i for i in STAGED_ITEMS if os.path.lexists(os.path.join(runs, n, i))] for n in names}


def world(a, source_runs):
    """Everything the stability verdict depends on: cohort membership of the source and of the view
    the children read, staged-entry existence, and identities of every file."""
    src_names = cohort(source_runs, a.lo, a.hi, a.require_run_json)
    view_names = cohort(a.runs, a.lo, a.hi, a.require_run_json)
    snap = corpus_snapshot(a.runs, view_names)
    return {"src_names": src_names, "view_names": view_names,
            "staged": staged_entries(source_runs, src_names), "snap": snap, "fp": snap_hash(snap)}


def world_same(x, y):
    return (x["src_names"] == y["src_names"] and x["view_names"] == y["view_names"]
            and x["staged"] == y["staged"] and x["fp"] == y["fp"])


def world_diff(x, y):
    d = snap_diff(x["snap"], y["snap"])
    d["src_names"] = snap_diff({n: 1 for n in x["src_names"]}, {n: 1 for n in y["src_names"]})
    d["staged_changed"] = sorted(n for n in set(x["staged"]) | set(y["staged"])
                                 if x["staged"].get(n) != y["staged"].get(n))[:10]
    return d


def bench(a):
    a = argparse.Namespace(**vars(a))  # never mutate the caller's namespace
    source = os.path.abspath(os.path.expanduser(a.runs))
    a.runs = source
    a.source_runs = source
    a.cwd = os.path.abspath(os.path.expanduser(a.cwd))
    a.state = os.path.abspath(os.path.expanduser(a.state))
    if a.json_out:
        a.json_out = os.path.abspath(os.path.expanduser(a.json_out))
        if os.path.lexists(a.json_out):
            raise SystemExit("--json-out %s already exists; choose a fresh path" % a.json_out)
    # validate against the ORIGINAL runs root before any staging, then work in a fresh owned scratch
    parent = check_state_dir(a.state, source)
    scratch = tempfile.mkdtemp(prefix="bench_", dir=parent)
    check_state_dir(scratch, source, scratch=True)
    a.state = scratch
    tmp_root = None
    frozen_home = None
    try:
        if a.verify_cli:
            names0 = cohort(source, a.lo, a.hi, a.require_run_json)
            tmp_root = tempfile.mkdtemp(prefix="recall_reuse_verify_")
            frozen_home = os.path.join(tmp_root, "orch_home")
            os.mkdir(frozen_home)
            freeze_corpus(source, names0, frozen_home)
            a.runs = os.path.join(frozen_home, "runs")
        before_w = world(a, source)
        names = before_w["view_names"]
        before = before_w["snap"]
        plan = [("baseline", False), ("filter_first", False), ("incremental", True),
                ("incremental", False), ("incremental", False)]
        labels = ["baseline", "filter_first", "incremental_cold", "incremental_warm1", "incremental_warm2"]
        runs_out = []
        for (mode, reset), label in zip(plan, labels):
            r = run_child(a, mode, reset)
            r["label"] = label
            runs_out.append(r)
        base = runs_out[0]["results"]
        equality = {}
        for r in runs_out[1:]:
            equality[r["label"]] = [dict(query=q, **compare_lists(base[i], r["results"][i]))
                                    for i, q in enumerate(a.query)]
        verify = None
        if a.verify_cli:
            verify = verify_cli(a, frozen_home, a.runs, base)
        after_w = world(a, source)  # after the CLI phase: covers children and CLI
        stable = (world_same(before_w, after_w) and all(
            r["corpus_fp_start"] == r["corpus_fp_end"] == before_w["fp"]
            and r["names_hash"] == names_hash(names) for r in runs_out))
        report = {"corpus": {"runs_dir": source, "view_dir": a.runs, "lo": a.lo, "hi": a.hi, "cwd": a.cwd,
                             "runs": len(names), "candidates_stat": len(before),
                             "all_repos": a.all_repos, "limit": a.limit, "queries": a.query,
                             "fp": before_w["fp"], "stable_during_bench": stable,
                             "drift": None if stable else world_diff(before_w, after_w)},
                  "modes": [summarize(r) for r in runs_out], "ordered_equality_vs_baseline": equality,
                  "all_equal": all(e["equal"] for v in equality.values() for e in v)}
        if verify is not None:
            report["verify_cli"] = {"orch": a.orch, "frozen_home": frozen_home, "results": verify}
            report["all_equal_cli"] = all(x["equal"] for x in verify)
        if not stable:
            print("UNSTABLE: corpus changed during bench; results are not a valid comparison", file=sys.stderr)
        print_report(report)
        if a.json_out:
            with open(a.json_out, "x") as f:
                json.dump(report, f, indent=1)
        return 0 if report["all_equal"] and report.get("all_equal_cli", True) and stable else 1
    finally:
        if not a.keep_temp:
            remove_tree(scratch, parent)
            if tmp_root:
                remove_tree(tmp_root, tmp_root)


def print_report(rep):
    c = rep["corpus"]
    print("corpus: %d runs, %d metadata+candidate paths, fp %s..., stable=%s, queries=%s, all_repos=%s"
          % (c["runs"], c["candidates_stat"], c["fp"][:12], c["stable_during_bench"], c["queries"], c["all_repos"]))
    print("%-18s %8s %8s %9s %9s %7s %7s  hits" % ("mode", "wall_s", "elap_s", "reads_ok", "meta_rd", "stats", "git"))
    for m in rep["modes"]:
        print("%-18s %8.3f %8.3f %9d %9d %7d %7d  %s" % (m["mode"], m["wall_s"], m["elapsed_s"],
              m["content_reads_ok"], m["meta_reads_ok"], m["stats"], m["git_calls"], m["hits"]))
        print("    phases: %s" % m["phases_s"])
        inc = m["incremental"]
        if inc:
            print("    state: %s" % {k: inc[k] for k in sorted(inc) if k not in ("prev_refresh_count",)})
    print("ordered equality vs baseline: all_equal=%s" % rep["all_equal"])
    if "verify_cli" in rep:
        for r in rep["verify_cli"]["results"]:
            print("  cli %-20s exit=%s wall=%.3fs equal=%s hits=%s" % (r["query"][:20], r["exit"], r["wall_s"],
                  r["equal"], r.get("hits")))
        print("cli all_equal=%s" % rep["all_equal_cli"])
    print("--- JSON ---")
    print(json.dumps(rep, indent=1))


# ---------- selftest fixtures ----------

def w(path, text):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        f.write(text)


def git_init(path):
    os.makedirs(path, exist_ok=True)
    subprocess.run(["git", "init", "-q", path], check=True, stdin=subprocess.DEVNULL)


class Fix:
    def __init__(self, top):
        self.top = top
        self.runs = os.path.join(top, "runs")
        self.state = os.path.join(top, "state")
        self.repo_a = os.path.join(top, "repoA")
        self.repo_b = os.path.join(top, "repoB")
        self.proj = os.path.join(top, "proj")
        git_init(self.repo_a)
        git_init(self.repo_b)
        os.makedirs(os.path.join(self.proj, "sub"))
        self.lo, self.hi = "20261101-000000", "20261201-000000"

    def run(self, name, run_json=None, files=None, tasks=None):
        d = os.path.join(self.runs, name)
        os.makedirs(d, exist_ok=True)
        if run_json is not None:
            w(os.path.join(d, "run.json"), json.dumps(run_json))
        for rel, text in (files or {}).items():
            w(os.path.join(d, rel), text)
        for tid, t in (tasks or {}).items():
            w(os.path.join(d, "tasks", tid, "task.json"), json.dumps(t))
        return d


def build_fixture(f):
    A, B = f.repo_a, f.repo_b
    f.run("20261110-100000-aaaaaa",
          {"cwd": A, "tasks": [{"task": "t1", "kind": "ask", "cwd": B},
                               {"task": "t2", "kind": "bogus", "cwd": A}],
           "workers": [{"name": "w1", "cwd": B, "result": "results/w1.md"}, {"name": "w2", "cwd": A, "worktree": B}]},
          {"tasks/t1/answer.md": "Needle in ask scoped to B\nsecond Needle line\n",
           "tasks/t2/answer.md": "needle bogus kind never a candidate\n",
           "results/w1.md": "Result for worker one NEEDLE  \n  Alpha Beta\n",
           "results/w2.md": "needle w2 root worktree B\n",
           "results/free.md": "needle falls to run repos A and B\nalpha beta\n",
           "knowledge.md": "Needle knowledge Alpha Beta\n" + "x" * 200 + " needle\n"})
    f.run("20261111-100000-bbbbbb", {"cwd": B, "repo": A},
          {"results/r.md": "needle in run bbbbbb\n", "findings.md": "needle alpha beta findings\n"},
          tasks={"td": {"task": "td", "kind": "do", "cwd": A}})
    w(os.path.join(f.runs, "20261111-100000-bbbbbb", "tasks", "td", "answer.md"), "do answer needle ALPHA beta\n")
    f.run("20261112-100000-cccccc", {"cwd": f.proj},
          {"results/p.md": "needle in proj non git\n"})
    f.run("20261113-100000-dddddd", None, {"results/n.md": "needle but no run.json\n"})
    f.run("20261114-100000-eeeeee", {"cwd": A, "tasks": "notalist", "workers": [None, 3]},
          {"results/e.md": "needle weird run\n"})


QUERIES = ["needle", "ALPHA beta", "zzz-no-match", "alpha  needle"]


class SelfFail(Exception):
    pass


def selftest(args):
    top = tempfile.mkdtemp(prefix="recall_reuse_selftest_")
    os.environ["RECALL_REUSE_RACY_NS"] = "0"
    fails, checks = [], [0]

    def check(cond, msg):
        checks[0] += 1
        if not cond:
            fails.append(msg)
            print("FAIL:", msg)

    try:
        f = Fix(top)
        build_fixture(f)
        check_state_dir(f.state, f.runs, scratch=True)

        def ns(cwd, all_repos=False, mode="incremental", reset=False, queries=QUERIES, limit=10, lo=None, hi=None,
               require=True):
            a = argparse.Namespace(runs=f.runs, cwd=cwd, lo=lo or f.lo, hi=hi or f.hi, limit=limit,
                                   state=f.state, all_repos=all_repos, query=queries, require_run_json=require,
                                   source_runs=None)
            return a

        def oracle(a):
            names = cohort(a.runs, a.lo, a.hi, a.require_run_json)
            return [scan(a.runs, names, q, a.cwd, a.all_repos, a.limit, False, Ctr(), Phases()) for q in a.query]

        def inc(a, reset=False):
            r = run_child(a, "incremental", reset)
            return r

        def eq(a, label, expect_reads=None, reset=False):
            r = inc(a, reset)
            o = oracle(a)
            for i, q in enumerate(a.query):
                c = compare_lists(o[i], r["results"][i])
                check(c["equal"], "%s query %r: incremental != oracle: %s" % (label, q, c))
            if expect_reads is not None:
                check(r["counters"]["content_reads_ok"] == expect_reads,
                      "%s content reads %d != expected %d" % (label, r["counters"]["content_reads_ok"], expect_reads))
            check(r["corpus_fp_start"] == r["corpus_fp_end"], label + " corpus drift during child")
            return r

        # hand-written expectations (repo A scope): precedence, raw case, kind, sort/limit
        a = ns(f.repo_a)
        oa = oracle(a)
        got = {os.path.relpath(h["path"], f.runs): h for h in oa[0]}
        exp_in = {"20261110-100000-aaaaaa/results/w2.md",   # worktree B wins over cwd A -> out
                  }
        check("20261110-100000-aaaaaa/tasks/t1/answer.md" not in got, "ask t1 cwd B must be out of A scope (taskCwds)")
        check("20261110-100000-aaaaaa/results/w2.md" not in got, "w2 worktree B must be out of A scope (resultRepos)")
        check("20261110-100000-aaaaaa/results/w1.md" not in got, "w1 cwd B out of A scope")
        check("20261110-100000-aaaaaa/results/free.md" in got, "free.md falls to runRepos (cwd A) in scope")
        check("20261110-100000-aaaaaa/tasks/t2/answer.md" not in got, "kind bogus never a candidate")
        check(got["20261110-100000-aaaaaa/knowledge.md"]["kind"] == "knowledge", "knowledge kind")
        check(got["20261111-100000-bbbbbb/tasks/td/answer.md"]["kind"] == "do", "do kind exact")
        check(got["20261111-100000-bbbbbb/tasks/td/answer.md"]["lines"] == ["do answer needle ALPHA beta"],
              "raw-case snippet")
        check("20261113-100000-dddddd/results/n.md" not in got, "run without run.json excluded from cohort")
        kn = got["20261110-100000-aaaaaa/knowledge.md"]
        check(kn["matching_lines"] == 2 and len(kn["lines"]) == 2, "matching_lines counts lines with any term")
        ol = oracle(ns(f.repo_a, limit=2))
        check(len(ol[0]) == 2 and ol[0] == oa[0][:2], "limit keeps sorted prefix")
        mls = [h["matching_lines"] for h in oa[0]]
        check(mls == sorted(mls, reverse=True), "sorted by matching_lines desc")
        check(len(oracle(ns(f.repo_a, queries=["   "]))[0]) == 0, "blank query matches nothing")
        # all-repos and run.json-less cohort variants
        for variant in (ns(f.repo_a, all_repos=True), ns(f.repo_b), ns(f.repo_a, require=False)):
            eq(variant, "initial %s" % ("all" if variant.all_repos else "scope"), reset=True)
        # S1/S2: cold vs warm across separate processes
        a = ns(f.repo_a)
        cold = eq(a, "cold", reset=True)
        check(cold["counters"]["content_reads_ok"] > 0 and cold["info"]["q_miss"] > 0, "cold reads content")
        warm = eq(a, "warm", expect_reads=0)
        check(warm["info"]["cands_new"] == 0 and warm["info"]["runs_new"] == 0, "warm: nothing new")
        check(warm["info"]["repo_cache_miss"] == 0 and warm["counters"]["git_calls"] == 0, "warm: no git processes")
        check(warm["info"]["state_warm"], "warm state detected")
        # S3: content change with same size and restored mtime (ctime must catch it)
        p = os.path.join(f.runs, "20261110-100000-aaaaaa", "results", "free.md")
        st = os.stat(p)
        w(p, "needle falls to run repos A and B\nalpha beta\n".replace("alpha", "omega"))
        os.utime(p, ns=(st.st_atime_ns, st.st_mtime_ns))
        r = eq(a, "changed same-size restored-mtime", )
        check(r["info"]["cands_changed"] == 1, "changed candidate counted: %s" % r["info"])
        reads_per = len(a.query)
        # only queries whose in-scope cache row for this file went stale were re-read
        check(r["counters"]["content_reads_ok"] == len(QUERIES), "one re-read per query for changed file")
        # S4: new candidate, deleted candidate
        w(os.path.join(f.runs, "20261110-100000-aaaaaa", "results", "new.md"), "needle brand new alpha beta\n")
        os.unlink(os.path.join(f.runs, "20261111-100000-bbbbbb", "results", "r.md"))
        r = eq(a, "new+deleted candidate")
        check(r["info"]["cands_new"] >= 1 and r["info"]["cands_deleted"] == 1, "new/deleted counted: %s" % r["info"])
        eq(a, "steady after change", expect_reads=0)
        # S5: changed query reuses nothing for new term, old queries stay free
        a2 = ns(f.repo_a, queries=QUERIES + ["brand", "NEW"])
        r = eq(a2, "changed query")
        check(0 < r["counters"]["content_reads_ok"] < 2 * 40, "changed query reads only for new qkeys")
        eq(a2, "changed query warm", expect_reads=0)
        eq(ns(f.repo_a, limit=1), "different limit uses same cache", expect_reads=0)
        eq(ns(f.repo_a, all_repos=True), "other scope: only in-scope-new files read")
        eq(ns(f.repo_a, all_repos=True), "other scope warm", expect_reads=0)
        # S6: repo metadata change (run.json cwd edit) and git init in ancestor
        rj = os.path.join(f.runs, "20261112-100000-cccccc", "run.json")
        w(rj, json.dumps({"cwd": f.repo_a}))
        r = eq(a, "run.json repo metadata change")
        check(r["info"]["runs_changed"] == 1, "run manifest rebuilt")
        pa = ns(os.path.join(f.proj, "sub"))
        w(rj, json.dumps({"cwd": f.proj}))
        before = eq(pa, "proj before git init", reset=True)
        check(all(len(h) == 0 for h in before["results"]), "proj run not in scope of proj/sub before git init")
        git_init(f.proj)
        after = eq(pa, "proj after git init")
        check(after["info"]["repo_cache_miss"] > 0, "repo cache invalidated by new ancestor .git")
        check(len(after["results"][0]) == 1, "proj run in scope after git init")
        # S7: whole run directory deleted
        d = os.path.join(f.runs, "20261114-100000-eeeeee")
        for dn, dirs, files in os.walk(d, topdown=False):
            for n in files:
                os.unlink(os.path.join(dn, n))
            for n in dirs:
                os.rmdir(os.path.join(dn, n))
        os.rmdir(d)
        r = eq(a, "run deleted")
        check(r["info"]["runs_deleted"] == 1, "deleted run counted")
        # racy guard: default guard re-reads fresh files once, then still equals oracle
        os.environ["RECALL_REUSE_RACY_NS"] = str(DEFAULT_RACY_NS * 3600)
        eq(a, "racy cold", reset=True)
        r = eq(a, "racy warm")
        check(r["counters"]["content_reads_ok"] > 0, "racy guard re-reads files younger than guard")
        os.environ["RECALL_REUSE_RACY_NS"] = "0"
        # state placement guard
        try:
            check_state_dir(os.path.join(SOURCE_ROOT, "eval", "x_state"), f.runs)
            check(False, "state inside source tree accepted")
        except SystemExit:
            check(True, "")
        # mismatch detection: bench drift report on a changing corpus
        n = cohort(f.runs, f.lo, f.hi, True)
        s1 = corpus_snapshot(f.runs, n)
        w(os.path.join(f.runs, n[0], "results", "drift.md"), "x")
        s2 = corpus_snapshot(f.runs, n)
        check(snap_hash(s1) != snap_hash(s2) and snap_diff(s1, s2)["added"]["count"] >= 1, "drift detected")
        # bench end-to-end on fixtures (all five children, equality, stable)
        stub = write_fake_orch(top)
        ba = argparse.Namespace(runs=f.runs, cwd=f.repo_a, lo=f.lo, hi=f.hi, limit=10, state=f.state,
                                all_repos=False, query=QUERIES, require_run_json=True, verify_cli=True,
                                orch=stub, keep_temp=False, json_out=None, source_runs=None)
        reset_state(f.state)
        sys.stdout = open(os.devnull, "w")
        try:
            rc = bench(ba)
        finally:
            sys.stdout.close()
            sys.stdout = sys.__stdout__
        check(rc == 0, "bench with fake-orch plumbing check returned %d" % rc)
        check(os.listdir(f.state) and not [n for n in os.listdir(f.state) if n.startswith("bench_")],
              "bench removed its scratch state")
        regression_tests(f, check, top, ba)
        check(go_time_ns("2026-12-04T14:29:41.123456789+09:00") == go_time_ns("2026-12-04T05:29:41.123456789Z"),
              "go time offset parse")
        check(go_time_ns("2026-12-04T05:29:41.5Z") % 1_000_000_000 == 500_000_000, "go time fraction parse")
    finally:
        remove_tree(top, top)
    print("selftest: %d checks, %d failures" % (checks[0], len(fails)))
    return 1 if fails else 0


def regression_tests(f, check, top, ba):
    def raises(fn, text):
        try:
            fn()
        except SystemExit as e:
            return text in str(e)
        return False

    # state placement/ownership (validated against the ORIGINAL runs root)
    check(raises(lambda: check_state_dir(os.path.join(f.runs, "inside"), f.runs), "inside the runs"),
          "state inside original runs rejected")
    foreign = os.path.join(top, "foreign")
    w(os.path.join(foreign, "x.txt"), "user data")
    check(raises(lambda: check_state_dir(foreign, f.runs), "not empty"), "foreign non-empty state rejected")
    ordinary = os.path.join(top, "ordinary")
    check_state_dir(ordinary, f.runs)
    check(raises(lambda: reset_state(ordinary), "refusing to reset"), "explicit reset refused in ordinary state")
    os.symlink(foreign, os.path.join(ordinary, DB_NAME))
    check(raises(lambda: check_state_dir(ordinary, f.runs), "symlink"), "symlinked database rejected")
    os.unlink(os.path.join(ordinary, DB_NAME))
    link = os.path.join(top, "statelink")
    os.symlink(ordinary, link)
    check(raises(lambda: check_state_dir(link, f.runs), "symlink"), "symlinked state dir rejected")
    out = os.path.join(top, "report.json")
    w(out, "keep")
    bj = argparse.Namespace(**dict(vars(ba), json_out=out, state=os.path.join(top, "bs")))
    check(raises(lambda: bench(bj), "already exists") and open(out).read() == "keep",
          "existing --json-out refused and untouched")
    with state_lock(ordinary):
        check(raises(lambda: state_lock(ordinary).__enter__(), "in use"), "state lock is exclusive")

    # drift: direct incremental child rolls back and publishes nothing
    d = argparse.Namespace(runs=f.runs, source_runs=None, cwd=f.repo_a, lo=f.lo, hi=f.hi, limit=10,
                           state=os.path.join(top, "dstate"), all_repos=False, query=["needle"],
                           require_run_json=True)
    check_state_dir(d.state, f.runs)
    names = cohort(f.runs, f.lo, f.hi, True)

    def boom():
        raise Drift("injected")
    try:
        run_incremental(d, names, d.query, Ctr(), Phases(), {}, boom)
        check(False, "drift not raised")
    except Drift:
        db = sqlite3.connect(os.path.join(d.state, DB_NAME))
        check(db.execute("SELECT COUNT(*) FROM files").fetchone()[0] == 0
              and db.execute("SELECT COUNT(*) FROM meta").fetchone()[0] == 0, "drift rolled back state")
        db.close()
    real_read = globals()["read_file"]
    victim = os.path.join(f.runs, "20261110-100000-aaaaaa", "results", "free.md")

    def racing_read(path, ctr, content):
        data = real_read(path, ctr, content)
        if content and path == victim:
            with open(path, "a") as fh:
                fh.write("late\n")
        return data
    globals()["read_file"] = racing_read
    try:
        run_incremental(d, names, d.query, Ctr(), Phases(), {}, lambda: None)
        check(False, "change during read not detected")
    except Drift:
        check(True, "")
    finally:
        globals()["read_file"] = real_read

    # bench: mutation during the CLI phase (new run, new hidden staged item) is reported unstable
    real_verify = globals()["verify_cli"]

    def mutating(a, home, frozen, base):
        w(os.path.join(f.runs, "20261110-100000-aaaaaa", "results", "late.md"), "needle late\n")
        w(os.path.join(f.runs, "20261112-100000-cccccc", "findings.md"), "needle hidden\n")
        return real_verify(a, home, frozen, base)
    globals()["verify_cli"] = mutating
    sys.stdout = open(os.devnull, "w")
    try:
        rc = bench(argparse.Namespace(**dict(vars(ba), state=os.path.join(top, "bs2"))))
    finally:
        sys.stdout.close()
        sys.stdout = sys.__stdout__
        globals()["verify_cli"] = real_verify
    check(rc == 1, "bench reports unstable when the corpus changes during the CLI phase (rc %d)" % rc)

    # Go-compatible normalisation and argument rules
    check(parse_terms("ΟΣ") == ["οσ"] and parse_terms("a\u00a0B\u2003c") == ["a", "b", "c"],
          "Go lowercase and field splitting")
    check(evaluate("ΟΣ\n".encode(), parse_terms("οσ")) is not None, "sigma matches like Go")
    for bad in (["--limit", "0"], ["--query", "  "]):
        argv = [sys.executable, "-I", "-B", SCRIPT, "bench", "--lo", f.lo, "--hi", f.hi, "--state",
                os.path.join(top, "never"), "--runs", f.runs, "--query", "x"]
        if bad[0] == "--query":
            argv = argv[:-2]
        p = subprocess.run(argv + bad, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        check(p.returncode == 2, "bad %s rejected (rc %d)" % (bad[0], p.returncode))

    # git environment participates in the cached repo fingerprint
    saved = list(_GIT_ENV_FP)
    _GIT_ENV_FP.clear()
    one = git_env_fp()
    os.environ["GIT_RECALL_REUSE_TEST"] = "1"
    _GIT_ENV_FP.clear()
    try:
        check(git_env_fp() != one, "GIT_* env changes the repo fingerprint")
    finally:
        del os.environ["GIT_RECALL_REUSE_TEST"]
        _GIT_ENV_FP.clear()
        _GIT_ENV_FP.extend(saved)


# Plumbing-only stand-in for `orch recall --json` (reads ORCH_HOME/runs, ignores cohort). It proves the
# frozen-corpus builder, env/cwd handling and Go date parsing work; it is NOT an oracle for orch.
def write_fake_orch(top):
    p = os.path.join(top, "fake_orch.py")
    w(p, "#!%s\nimport sys, runpy\nsys.argv[0] = %r\nsys.argv.insert(1, 'fake-recall')\n"
         "runpy.run_path(%r, run_name='__main__')\n" % (sys.executable, SCRIPT, SCRIPT))
    os.chmod(p, 0o755)
    return p


def fake_recall(argv):
    limit, all_repos, query = 10, False, None
    i = 1  # argv[0] == 'recall'
    while i < len(argv):
        x = argv[i]
        if x == "--limit":
            limit = int(argv[i + 1])
            i += 1
        elif x == "--all-repos":
            all_repos = True
        elif x == "--json":
            pass
        elif x == "--":
            query = argv[i + 1]
            break
        i += 1
    runs = os.path.join(os.environ["ORCH_HOME"], "runs")
    names = sorted(e.name for e in os.scandir(runs) if e.is_dir(follow_symlinks=False))
    hits = scan(runs, names, query, os.getcwd(), all_repos, limit, False, Ctr(), Phases())
    out = []
    for h in hits:
        sec, nsec = divmod(h["date_ns"], 1_000_000_000)
        t = time.localtime(sec)
        off = t.tm_gmtoff
        tz = "Z" if off == 0 else "%s%02d:%02d" % ("+" if off > 0 else "-", abs(off) // 3600, abs(off) % 3600 // 60)
        frac = ("%09d" % nsec).rstrip("0")
        date = time.strftime("%Y-%m-%dT%H:%M:%S", t) + ("." + frac if frac else "") + tz
        out.append({"path": h["path"], "date": date, "kind": h["kind"], "lines": h["lines"],
                    "matching_lines": h["matching_lines"]})
    print(json.dumps(out))
    return 0


def main():
    if len(sys.argv) > 2 and sys.argv[1] == "fake-recall":
        return fake_recall(sys.argv[2:])
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)

    def common(p):
        p.add_argument("--runs", default=os.path.expanduser("~/.orch/runs"), help="runs directory")
        p.add_argument("--cwd", default=os.getcwd(), help="target cwd (repo scope)")
        p.add_argument("--lo", required=True, help="inclusive run-ID bound on the first 15 chars, e.g. 20261127-142941")
        p.add_argument("--hi", required=True, help="exclusive run-ID bound, e.g. 20261204-142941")
        p.add_argument("--state", required=True, help="state directory outside the source tree and runs dir; must be new/empty "
                                                  "or previously created by this tool, never a shared directory")
        p.add_argument("--query", action="append", required=True, help="repeatable")
        p.add_argument("--limit", type=int, default=10)
        p.add_argument("--all-repos", action="store_true")
        p.add_argument("--allow-missing-run-json", dest="require_run_json", action="store_false",
                       help="include run dirs without run.json (default: cohort requires it)")

    b = sub.add_parser("bench")
    common(b)
    b.add_argument("--verify-cli", action="store_true",
                   help="also run compiled `orch recall --json` on a frozen temp corpus (explicit opt-in)")
    b.add_argument("--orch", default=shutil.which("orch") or os.path.expanduser("~/.local/bin/orch"))
    b.add_argument("--keep-temp", action="store_true")
    b.add_argument("--json-out")
    c = sub.add_parser("child")
    common(c)
    c.add_argument("--mode", required=True, choices=("baseline", "filter_first", "incremental"))
    c.add_argument("--reset-state", action="store_true", help="only honoured for bench-owned scratch state")
    c.add_argument("--source-runs", default=None, help="original runs root (when --runs is a staged copy)")
    sub.add_parser("selftest")
    a = ap.parse_args()
    if a.cmd in ("bench", "child"):
        if a.limit < 1:
            ap.error("--limit must be >= 1")
        if any(go_trim(q) == "" for q in a.query):
            ap.error("--query must not be blank")
    if a.cmd == "bench":
        return bench(a)
    if a.cmd == "child":
        a.runs = os.path.abspath(a.runs)
        a.source_runs = os.path.abspath(a.source_runs) if a.source_runs else None
        a.state = os.path.abspath(a.state)
        return child(a)
    return selftest(a)


if __name__ == "__main__":
    sys.exit(main())
