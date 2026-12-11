package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// recordedWorktree is what orch recorded about one worktree: its branch and the directory of
// the repository it was created from ("" when not recorded).
type recordedWorktree struct{ branch, base string }

// orchWorktreeDirs returns the canonical directories of every worktree orch recorded
// (workers and tasks with a branch) across all runs, with what was recorded for each.
func orchWorktreeDirs() map[string][]recordedWorktree {
	out := map[string][]recordedWorktree{}
	runs, err := allRuns()
	if err != nil {
		return out
	}
	for _, r := range runs {
		for _, e := range worktreeEntries(r) {
			if *e.Dir == "" || *e.Branch == "" {
				continue
			}
			d := canonicalPath(*e.Dir)
			base := ""
			if e.Base != nil {
				base = *e.Base
			}
			out[d] = append(out[d], recordedWorktree{*e.Branch, base})
		}
	}
	return out
}

// liveWorktree reports whether dir is still a checkout root with a recorded branch checked
// out, and is a linked worktree of the repository it was recorded from (the checked root's
// repository when no base was recorded). A stale record or an independent repository at the
// same path must never hide a plain directory.
func liveWorktree(dir, rootCommon string, recs []recordedWorktree) bool {
	top, err := gitOutput(dir, "rev-parse", "--show-toplevel")
	if err != nil || canonicalPath(strings.TrimSpace(top)) != dir {
		return false
	}
	head, err := gitOutput(dir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return false
	}
	common := gitCommonDir(dir)
	if common == "" {
		return false
	}
	for _, rec := range recs {
		if rec.branch != strings.TrimSpace(head) {
			continue
		}
		want := rootCommon
		if rec.base != "" {
			want = gitCommonDir(rec.base)
		}
		if want != "" && want == common {
			return true
		}
	}
	return false
}

// gitCommonDir returns the canonical common git directory of the repository at dir, or "".
func gitCommonDir(dir string) string {
	out, err := gitOutput(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || strings.TrimSpace(out) == "" {
		return ""
	}
	return canonicalPath(strings.TrimSpace(out))
}

func canonicalPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	return p
}

