package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Reap the child before returning its PID as a known-dead runner.
func cleanupFixtureProcess(t *testing.T, live bool) int {
	t.Helper()
	name, args := "true", []string(nil)
	if live {
		name, args = "sleep", []string{"300"}
	}
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if live {
		t.Cleanup(func() {
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
				t.Error(err)
			}
			_ = cmd.Wait()
		})
	} else if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	return pid
}

func cleanupFixtureTask(t *testing.T, r *Run, w *Worker) *Task {
	t.Helper()
	task := &Task{
		ID: "task-1", Run: r.ID, Dir: taskPath(r.ID, "task-1"), Kind: "do",
		Status: "running", Pid: cleanupFixtureProcess(t, false),
		Cwd: w.Worktree, Worktree: w.Worktree, Branch: w.Branch,
		WorktreeBase: w.WorktreeBase, WorktreeAuto: true, Merged: true,
	}
	if err := os.MkdirAll(task.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	r.Workers, r.Tasks = nil, []*Task{task}
	saveFixture(t, r)
	return task
}

func TestCloseRunMissingWorktreeWorker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing bool
		closed  bool
	}{
		{name: "closed and missing", missing: true, closed: true},
		{name: "closed and present", closed: true},
		{name: "unverified and missing", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, root, _ := worktreeFixture(t)
			w := &Worker{
				Name: "impl", Status: "failed", Terminal: "retained-terminal",
				Worktree: filepath.Join(root, "worker"), Branch: "orch/missing",
				WorktreeBase: root, WorktreeAuto: true,
			}
			w.Cwd = w.Worktree
			if tc.closed {
				w.Closed = time.Now()
			}
			if !tc.missing {
				if err := os.Mkdir(w.Worktree, 0700); err != nil {
					t.Fatal(err)
				}
			}
			r.Workers = []*Worker{w}
			saveFixture(t, r)

			notes, err := closeRun(r.ID, true)
			fresh := mustLoad(t, r.ID)
			if tc.missing && tc.closed {
				if err != nil || fresh.Status != "closed" || fresh.EndRequested || fresh.worker(w.Name).Worktree != "" {
					t.Fatalf("expected closed run and cleared worktree, got status=%s end_requested=%t worker=%+v: %v %v",
						fresh.Status, fresh.EndRequested, fresh.worker(w.Name), notes, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "writer live or unverified") ||
				fresh.Status != "active" || !fresh.EndRequested || fresh.worker(w.Name).Worktree != w.Worktree {
				t.Fatalf("expected deferred cleanup, got status=%s end_requested=%t worker=%+v: %v %v",
					fresh.Status, fresh.EndRequested, fresh.worker(w.Name), notes, err)
			}
		})
	}
}

