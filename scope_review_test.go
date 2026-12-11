package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const unresolvableBase = "0123456789abcdef0123456789abcdef01234567"

// Finding 1: an excluded nested worktree must not be committed as a gitlink.
func TestScopeExcludedWorktreeNotCommitted(t *testing.T) {
	scopeEnv(t)
	repo := t.TempDir()
	scopeRepo(t, repo)
	a := filepath.Join(t.TempDir(), "a")
	git(t, repo, "worktree", "add", "-q", "-b", "orch/a", a)
	nested := filepath.Join(a, "nested")
	git(t, repo, "worktree", "add", "-q", "-b", "orch/nested", nested)
	other := scopeRun(t)
	withRun(other.ID, func(r *Run) error {
		r.Workers = append(r.Workers, &Worker{Name: "nested", Cwd: nested, Worktree: nested, Branch: "orch/nested", WorktreeBase: repo, Status: "closed"})
		return nil
	})
	// orch do completion path: the changed list handed to the commit step excludes it.
	changed, bad, err := completionChanges(a, a, "none", time.Time{}, nil, []string{"owned.txt"})
	if err != nil || len(bad) != 0 {
		t.Fatalf("bad=%v err=%v", bad, err)
	}
	for _, f := range changed {
		if strings.HasPrefix(f, "nested") {
			t.Fatalf("excluded worktree in changed list: %v", changed)
		}
	}
	r := scopeRun(t)
	addScopeWorker(t, r.ID, &Worker{Name: "a", Role: "produce", Cwd: a, Worktree: a, Branch: "orch/a", WorktreeBase: repo, Status: "closed", Prompted: time.Now()}, "- base commit: none\n- Owned files (glob): owned.txt\n")
	out, st, err := collectWorker(r.ID, "a")
	if err != nil || st != "done" {
		t.Fatalf("st=%s err=%v out=%s", st, err, out)
	}
	if ls := strings.TrimSpace(git(t, a, "ls-files", "-s", "--", "nested")); ls != "" {
		t.Fatalf("nested worktree committed: %s", ls)
	}
}

// Finding 2: a stale worktree record never hides a plain directory.
func TestScopeStaleWorktreeRecordDoesNotHideDirectory(t *testing.T) {
	scopeEnv(t)
	repo := t.TempDir()
	scopeRepo(t, repo)
	old := filepath.Join(repo, "old")
	git(t, repo, "worktree", "add", "-q", "-b", "orch/old", old)
	other := scopeRun(t)
	withRun(other.ID, func(r *Run) error {
		r.Workers = append(r.Workers, &Worker{Name: "old", Cwd: old, Worktree: old, Branch: "orch/old", WorktreeBase: repo, Status: "closed"})
		return nil
	})
	git(t, repo, "worktree", "remove", old)
	os.MkdirAll(old, 0700)
	os.WriteFile(filepath.Join(old, "outside"), []byte("x"), 0600)
	r := scopeRun(t)
	addScopeWorker(t, r.ID, &Worker{Name: "p", Role: "produce", Cwd: repo, Status: "closed", Prompted: time.Now()}, "- base commit: none\n- Owned files (glob): owned.txt\n")
	out, st, _ := collectWorker(r.ID, "p")
	got, _ := loadRun(r.ID)
	if st != "failed" || got.worker("p").FailCause != FailScopeViolation {
		t.Fatalf("st=%s out=%s", st, out)
	}
}

// Finding 3: a candidate writing in another repository never absorbs a violation.
func TestScopeAttributionRequiresSameRepository(t *testing.T) {
	scopeEnv(t)
	a := t.TempDir()
	scopeRepo(t, a)
	b := t.TempDir()
	scopeRepo(t, b)
	r := scopeRun(t)
	now := time.Now()
	withRun(r.ID, func(r *Run) error {
		r.Tasks = append(r.Tasks, &Task{ID: "task-1", Run: r.ID, Kind: "do", Status: "running", Cwd: b, WorktreeBase: a, Own: []string{filepath.Join(a, "extra.txt")}, Started: now.Add(-time.Hour), Heartbeat: now})
		return nil
	})
	os.WriteFile(filepath.Join(a, "extra.txt"), []byte("x"), 0600)
	addScopeWorker(t, r.ID, &Worker{Name: "p", Role: "produce", Cwd: a, Status: "closed", Prompted: now.Add(-time.Minute)}, "- base commit: none\n- Owned files (glob): owned.txt\n")
	out, st, _ := collectWorker(r.ID, "p")
	if st != "failed" || strings.Contains(out, "owned by another worker or task active in the same checkout") {
		t.Fatalf("st=%s out=%s", st, out)
	}
}

