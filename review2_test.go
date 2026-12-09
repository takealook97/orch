package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Regression tests for the second independent review (crit-d) and decisions item 36.

// crit-d 1: an independent repository at a removed worktree's path, on the same branch name,
// does not inherit the worktree's scope exclusion.
func TestScopeReplacementRepositoryNotExcluded(t *testing.T) {
	scopeEnv(t)
	repo := t.TempDir()
	scopeRepo(t, repo)
	nested := filepath.Join(repo, "nested")
	git(t, repo, "worktree", "add", "-q", "-b", "orch/nested", nested)
	other := scopeRun(t)
	withRun(other.ID, func(r *Run) error {
		r.Workers = append(r.Workers, &Worker{Name: "nested", Cwd: nested, Worktree: nested, Branch: "orch/nested", WorktreeBase: repo, Status: "closed"})
		return nil
	})
	git(t, repo, "worktree", "remove", nested)
	scopeRepo(t, nested)
	git(t, nested, "checkout", "-q", "-b", "orch/nested")
	os.WriteFile(filepath.Join(nested, "outside"), []byte("x"), 0600)
	r := scopeRun(t)
	addScopeWorker(t, r.ID, &Worker{Name: "p", Role: "produce", Cwd: repo, Status: "closed", Prompted: time.Now()}, "- base commit: none\n- Owned files (glob): owned.txt\n")
	out, st, _ := collectWorker(r.ID, "p")
	got, _ := loadRun(r.ID)
	if st != "failed" || got.worker("p").FailCause != FailScopeViolation {
		t.Fatalf("st=%s out=%s", st, out)
	}
}

// crit-d 2: an owned glob such as ** cannot stage a live orch worktree as a gitlink.
func TestScopeOwnedGlobDoesNotStageWorktree(t *testing.T) {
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
	os.WriteFile(filepath.Join(a, "owned.txt"), []byte("x"), 0600)
	r := scopeRun(t)
	addScopeWorker(t, r.ID, &Worker{Name: "a", Role: "produce", Cwd: a, Worktree: a, Branch: "orch/a", WorktreeBase: repo, Status: "closed", Prompted: time.Now()}, "- base commit: none\n- Owned files (glob): **\n")
	out, st, err := collectWorker(r.ID, "a")
	if err != nil || st != "done" {
		t.Fatalf("st=%s err=%v out=%s", st, err, out)
	}
	if ls := strings.TrimSpace(git(t, a, "ls-files", "-s", "--", "nested")); ls != "" {
		t.Fatalf("nested worktree committed: %s", ls)
	}
}