func TestCloseRunKeepsUnverifiedMissingWorktreeTask(t *testing.T) {
	for _, state := range []string{"running", "done", "missing", "corrupt", "inconsistent"} {
		t.Run(state, func(t *testing.T) {
			r, root, _ := worktreeFixture(t)
			w := fixtureWorktree(t, r, root, "impl")
			task := cleanupFixtureTask(t, r, w)
			current := *task
			path := filepath.Join(task.Dir, "task.json")
			switch state {
			case "running", "done":
				current.Status = state
				current.Pgid = cleanupFixtureProcess(t, true)
				current.Heartbeat = time.Now().UTC()
				if !groupAlive(current.Pgid) {
					t.Fatal("child process group is gone")
				}
			case "missing", "corrupt", "inconsistent":
				task.Status = "done"
				saveFixture(t, r)
				current = *task
				if state == "inconsistent" {
					current.Branch = "unrelated"
				}
			}
			switch state {
			case "missing":
			case "corrupt":
				putFile(t, task.Dir, "task.json", "{")
			default:
				if err := writeTask(&current); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Rename(w.Worktree, w.Worktree+"-saved"); err != nil {
				t.Fatal(err)
			}

			notes, err := closeRun(r.ID, true)
			if err == nil || !strings.Contains(err.Error(), "writer live or unverified") {
				t.Errorf("expected deferred cleanup: %v %v", notes, err)
			}
			if fresh := mustLoad(t, r.ID); fresh.Status != "active" || fresh.Tasks[0].Worktree != w.Worktree {
				t.Errorf("run lost the worktree record: status=%s task=%+v", fresh.Status, fresh.Tasks[0])
			}
			switch state {
			case "missing":
				pruneExists(t, path, false)
			case "corrupt":
				got, err := os.ReadFile(path)
				if err != nil || string(got) != "{" {
					t.Errorf("corrupt metadata changed: %q %v", got, err)
				}
			default:
				got, err := readTask(r.ID, task.ID)
				if err != nil || !reflect.DeepEqual(got, &current) {
					t.Errorf("task metadata changed: got %+v, want %+v (%v)", got, &current, err)
				}
			}
			if reg, err := worktreeRegistration(root, w.Worktree); err != nil || reg == "" {
				t.Errorf("registration lost: %q %v", reg, err)
			}
			git(t, root, "show-ref", "--verify", "refs/heads/"+w.Branch)
		})
	}
}

func TestMissingWorktreeRegistrationBranchMismatch(t *testing.T) {
	for _, mode := range []string{"run-end", "disk-gc", "stale-close-then-disk-gc"} {
		t.Run(mode, func(t *testing.T) {
			r, root, _ := worktreeFixture(t)
			w := fixtureWorktree(t, r, root, "impl")
			if mode == "stale-close-then-disk-gc" {
				fixtureCommit(t, r, w, "impl.txt", "merged work")
				git(t, root, "merge", "--no-ff", "--no-edit", w.Branch)
			}
			git(t, w.Worktree, "switch", "-c", "unrelated")
			if err := os.Rename(w.Worktree, w.Worktree+"-saved"); err != nil {
				t.Fatal(err)
			}
			before, err := worktreeRegistration(root, w.Worktree)
			if err != nil || !strings.Contains(before, "branch refs/heads/unrelated") {
				t.Fatal(before, err)
			}
			var notes []string
			if mode == "run-end" {
				notes, err = closeRun(r.ID, true)
				if err != nil {
					t.Fatal(notes, err)
				}
			} else {
				now := time.Now()
				if mode == "stale-close-then-disk-gc" {
					w.Status = "closed"
					saveFixture(t, r)
					pruneMtime(t, filepath.Join(r.dir(), "run.json"), now.Add(-10*24*time.Hour))
					closure, closed, err := closeStaleRun(r, now, 7*24*time.Hour)
					if err != nil || !closed {
						t.Fatal(closure, closed, err)
					}
				} else {
					r.Status = "closed"
					saveFixture(t, r)
				}
				notes, _ = pruneDisk(now)
			}
			got := mustLoad(t, r.ID).worker(w.Name)
			if !strings.Contains(strings.Join(notes, "\n"), "branch mismatch") ||
				got.Worktree != w.Worktree || got.Merged != w.Merged {
				t.Errorf("branch mismatch was not retained: %v %+v", notes, got)
			}
			if reg, err := worktreeRegistration(root, w.Worktree); err != nil || reg != before {
				t.Errorf("registration changed: %q %v", reg, err)
			}
			git(t, root, "show-ref", "--verify", "refs/heads/"+w.Branch)
			git(t, root, "show-ref", "--verify", "refs/heads/unrelated")
		})
	}
}

func TestUpdateWorktreeEntryPreservesLatestTaskMetadata(t *testing.T) {
	r, root, _ := worktreeFixture(t)
	w := fixtureWorktree(t, r, root, "impl")
	recorded := cleanupFixtureTask(t, r, w)
	recorded.Merged = false
	saveFixture(t, r)

	current := *recorded
	current.Pid = os.Getpid()
	current.Pgid = cleanupFixtureProcess(t, true)
	current.Heartbeat = time.Now().UTC()
	current.Status = "done"
	current.Note = "latest task state"
	if err := writeTask(&current); err != nil {
		t.Fatal(err)
	}
	entry := worktreeEntries(mustLoad(t, r.ID))[0]
	*entry.Merged = true
	if err := updateWorktreeEntry(r.ID, entry); err != nil {
		t.Fatal(err)
	}
	current.Merged = true
	got, err := readTask(r.ID, recorded.ID)
	if err != nil || !reflect.DeepEqual(got, &current) {
		t.Fatalf("task metadata changed: got %+v, want %+v (%v)", got, &current, err)
	}
	if !mustLoad(t, r.ID).Tasks[0].Merged {
		t.Fatal("run worktree bookkeeping was not updated")
	}
}

func TestRunEndPatchesOnlyTaskWorktreeBookkeeping(t *testing.T) {
	r, root, _ := worktreeFixture(t)
	w := fixtureWorktree(t, r, root, "impl")
	recorded := cleanupFixtureTask(t, r, w)
	current := *recorded
	current.Status = "done"
	current.Pid = os.Getpid()
	current.Heartbeat = time.Now().UTC()
	current.Note = "latest task state"
	if err := writeTask(&current); err != nil {
		t.Fatal(err)
	}
	notes, err := closeRun(r.ID, true)
	if err != nil {
		t.Fatal(notes, err)
	}
	current.Worktree, current.Merged = "", true
	got, err := readTask(r.ID, recorded.ID)
	if err != nil || !reflect.DeepEqual(got, &current) {
		t.Fatalf("task metadata changed: got %+v, want %+v (%v)", got, &current, err)
	}
	fresh := mustLoad(t, r.ID)
	if fresh.Status != "closed" || fresh.Tasks[0].Worktree != "" || !fresh.Tasks[0].Merged {
		t.Fatalf("cleanup was not persisted: %v %+v", notes, fresh.Tasks[0])
	}
	pruneExists(t, w.Worktree, false)
}

func TestGCStaleClosureOnlyNormalizesWorktreeMetadata(t *testing.T) {
	r, root, _ := worktreeFixture(t)
	w := fixtureWorktree(t, r, root, "impl")
	recorded := cleanupFixtureTask(t, r, w)
	current := *recorded
	now := time.Now()
	old := now.Add(-10 * 24 * time.Hour)
	current.Status, current.Heartbeat = "done", old.UTC()
	current.Note = "latest on-disk state"
	if err := writeTask(&current); err != nil {
		t.Fatal(err)
	}
	taskFile := filepath.Join(recorded.Dir, "task.json")
	before, err := os.ReadFile(taskFile)
	if err != nil {
		t.Fatal(err)
	}
	pruneMtime(t, taskFile, old)
	pruneMtime(t, filepath.Join(r.dir(), "run.json"), old)
	if err := os.Rename(w.Worktree, w.Worktree+"-saved"); err != nil {
		t.Fatal(err)
	}

	notes, closed, err := closeStaleRun(r, now, 7*24*time.Hour)
	if err != nil || !closed {
		t.Fatal(notes, closed, err)
	}
	got, err := os.ReadFile(taskFile)
	if err != nil || !bytes.Equal(got, before) {
		t.Errorf("stale closure modified latest task bytes: %v", err)
	}
	fresh := mustLoad(t, r.ID)
	if fresh.Status != "closed" || fresh.Tasks[0].Worktree != recorded.Worktree || fresh.Tasks[0].Merged != recorded.Merged {
		t.Errorf("stale closure was not persisted: %v %+v", notes, fresh.Tasks[0])
	}
	if reg, err := worktreeRegistration(root, w.Worktree); err != nil || reg == "" {
		t.Fatalf("stale closure removed the registration: %q %v", reg, err)
	}
	git(t, root, "show-ref", "--verify", "refs/heads/"+w.Branch)
}
