package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// orchWorktreeDirs returns the canonical directories of every worktree orch recorded
// (workers and tasks with a branch) across all runs, with the branches recorded for each.
func orchWorktreeDirs() map[string][]string {
	out := map[string][]string{}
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
			out[d] = append(out[d], *e.Branch)
		}
	}
	return out
}

// liveWorktree reports whether dir is still a checkout root with one of the recorded
// branches checked out. A stale record must never hide a plain directory.
func liveWorktree(dir string, branches []string) bool {
	top, err := gitOutput(dir, "rev-parse", "--show-toplevel")
	if err != nil || canonicalPath(strings.TrimSpace(top)) != dir {
		return false
	}
	head, err := gitOutput(dir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return false
	}
	return slices.Contains(branches, strings.TrimSpace(head))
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

// splitOrchWorktrees separates out-of-scope paths (relative to root) that equal or lie under
// a live orch-recorded worktree from the rest. A worktree that is the checked root, or
// contains it, is never used.
func splitOrchWorktrees(root string, bad []string) (excluded map[string]bool, rest []string) {
	if len(bad) == 0 {
		return nil, bad
	}
	root = canonicalPath(root)
	dirs := orchWorktreeDirs()
	live := map[string]bool{}
	isLive := func(d string) bool {
		v, ok := live[d]
		if !ok {
			v = liveWorktree(d, dirs[d])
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
	label string
	cwd   string
	globs []string
}

// attributeScopeViolations splits out-of-scope paths of a shared-checkout pane worker into
// paths owned by another worker or task active in the same checkout at an overlapping time,
// and the rest. Worktree workers get no attribution.
func attributeScopeViolations(runID string, w *Worker, root string, bad []string, now time.Time) (map[string]string, []string) {
	if len(bad) == 0 || w.Branch != "" {
		return nil, bad
	}
	root = canonicalPath(root)
	owners := concurrentOwners(runID, w, root, now)
	attributed := map[string]string{}
	var rest []string
	for _, f := range bad {
		label := ""
		for _, o := range owners {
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

// taskSpan is when a task may have written. An open task counts as open only while alive;
// otherwise it ends at Finished, Started plus duration, or its last heartbeat plus one beat.
func taskSpan(t *Task, now time.Time) span {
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
	case t.Status == "running" || t.Status == "pending":
		if taskDead(t) == "" {
			return span{start, now, true}
		}
		return lastBeat()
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
				owners = append(owners, scopeOwner{r.ID + "/" + o.Name, o.Cwd, globs})
			}
		}
		for _, t := range r.Tasks {
			if t == nil || t.Branch != "" || t.Cwd == "" || len(t.Own) == 0 {
				continue
			}
			if !mine.overlaps(taskSpan(t, now)) || !sameRepo(t.Cwd) {
				continue
			}
			owners = append(owners, scopeOwner{r.ID + "/" + t.ID, t.Cwd, t.Own})
		}
	}
	return owners
}