// crit-d 3: readiness declares disappearance only when hc get and the app inventory both miss
// the terminal, and only consecutive not-found polls count before it has been seen.
func TestAppWaitReadyChecksInventoryBeforeGone(t *testing.T) {
	setup := func(t *testing.T, timeout time.Duration, inventory func() ([]byte, error), replies func(n int) ([]byte, error)) {
		appTest(t)
		timings.ReadyTimeout = timeout
		timings.ReadyPoll = 2 * time.Millisecond
		n := 0
		hcRun = func(args ...string) ([]byte, error) {
			if args[0] == "get" {
				n++
				return replies(n)
			}
			return []byte(`{}`), nil
		}
		appRun = func(args ...string) ([]byte, error) { return inventory() }
	}
	listed := func() ([]byte, error) { return appLS(`{"terminal":"tw","pane":"pw"}`), nil }
	unlisted := func() ([]byte, error) { return appLS(`{"terminal":"th","pane":"ph"}`), nil }
	live := []byte(`{"address":"tw","state":"live","status":{"state":"idle"}}`)
	t.Run("listed in inventory, hc late", func(t *testing.T) {
		setup(t, 30*time.Second, listed, func(n int) ([]byte, error) {
			if n <= 3 {
				return nil, errHCNotFound
			}
			return live, nil
		})
		if err := appWaitReady("tw", "/cwd"); err != nil {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("other error resets the streak", func(t *testing.T) {
		seq := []error{errHCNotFound, errors.New("socket down"), errHCNotFound, errHCNotFound}
		setup(t, 30*time.Second, unlisted, func(n int) ([]byte, error) {
			if n <= len(seq) {
				return nil, seq[n-1]
			}
			return live, nil
		})
		if err := appWaitReady("tw", "/cwd"); err != nil {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("inventory failure keeps waiting", func(t *testing.T) {
		setup(t, 30*time.Millisecond, func() ([]byte, error) { return nil, errors.New("app down") }, func(int) ([]byte, error) { return nil, errHCNotFound })
		if err := appWaitReady("tw", "/cwd"); err == nil || strings.Contains(err.Error(), "disappeared") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("missing from both", func(t *testing.T) {
		setup(t, 30*time.Second, unlisted, func(int) ([]byte, error) { return nil, errHCNotFound })
		want := "terminal tw disappeared during startup before the agent registered; check the run's close events for this worker and the Herdr.app logs before retrying"
		if err := appWaitReady("tw", "/cwd"); err == nil || err.Error() != want {
			t.Fatalf("err %v", err)
		}
	})
}

// crit-d 4: a task queued before the producer's window and never claimed did not run, so it
// absorbs no scope violation.
func TestScopeQueuedTaskNotAttributed(t *testing.T) {
	scopeEnv(t)
	cwd := t.TempDir()
	scopeRepo(t, cwd)
	r := scopeRun(t)
	now := time.Now()
	raw := fmt.Sprintf(`{"id":"task-1","kind":"do","status":"running","cwd":%q,"own":["extra.txt"],"pid":%d,"heartbeat":%q,"queued":%q}`,
		cwd, os.Getpid(), now.Format(time.RFC3339Nano), now.Add(-time.Hour).Format(time.RFC3339Nano))
	var task Task
	if err := json.Unmarshal([]byte(raw), &task); err != nil {
		t.Fatal(err)
	}
	task.Run = r.ID
	withRun(r.ID, func(x *Run) error { x.Tasks = append(x.Tasks, &task); return nil })
	os.WriteFile(filepath.Join(cwd, "extra.txt"), []byte("x"), 0600)
	addScopeWorker(t, r.ID, &Worker{Name: "p", Role: "produce", Cwd: cwd, Status: "closed", Prompted: now.Add(-time.Minute)}, "- base commit: none\n- Owned files (glob): owned.txt\n")
	out, st, _ := collectWorker(r.ID, "p")
	if st != "failed" || strings.Contains(out, "owned by another worker or task") {
		t.Fatalf("st=%s out=%s", st, out)
	}
}

// crit-d 5: an abort that loses the Head lock to another close reports the pane as already
// closed by another process.
func TestAbortAfterRacingClose(t *testing.T) {
	r, fake := legacyCloseFixture(t, true)
	entered, release := make(chan struct{}), make(chan struct{})
	once := false
	herdrRun = func(args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "pane" && args[1] == "close" && !once {
			once = true
			close(entered)
			<-release
		}
		return fake.run(args...)
	}
	closed := make(chan error, 1)
	go func() { closed <- closeWorker(r.ID, "a", actorClose) }()
	<-entered
	aborted := make(chan struct{})
	go func() { abortWorker(r.ID, "a", errors.New("boom")); close(aborted) }()
	time.Sleep(300 * time.Millisecond) // abort reads the run and blocks on the Head lock
	close(release)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	<-aborted
	got := eventsWith(closeEvents(t, r.ID), "start failed ")
	if len(got) != 1 || got[0] != "start failed a: boom (pane already closed by another process)" {
		t.Fatalf("events %q", got)
	}
}

// crit-d 6: an inline node's base is checked in its worktree path as given.
func TestDagBaseValidationInlineMissingWorktree(t *testing.T) {
	repo := t.TempDir()
	scopeRepo(t, repo)
	t.Chdir(repo)
	missing := filepath.Join(t.TempDir(), "missing")
	r := dagRunFixture(t, "nodes:\n  - {name: n, model: codex-high-m, role: recon, reason: exercise DAG behavior, pane: false, worktree: "+missing+"}\n")
	head := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	body := strings.Replace(contractTemplate(r, "n", roleRecon, "codex-high-m"), "<hash or none>", head, 1)
	os.WriteFile(r.contractPath("n"), []byte(body), 0600)
	d, err := loadDag(r)
	if err != nil {
		t.Fatal(err)
	}
	if errs := strings.Join(validateDag(r, d), "\n"); !strings.Contains(errs, "does not resolve to a commit") {
		t.Fatalf("errs=%q", errs)
	}
}

// crit-d 7: every final save stamps Finished, and claiming an old queued record stamps Started.
func TestTaskTimestampsOnAllFinalSaves(t *testing.T) {
	t.Run("prepare failure", func(t *testing.T) {
		taskEnv(t)
		dir := taskRepo(t)
		plain := t.TempDir()
		var out, errs bytes.Buffer
		if code := taskCommand("do", []string{"--model", "codex-low-h", "--own", "owned.txt", "--cwd", dir, "--worktree", plain, "--json", "edit"}, &out, &errs); code != 1 {
			t.Fatalf("code=%d out=%s err=%s", code, out.String(), errs.String())
		}
		runs, err := allRuns()
		if err != nil || len(runs) != 1 || len(runs[0].Tasks) != 1 {
			t.Fatalf("runs %v err %v", runs, err)
		}
		task, _ := readTask(runs[0].ID, runs[0].Tasks[0].ID)
		if task.Status != "failed" || task.Started.IsZero() || task.Finished.IsZero() {
			t.Fatalf("task %+v", task)
		}
	})
	t.Run("final save", func(t *testing.T) {
		taskEnv(t)
		task, err := newTask("ask", "claude-medium-m", "q", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		task.Status, task.Note = "failed", "runner did not start: boom"
		if err := saveTask(task); err != nil {
			t.Fatal(err)
		}
		if saved, _ := readTask(task.Run, task.ID); saved.Finished.IsZero() {
			t.Fatalf("task %+v", saved)
		}
	})
	t.Run("dead task wait", func(t *testing.T) {
		taskEnv(t)
		task, err := newTask("ask", "claude-medium-m", "q", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		task.Pid, task.Heartbeat = 0, time.Now().Add(-72*time.Hour)
		if err := saveTask(task); err != nil {
			t.Fatal(err)
		}
		if _, err := waitWorkers(task.Run, []string{task.ID}, 10*time.Second, false); err != nil {
			t.Fatal(err)
		}
		if saved, _ := readTask(task.Run, task.ID); saved.Status != "failed" || saved.Finished.IsZero() {
			t.Fatalf("task %+v", saved)
		}
	})
	t.Run("claim old queued record", func(t *testing.T) {
		taskEnv(t)
		task, err := newTask("ask", "claude-medium-m", "q", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		task.Pid, task.Started = 0, time.Time{}
		if err := saveTask(task); err != nil {
			t.Fatal(err)
		}
		claimed, err := claimTask(task.Run, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if saved, _ := readTask(task.Run, task.ID); claimed.Started.IsZero() || saved.Started.IsZero() {
			t.Fatalf("claimed %+v saved %+v", claimed, saved)
		}
	})
}

// Decisions item 36: wait and the reaper name themselves in close events; collect still
// writes by=collect.
func TestCloseActorsOfWaitReapAndCollect(t *testing.T) {
	pid := os.Getpid()
	finished := func(t *testing.T) *Run {
		r, fake := legacyCloseFixture(t, true)
		fake.agents["a"] = "idle"
		os.WriteFile(r.resultPath("a"), []byte("# Result: a\n- status: done\n"), 0600)
		return r
	}
	t.Run("wait", func(t *testing.T) {
		r := finished(t)
		if _, err := waitWorkers(r.ID, []string{"a"}, 5*time.Second, false); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("close a pane=w1:p2 by=wait pid=%d", pid)
		if got := eventsWith(closeEvents(t, r.ID), "close "); len(got) != 1 || got[0] != want {
			t.Fatalf("events %q, want %q", got, want)
		}
	})
	t.Run("collect", func(t *testing.T) {
		r := finished(t)
		if _, err := collect(r.ID, "a"); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("close a pane=w1:p2 by=collect pid=%d", pid)
		if got := eventsWith(closeEvents(t, r.ID), "close "); len(got) != 1 || got[0] != want {
			t.Fatalf("events %q, want %q", got, want)
		}
	})
	t.Run("reap", func(t *testing.T) {
		r := finished(t)
		rp := newReaper(r.ID)
		var log strings.Builder
		for i := 0; i < 2; i++ {
			if _, err := rp.once(&log); err != nil {
				t.Fatal(err)
			}
		}
		events := closeEvents(t, r.ID)
		want := fmt.Sprintf("close a pane=w1:p2 by=reap pid=%d", pid)
		saved, _ := loadRun(r.ID)
		if got := eventsWith(events, "close "); len(got) != 1 || got[0] != want {
			t.Fatalf("events %q, want %q\n%s", got, want, log.String())
		}
		if n := len(eventsWith(events, "reap a")); n != 1 || !saved.worker("a").Reaped {
			t.Fatalf("reap events %d reaped=%v: %q", n, saved.worker("a").Reaped, events)
		}
	})
}
