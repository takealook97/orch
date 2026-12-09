package main

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// orchWorktreeDirs returns the canonical directories of every worktree orch recorded
// (workers and tasks with a branch) across all runs.
func orchWorktreeDirs() map[string]bool {
	out := map[string]bool{}
	runs, err := allRuns()
	if err != nil {
		return out
	}
	for _, r := range runs {
		for _, e := range worktreeEntries(r) {
			if *e.Dir == "" || *e.Branch == "" {
				continue
			}
			out[canonicalPath(*e.Dir)] = true
		}
	}
	return out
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

// dropOrchWorktrees removes out-of-scope paths (relative to root) that equal or lie under an
// orch-recorded worktree. A worktree that is the checked root, or contains it, is never used.
func dropOrchWorktrees(root string, bad []string) []string {
	if len(bad) == 0 {
		return bad
	}
	root = canonicalPath(root)
	var dirs []string
	for d := range orchWorktreeDirs() {
		if !underDir(root, d) {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 {
		return bad
	}
	var out []string
	for _, f := range bad {
		abs := filepath.Join(root, strings.TrimSuffix(f, "/"))
		owned := false
		for _, d := range dirs {
			if underDir(abs, d) {
				owned = true
				break
			}
		}
		if !owned {
			out = append(out, f)
		}
	}
	return out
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

func concurrentOwners(runID string, w *Worker, root string, now time.Time) []scopeOwner {
	runs, err := allRuns()
	if err != nil {
		return nil
	}
	var owners []scopeOwner
	for _, r := range runs {
		for _, o := range r.Workers {
			if o == nil || (r.ID == runID && o.Name == w.Name) || o.Branch != "" || o.Contract == "" || o.Cwd == "" {
				continue
			}
			if o.Started.IsZero() || !o.Started.Before(now) || (!o.Closed.IsZero() && !o.Closed.After(w.Prompted)) {
				continue
			}
			body, err := os.ReadFile(o.Contract)
			if err != nil {
				continue
			}
			oroot, err := workerScopeRepository(o, string(body))
			if err != nil || canonicalPath(oroot) != root {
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
			open := t.Status == "running" || t.Status == "pending"
			if !open && !t.Heartbeat.After(w.Prompted) {
				continue
			}
			troot := t.WorktreeBase
			if troot == "" {
				troot = repoRoot(t.Cwd)
			}
			if canonicalPath(troot) != root {
				continue
			}
			owners = append(owners, scopeOwner{r.ID + "/" + t.ID, t.Cwd, t.Own})
		}
	}
	return owners
}
