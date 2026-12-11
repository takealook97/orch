package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// worktreeScopeWorker sets up a committed worktree worker that changed extra.txt, outside its owned files.
func worktreeScopeWorker(t *testing.T) (*Run, string, time.Time) {
	t.Helper()
	scopeEnv(t)
	src := t.TempDir()
	base := scopeRepo(t, src)
	r := scopeRun(t)
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, src, "worktree", "add", "-q", "-b", "orch/a", wt)
	started := time.Now().Add(-10 * time.Minute)
	if err := os.WriteFile(filepath.Join(wt, "extra.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, wt, "add", ".")
	git(t, wt, "commit", "-qm", "extra")
	w := &Worker{Name: "a", Role: roleProduce, Cwd: wt, Worktree: wt, Branch: "orch/a", WorktreeBase: src, StartHead: base, Committed: true,
		Status: "closed", Started: started, Prompted: started, Closed: started.Add(time.Minute)}
	addScopeWorker(t, r.ID, w, "- base commit: "+base+"\n- Owned files (glob): owned.txt\n")
	return r, wt, started
}

func TestCollectAttributesLaterFinishedTaskInWorktree(t *testing.T) {
	r, wt, started := worktreeScopeWorker(t)
	withRun(r.ID, func(r *Run) error {
		r.Tasks = append(r.Tasks, &Task{ID: "task-2", Run: r.ID, Status: "done", Cwd: wt, Own: []string{"extra.txt"},
			Started: started.Add(2 * time.Minute), Finished: started.Add(5 * time.Minute)})
		return nil
	})
	out, st, err := collectWorker(r.ID, "a")
	if err != nil || st != "done" || !strings.Contains(out, "extra.txt ("+r.ID+"/task-2)") {
		t.Fatalf("st=%s err=%v out=%s", st, err, out)
	}
}

func TestCollectTaskBeforeWorkerNotAttributed(t *testing.T) {
	r, wt, started := worktreeScopeWorker(t)
	withRun(r.ID, func(r *Run) error {
		r.Tasks = append(r.Tasks, &Task{ID: "task-1", Run: r.ID, Status: "done", Cwd: wt, Own: []string{"extra.txt"},
			Started: started.Add(-5 * time.Minute), Finished: started.Add(-time.Minute)})
		return nil
	})
	out, st, _ := collectWorker(r.ID, "a")
	if st != "failed" || strings.Contains(out, "task-1") {
		t.Fatalf("st=%s out=%s", st, out)
	}
	// The worktree is clean with the commit kept, so collect must not call it uncommitted.
	if strings.Contains(out, "worktree left uncommitted") || !strings.Contains(out, "worktree has no uncommitted changes") {
		t.Fatalf("clean worktree reported as uncommitted: %s", out)
	}
}

func TestCollectDirtyWorktreeReportedUncommitted(t *testing.T) {
	r, wt, _ := worktreeScopeWorker(t)
	if err := os.WriteFile(filepath.Join(wt, "loose.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	out, st, _ := collectWorker(r.ID, "a")
	if st != "failed" || !strings.Contains(out, "worktree left uncommitted") {
		t.Fatalf("st=%s out=%s", st, out)
	}
}
