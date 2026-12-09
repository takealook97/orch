package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDiskGCWorktreeCleanupPolicy(t *testing.T) {
	first, root, _ := worktreeFixture(t)
	t.Setenv("ORCH_RETENTION_DAYS", "7")
	t.Setenv("ORCH_AUTO_PRUNE", "0")
	stubPaneAlive(t, func(id string) (bool, error) {
		t.Fatalf("disk GC looked up pane %q", id)
		return false, nil
	})

	now := time.Now()
	other := pruneRun(t, "unrelated", now.Add(-30*24*time.Hour))
	for _, name := range []string{"closed-auto", "active", "explicit", "user-checkout", "possibly-live-pane", "cross-run-pane", "live-task", "unknown-task", "ignored-secret", "done-task"} {
		r := first
		if name != "closed-auto" {
			var err error
			r, err = createRun(name, "light", "", "")
			if err != nil {
				t.Fatal(err)
			}
		}
		w := fixtureWorktree(t, r, root, name)
		fixtureCommit(t, r, w, name+".txt", name)
		git(t, root, "merge", "--no-ff", "--no-edit", w.Branch)
		if name != "active" {
			r.Status = "closed"
		}
		switch name {
		case "explicit":
			w.WorktreeAuto = false
		case "user-checkout":
			w.Branch = ""
		case "possibly-live-pane":
			w.Pane, w.Status = "unverified-pane", "prompted"
		case "cross-run-pane":
			active, err := createRun("attached writer", "light", "", "")
			if err != nil {
				t.Fatal(err)
			}
			active.Workers = []*Worker{{Name: "writer", Role: "produce", Pane: "pane", Status: "prompted", Cwd: w.Worktree}}
			saveFixture(t, active)
		case "ignored-secret":
			prunePut(t, filepath.Join(root, ".git", "info", "exclude"), ".env\n")
			putFile(t, w.Worktree, ".env", "secret")
		case "live-task", "unknown-task", "done-task":
			task := &Task{
				ID: "task-1", Run: r.ID, Dir: taskPath(r.ID, "task-1"), Kind: "do",
				Status: "running", Pid: os.Getpid(), Cwd: w.Worktree,
				Worktree: w.Worktree, Branch: w.Branch, WorktreeBase: root, WorktreeAuto: true,
			}
			if name == "done-task" {
				task.Status = "done"
			}
			if err := os.MkdirAll(task.Dir, 0700); err != nil {
				t.Fatal(err)
			}
			if name != "unknown-task" {
				if err := writeTask(task); err != nil {
					t.Fatal(err)
				}
			}
			r.Workers, r.Tasks = nil, []*Task{task}
		}
		saveFixture(t, r)
	}

	var out, stderr bytes.Buffer
	if code := run([]string{"gc", "--disk"}, nil, &out, &stderr); code != 0 {
		t.Fatalf("gc --disk exit %d: %s\n%s", code, out.String(), stderr.String())
	}
	for _, name := range []string{"active", "explicit", "user-checkout", "possibly-live-pane", "cross-run-pane", "live-task", "unknown-task", "ignored-secret"} {
		pruneExists(t, filepath.Join(filepath.Dir(root), name), true)
	}
	for _, name := range []string{"closed-auto", "done-task"} {
		pruneExists(t, filepath.Join(filepath.Dir(root), name), false)
	}
	report := out.String()
	for _, expected := range []string{"removed:", "writer live or unverified", "missing task.json", "ignored content", "run compacted"} {
		if !strings.Contains(report, expected) {
			t.Fatalf("missing %q in %s", expected, report)
		}
	}
	pruneExists(t, filepath.Join(other.dir(), "evidence", "blob.bin"), false)
	if got := mustLoad(t, first.ID).worker("closed-auto"); got.Worktree != "" || !got.Merged {
		t.Fatalf("worktree cleanup was not persisted: %+v", got)
	}
	runs, err := allRuns()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if len(r.Tasks) == 0 || r.Tasks[0].Status != "done" {
			continue
		}
		task, err := readTask(r.ID, r.Tasks[0].ID)
		if err != nil || task.Worktree != "" || !task.Merged || !reflect.DeepEqual(task, r.Tasks[0]) {
			t.Fatalf("task cleanup was not persisted: %+v %v", task, err)
		}
		return
	}
	t.Fatal("cleaned task lost from run metadata")
}