// Findings 4, 5, 6: attribution needs a real interval overlap.
func TestScopeAttributionRequiresIntervalOverlap(t *testing.T) {
	type fixture struct {
		pane      *Worker
		task      *Task
		prompted  time.Duration // producer prompted this long ago; 0 leaves it zero
		started   time.Duration // producer started this long ago
		closed    time.Duration // producer closed this long ago; 0 leaves it open
		attribute bool
	}
	h := time.Hour
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for name, tc := range map[string]fixture{
		"pane-started-after-close": {pane: &Worker{Started: ago(2 * h)}, prompted: 4 * h, closed: 3 * h},
		"pane-closed-before-start": {pane: &Worker{Started: ago(6 * h), Closed: ago(5 * h)}, started: 4 * h, closed: 3 * h},
		"task-registered-after":    {task: &Task{Status: "running", Pid: os.Getpid(), Started: ago(2 * h), Heartbeat: now}, prompted: 4 * h, closed: 3 * h},
		"task-stale-running":       {task: &Task{Status: "running", Heartbeat: ago(72 * h)}, prompted: 4 * h},
		"later-finished-no-change": {task: &Task{Status: "done", Started: ago(2 * time.Second), Finished: ago(time.Second)}, prompted: 4 * time.Second},
		"task-short-overlapping":   {task: &Task{Status: "done", Started: ago(3 * time.Second), Finished: ago(500 * time.Millisecond), DurationMS: 2500, Heartbeat: ago(3 * time.Second)}, prompted: 2 * time.Second, attribute: true},
		"pane-concurrent":          {pane: &Worker{Status: "prompted", Started: ago(2 * time.Minute)}, prompted: time.Minute, attribute: true},
	} {
		t.Run(name, func(t *testing.T) {
			scopeEnv(t)
			cwd := t.TempDir()
			scopeRepo(t, cwd)
			r := scopeRun(t)
			if tc.pane != nil {
				tc.pane.Name, tc.pane.Role, tc.pane.Cwd = "o", "produce", cwd
				addScopeWorker(t, r.ID, tc.pane, "- base commit: none\n- Owned files (glob): extra.txt\n")
			}
			if tc.task != nil {
				tc.task.ID, tc.task.Run, tc.task.Kind, tc.task.Cwd, tc.task.Own = "task-1", r.ID, "do", cwd, []string{"extra.txt"}
				withRun(r.ID, func(r *Run) error { r.Tasks = append(r.Tasks, tc.task); return nil })
			}
			os.WriteFile(filepath.Join(cwd, "extra.txt"), []byte("x"), 0600)
			w := &Worker{Name: "p", Role: "produce", Cwd: cwd, Status: "closed"}
			if tc.prompted > 0 {
				w.Prompted = ago(tc.prompted)
			}
			if tc.started > 0 {
				w.Started = ago(tc.started)
			}
			if tc.closed > 0 {
				w.Closed = ago(tc.closed)
			}
			addScopeWorker(t, r.ID, w, "- base commit: none\n- Owned files (glob): owned.txt\n")
			out, st, _ := collectWorker(r.ID, "p")
			attributed := strings.Contains(out, "owned by another worker or task active in the same checkout")
			if attributed != tc.attribute || (tc.attribute && st != "done") || (!tc.attribute && st != "failed") {
				t.Fatalf("st=%s attributed=%v out=%s", st, attributed, out)
			}
		})
	}
}

func dagBaseFixture(t *testing.T, node string) *Run {
	t.Helper()
	r := dagRunFixture(t, "nodes:\n  - "+node+"\n")
	body := strings.Replace(contractTemplate(r, "n", roleProduce, "codex-high-m"), "<hash or none>", unresolvableBase, 1)
	os.WriteFile(r.contractPath("n"), []byte(body), 0600)
	return r
}

// Finding 7: DAG base validation uses the directory the node runs in.
func TestDagBaseValidationUsesNodeDirectory(t *testing.T) {
	for _, mode := range []string{"default", "worktree"} {
		t.Run(mode, func(t *testing.T) {
			repo := t.TempDir()
			scopeRepo(t, repo)
			node := "{name: n, model: codex-high-m, role: produce, reason: exercise DAG behavior}"
			if mode == "default" {
				t.Chdir(repo)
			} else {
				t.Chdir(t.TempDir())
				node = "{name: n, model: codex-high-m, role: produce, reason: exercise DAG behavior, worktree: " + repo + "}"
			}
			r := dagBaseFixture(t, node)
			d, err := loadDag(r)
			if err != nil {
				t.Fatal(err)
			}
			if errs := strings.Join(validateDag(r, d), "\n"); !strings.Contains(errs, "does not resolve to a commit") {
				t.Fatalf("errs=%q", errs)
			}
		})
	}
}

// Finding 8: a node that already started is not blocked by its base.
func TestDagBaseValidationSkipsStartedNodes(t *testing.T) {
	repo := t.TempDir()
	scopeRepo(t, repo)
	r := dagBaseFixture(t, "{name: n, model: codex-high-m, role: produce, reason: exercise DAG behavior, cwd: "+repo+"}")
	d, err := loadDag(r)
	if err != nil {
		t.Fatal(err)
	}
	if errs := strings.Join(validateDag(r, d), "\n"); !strings.Contains(errs, "does not resolve to a commit") {
		t.Fatalf("unstarted node not checked: %q", errs)
	}
	for _, status := range []string{"done", "running"} {
		saved := map[string]*dagNodeState{"n": {Status: status, Started: time.Now()}}
		if errs := validateDagWithSavedNodes(r, d, saved); len(errs) != 0 {
			t.Fatalf("%s: %v", status, errs)
		}
	}
}
