package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// worktreeScopeWorker sets up a worktree worker with an optional out-of-scope commit.
func worktreeScopeWorker(t *testing.T, workerCommitted bool) (*Run, string, time.Time) {
	t.Helper()
	scopeEnv(t)
	src := t.TempDir()
	base := scopeRepo(t, src)
	r := scopeRun(t)
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, src, "worktree", "add", "-q", "-b", "orch/a", wt)
	started := time.Now().Add(-10 * time.Minute)
	if workerCommitted {
		putFile(t, wt, "extra.txt", "worker change")
		git(t, wt, "add", "--", "extra.txt")
		git(t, wt, "commit", "-qm", "extra")
	}
	w := &Worker{Name: "a", Role: roleProduce, Cwd: wt, Worktree: wt, Branch: "orch/a", WorktreeBase: src, StartHead: base, Committed: workerCommitted,
		Status: "closed", Started: started, Prompted: started, Closed: started.Add(time.Minute)}
	addScopeWorker(t, r.ID, w, "- base commit: "+base+"\n- Owned files (glob): owned.txt\n")
	return r, wt, started
}

func TestCollectAttributesLaterFinishedTaskInWorktree(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "uncommitted"
		if committed {
			name = "committed"
		}
		t.Run(name, func(t *testing.T) {
			r, wt, started := worktreeScopeWorker(t, false)
			task := &Task{ID: "task-2", Run: r.ID, Kind: "do", Status: "done", Cwd: wt,
				Own: []string{"extra.txt"}, Dir: t.TempDir(), StartHead: strings.TrimSpace(git(t, wt, "rev-parse", "HEAD")),
				Started: started.Add(2 * time.Minute), Finished: started.Add(5 * time.Minute)}
			putFile(t, wt, "extra.txt", "task change")
			if committed {
				git(t, wt, "add", "--", "extra.txt")
				git(t, wt, "commit", "-qm", "extra")
			}
			if err := captureTaskChanges(task); err != nil {
				t.Fatal(err)
			}
			recordLaterScopeTask(t, r, task)
			putFile(t, wt, "owned.txt", "worker change")

			out, st, err := collectWorker(r.ID, "a")
			if err != nil || st != "done" || !strings.Contains(out, "extra.txt ("+r.ID+"/task-2)") {
				t.Fatalf("st=%s err=%v out=%s", st, err, out)
			}
			if got := git(t, wt, "show", "--format=", "--name-only", "HEAD"); strings.TrimSpace(got) != "owned.txt" {
				t.Fatalf("worker committed unexpected paths: %q", got)
			}
		})
	}
}

func TestCollectLaterTaskOwnershipWithoutChangeIsViolation(t *testing.T) {
	r, wt, started := worktreeScopeWorker(t, true)
	task := &Task{ID: "task-2", Run: r.ID, Kind: "do", Status: "done", Cwd: wt,
		Own: []string{"*.txt"}, Dir: t.TempDir(), StartHead: strings.TrimSpace(git(t, wt, "rev-parse", "HEAD")),
		Started: started.Add(2 * time.Minute), Finished: started.Add(5 * time.Minute)}
	if err := captureTaskChanges(task); err != nil {
		t.Fatal(err)
	}
	recordLaterScopeTask(t, r, task)

	out, st, err := collectWorker(r.ID, "a")
	if err != nil || st != "failed" || !strings.Contains(out, "change outside owned files extra.txt") {
		t.Fatalf("st=%s err=%v out=%s", st, err, out)
	}
}

func recordLaterScopeTask(t *testing.T, r *Run, task *Task) {
	t.Helper()
	if err := withRun(r.ID, func(r *Run) error {
		r.Tasks = append(r.Tasks, task)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCollectTaskBeforeWorkerNotAttributed(t *testing.T) {
	r, wt, started := worktreeScopeWorker(t, true)
	withRun(r.ID, func(r *Run) error {
		r.Tasks = append(r.Tasks, &Task{ID: "task-1", Run: r.ID, Status: "done", Cwd: wt, Own: []string{"extra.txt"}, Changed: []string{"extra.txt"},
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
	r, wt, _ := worktreeScopeWorker(t, true)
	git(t, wt, "config", "status.showUntrackedFiles", "no")
	if err := os.WriteFile(filepath.Join(wt, "loose.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	out, st, _ := collectWorker(r.ID, "a")
	if st != "failed" || !strings.Contains(out, "worktree left uncommitted") {
		t.Fatalf("st=%s out=%s", st, out)
	}
}