func TestDiskGCWorktreeCleanupMissingPath(t *testing.T) {
	r, root, _ := worktreeFixture(t)
	t.Setenv("ORCH_RETENTION_DAYS", "7")
	registered := fixtureWorktree(t, r, root, "registered")
	if err := os.RemoveAll(registered.Worktree); err != nil {
		t.Fatal(err)
	}
	branchOnly := fixtureWorktree(t, r, root, "branch-only")
	git(t, root, "worktree", "remove", branchOnly.Worktree)
	branchOnly.Worktree = ""
	r.Status = "closed"
	saveFixture(t, r)

	report, _ := pruneDisk(time.Now())
	if runHoldsWorktree(mustLoad(t, r.ID)) {
		t.Fatal("worktree state still retained", report)
	}
	if entry, err := worktreeRegistration(root, registered.Worktree); err != nil || entry != "" {
		t.Fatal("stale registration", entry, err)
	}
}

func TestDiskGCWorktreeCleanupKeepsTerminalTaskChildGroup(t *testing.T) {
	r, root, _ := worktreeFixture(t)
	w := fixtureWorktree(t, r, root, "impl")
	task := cleanupFixtureTask(t, r, w)
	task.Status = "done"
	current := *task
	current.Pgid = cleanupFixtureProcess(t, true)
	current.Heartbeat = time.Now().UTC()
	if err := writeTask(&current); err != nil {
		t.Fatal(err)
	}
	r.Status = "closed"
	saveFixture(t, r)

	report, _ := pruneDisk(time.Now())
	if !strings.Contains(strings.Join(report, "\n"), "writer live or unverified") {
		t.Fatal(report)
	}
	pruneExists(t, w.Worktree, true)
	git(t, root, "show-ref", "--verify", "refs/heads/"+w.Branch)
	got, err := readTask(r.ID, task.ID)
	if err != nil || !reflect.DeepEqual(got, &current) {
		t.Fatalf("task metadata changed: got %+v, want %+v (%v)", got, &current, err)
	}
}

func TestDiskGCWorktreeCleanupPreservesTaskUpdateDuringSweep(t *testing.T) {
	r, root, _ := worktreeFixture(t)
	w := fixtureWorktree(t, r, root, "impl")
	recorded := cleanupFixtureTask(t, r, w)
	recorded.Merged = false
	if err := writeTask(recorded); err != nil {
		t.Fatal(err)
	}
	r.Status = "closed"
	saveFixture(t, r)

	runner := *recorded
	runner.Status = "done"
	runner.Note = "updated during sweep"
	runner.Heartbeat = time.Now().UTC()
	runner.DurationMS = 123
	runner.Finished = time.Now().UTC() // saveTask stamps Finished only when it is zero
	want := runner
	want.Worktree, want.Merged = "", true
	home, err := resolvedOrchHome()
	if err != nil {
		t.Fatal(err)
	}
	saved := make(chan error, 1)
	started, observed := false, false
	report := sweepDiskRunWorktrees(home, r.ID, func(dir string) error {
		if dir != recorded.Worktree || started {
			return fmt.Errorf("unexpected writer check for %q", dir)
		}
		started = true
		go func() { saved <- saveTask(&runner) }()

		// The sweep holds the run lock here. Wait for saveTask's write
		// before letting the sweep clear the worktree bookkeeping.
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		for {
			current, err := readTask(r.ID, recorded.ID)
			if err == nil && current.Status == want.Status && current.Note == want.Note {
				observed = true
				return nil
			}
			select {
			case <-ticker.C:
			case <-deadline.C:
				return fmt.Errorf("runner task.json update did not become visible")
			}
		}
	})
	if !started {
		t.Fatal("writer check did not run", report)
	}
	select {
	case err := <-saved:
		if err != nil {
			t.Fatal("saveTask:", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("saveTask did not finish after sweep released the run lock")
	}
	if !observed {
		t.Fatal("runner update was not visible during the sweep", report)
	}
	pruneExists(t, w.Worktree, false)

	got, err := readTask(r.ID, recorded.ID)
	if err != nil || !reflect.DeepEqual(got, &want) {
		t.Errorf("task.json: got %+v, want %+v (%v)", got, &want, err)
	}
	if got := mustLoad(t, r.ID).Tasks[0]; !reflect.DeepEqual(got, &want) {
		t.Errorf("run.json: got %+v, want %+v", got, &want)
	}
	if !reflect.DeepEqual(&runner, &want) {
		t.Errorf("caller: got %+v, want %+v", &runner, &want)
	}
}