func underDir(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// splitOrchWorktrees separates changed paths (relative to root) that equal or lie under a
// live orch-recorded worktree of the same repository from the rest. A worktree that is the
// checked root, or contains it, is never used.
func splitOrchWorktrees(root string, bad []string) (excluded map[string]bool, rest []string) {
	if len(bad) == 0 {
		return nil, bad
	}
	root = canonicalPath(root)
	dirs := orchWorktreeDirs()
	rootCommon := gitCommonDir(root)
	live := map[string]bool{}
	isLive := func(d string) bool {
		v, ok := live[d]
		if !ok {
			v = liveWorktree(d, rootCommon, dirs[d])
			live[d] = v
		}
		return v
	}
	excluded = map[string]bool{}
	for _, f := range bad {
		abs := filepath.Join(root, strings.TrimSuffix(f, "/"))
		owned := false
		for d := range dirs {
			if !underDir(root, d) && underDir(abs, d) && isLive(d) {
				owned = true
				break
			}
		}
		if owned {
			excluded[f] = true
		} else {
			rest = append(rest, f)
		}
	}
	return excluded, rest
}

// scopeOwner is another writer that may share a checkout with the worker being collected.
type scopeOwner struct {
	label   string
	cwd     string
	globs   []string
	changed []string // non-nil restricts ownership to recorded changes
}

// attributeScopeViolations splits out-of-scope paths of a shared-checkout pane worker into
// paths owned by another worker or task active in the same checkout at an overlapping time,
// or by a finished task of the same run that ran there after the worker started, and the rest.
// Worktree workers get only the finished same-run task attribution.
func attributeScopeViolations(runID string, w *Worker, root string, bad []string, now time.Time) (map[string]string, []string) {
	if len(bad) == 0 {
		return nil, bad
	}
	root = canonicalPath(root)
	var owners []scopeOwner
	if w.Branch == "" {
		owners = concurrentOwners(runID, w, root, now)
	}
	owners = append(owners, laterTaskOwners(runID, w, root, now)...)
	attributed := map[string]string{}
	var rest []string
	for _, f := range bad {
		label := ""
		for _, o := range owners {
			if o.changed != nil && !slices.Contains(o.changed, f) {
				continue
			}
			if len(repositoryScopeViolations(o.cwd, root, []string{f}, o.globs)) == 0 {
				label = o.label
				break
			}
		}
		if label == "" {
			rest = append(rest, f)
		} else {
			attributed[f] = label
		}
	}
	return attributed, rest
}

// span is a closed time interval; ok is false when it cannot be established.
type span struct {
	start, end time.Time
	ok         bool
}

func (a span) overlaps(b span) bool {
	return a.ok && b.ok && !b.start.After(a.end) && !b.end.Before(a.start)
}

// workerSpan is when the collected worker may have written: [Prompted or Started, Closed or now].
func workerSpan(w *Worker, now time.Time) span {
	start := w.Prompted
	if start.IsZero() {
		start = w.Started
	}
	return openSpan(start, w.Closed, now)
}

// paneSpan is when another pane worker may have written: [Started, Closed or now].
func paneSpan(o *Worker, now time.Time) span { return openSpan(o.Started, o.Closed, now) }

func openSpan(start, closed, now time.Time) span {
	if start.IsZero() {
		return span{}
	}
	end := closed
	if end.IsZero() {
		end = now
	}
	return span{start, end, true}
}

// taskSpan is when a task may have written. A pending or queued task, or one queued
// but never claimed, has no interval. A running task counts as open only while alive;
// otherwise it ends at Finished, Started plus duration, or its last heartbeat plus one beat;
// a dead one with no heartbeat, or a failed record with no heartbeat whose Finished is not
// after its start, ends at deadTaskEnd.
func taskSpan(t *Task, now time.Time) span {
	if t.Status == "pending" || t.Status == "queued" || !t.Queued.IsZero() && t.Started.IsZero() {
		return span{} // it has not run
	}
	start := t.Started
	if start.IsZero() {
		start = t.Heartbeat
	}
	if start.IsZero() {
		return span{}
	}
	lastBeat := func() span {
		if t.Heartbeat.IsZero() {
			return span{}
		}
		return span{start, t.Heartbeat.Add(timings.TaskHeartbeat), true}
	}
	switch {
	case t.Status == "running":
		if taskDead(t) == "" {
			return span{start, now, true}
		}
		if t.Heartbeat.IsZero() && !t.Started.IsZero() {
			return span{start, deadTaskEnd(t, now), true}
		}
		return lastBeat()
	case t.Status == "failed" && t.Heartbeat.IsZero() && !t.Started.IsZero() && !t.Finished.IsZero() && !t.Finished.After(t.Started):
		// Records finalized before the dead-task window existed carry Finished == Started,
		// which is no real end.
		return span{start, deadTaskEnd(t, now), true}
	case !t.Finished.IsZero():
		return span{start, t.Finished, true}
	case !t.Started.IsZero() && t.DurationMS > 0:
		return span{start, t.Started.Add(time.Duration(t.DurationMS) * time.Millisecond), true}
	}
	return lastBeat()
}

// concurrentOwners lists writers in the same repository, with no branch, whose time overlaps w's.
func concurrentOwners(runID string, w *Worker, root string, now time.Time) []scopeOwner {
	mine := workerSpan(w, now)
	if !mine.ok {
		return nil
	}
	runs, err := allRuns()
	if err != nil {
		return nil
	}
	sameRepo := func(cwd string) bool { return canonicalPath(repoRoot(cwd)) == root }
	var owners []scopeOwner
	for _, r := range runs {
		for _, o := range r.Workers {
			if o == nil || (r.ID == runID && o.Name == w.Name) || o.Branch != "" || o.Contract == "" || o.Cwd == "" {
				continue
			}
			if !mine.overlaps(paneSpan(o, now)) || !sameRepo(o.Cwd) {
				continue
			}
			body, err := os.ReadFile(o.Contract)
			if err != nil {
				continue
			}
			if globs := workerOwnedGlobs(o, string(body)); len(globs) > 0 {
				owners = append(owners, scopeOwner{label: r.ID + "/" + o.Name, cwd: o.Cwd, globs: globs})
			}
		}
		for _, t := range r.Tasks {
			if t == nil || t.Branch != "" || t.Cwd == "" || len(t.Own) == 0 {
				continue
			}
			ts := taskSpan(t, now)
			if !mine.overlaps(ts) || !sameRepo(t.Cwd) {
				continue
			}
			// Later finished tasks in this run need evidence even if their span overlapped.
			if r.ID == runID && !t.Finished.IsZero() && !ts.start.Before(mine.start) && !ts.end.After(now) {
				continue
			}
			owners = append(owners, scopeOwner{label: r.ID + "/" + t.ID, cwd: t.Cwd, globs: t.Own})
		}
	}
	return owners
}

// laterTaskOwners lists finished tasks of the same run, with no branch, in the same repository,
// that started after the worker started and finished before now.
func laterTaskOwners(runID string, w *Worker, root string, now time.Time) []scopeOwner {
	mine := workerSpan(w, now)
	if !mine.ok {
		return nil
	}
	r, err := loadRun(runID)
	if err != nil {
		return nil
	}
	var owners []scopeOwner
	for _, t := range r.Tasks {
		if t == nil || t.Branch != "" || t.Cwd == "" || len(t.Own) == 0 || len(t.Changed) == 0 || t.Finished.IsZero() {
			continue
		}
		ts := taskSpan(t, now)
		if !ts.ok || ts.start.Before(mine.start) || ts.end.After(now) || canonicalPath(repoRoot(t.Cwd)) != root {
			continue
		}
		owners = append(owners, scopeOwner{label: r.ID + "/" + t.ID, cwd: t.Cwd, globs: t.Own, changed: t.Changed})
	}
	return owners
}
