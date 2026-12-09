package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Regression tests for the crit-fix review (findings 1-7).

// crit-fix 1: waiting on a dead task ends it at its last heartbeat plus one beat, so it
// cannot absorb a later producer's scope violation.
func TestScopeDeadTaskAfterWaitNotAttributed(t *testing.T) {
	scopeEnv(t)
	cwd := t.TempDir()
	scopeRepo(t, cwd)
	r := scopeRun(t)
	now := time.Now()
	old := now.Add(-72 * time.Hour)
	task := &Task{ID: "task-1", Run: r.ID, Kind: "do", Status: "running", Cwd: cwd, Own: []string{"extra.txt"},
		Pid: deadPid(t), Heartbeat: old, Started: old, Dir: taskPath(r.ID, "task-1")}
	os.MkdirAll(taskPath(r.ID, "task-1"), 0700)
	if err := writeTask(task); err != nil {
		t.Fatal(err)
	}
	withRun(r.ID, func(x *Run) error { x.Tasks = append(x.Tasks, task); return nil })
	if _, err := waitWorkers(r.ID, []string{"task-1"}, time.Second, false); err != nil {
		t.Fatal(err)
	}
	got, err := readTask(r.ID, "task-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := old.Add(timings.TaskHeartbeat); got.Status != "failed" || !got.Finished.Equal(want) {
		t.Fatalf("status=%s finished=%v want %v", got.Status, got.Finished, want)
	}
	os.WriteFile(filepath.Join(cwd, "extra.txt"), []byte("x"), 0600)
	addScopeWorker(t, r.ID, &Worker{Name: "p", Role: "produce", Cwd: cwd, Status: "closed", Prompted: now.Add(-time.Hour)}, "- base commit: none\n- Owned files (glob): owned.txt\n")
	out, st, _ := collectWorker(r.ID, "p")
	loaded, _ := loadRun(r.ID)
	if st != "failed" || loaded.worker("p").FailCause != FailScopeViolation {
		t.Fatalf("st=%s cause=%s out=%s", st, loaded.worker("p").FailCause, out)
	}
}

func TestScopeDeadTaskWithoutHeartbeatNotAttributed(t *testing.T) {
	scopeEnv(t)
	cwd := t.TempDir()
	scopeRepo(t, cwd)
	r := scopeRun(t)
	now := time.Now()
	old := now.Add(-72 * time.Hour)
	task := &Task{ID: "task-1", Run: r.ID, Kind: "do", Status: "running", Cwd: cwd, Own: []string{"foreign.txt"},
		Pid: deadPid(t), Started: old, Dir: taskPath(r.ID, "task-1")}
	os.MkdirAll(taskPath(r.ID, "task-1"), 0700)
	if err := writeTask(task); err != nil {
		t.Fatal(err)
	}
	withRun(r.ID, func(x *Run) error { x.Tasks = append(x.Tasks, task); return nil })
	if _, err := waitWorkers(r.ID, []string{"task-1"}, time.Second, false); err != nil {
		t.Fatal(err)
	}
	got, err := readTask(r.ID, "task-1")
	if err != nil {
		t.Fatal(err)
	}
	// A dead task without a heartbeat ends at its start plus its time limit, not at its start.
	if got.Status != "failed" || !got.Finished.Equal(got.Started.Add(defaultTaskLimit("do"))) {
		t.Fatalf("status=%s started=%v finished=%v", got.Status, got.Started, got.Finished)
	}
	os.WriteFile(filepath.Join(cwd, "foreign.txt"), []byte("x"), 0600)
	addScopeWorker(t, r.ID, &Worker{Name: "p", Role: "produce", Cwd: cwd, Status: "closed", Prompted: now.Add(-time.Hour)}, "- base commit: none\n- Owned files (glob): owned.txt\n")
	out, st, _ := collectWorker(r.ID, "p")
	loaded, _ := loadRun(r.ID)
	if st != "failed" || loaded.worker("p").FailCause != FailScopeViolation {
		t.Fatalf("st=%s cause=%s out=%s", st, loaded.worker("p").FailCause, out)
	}
}

// A dead task without a heartbeat may have written until its time limit; a file it wrote
// while an overlapping producer ran is credited to the task, not to the producer.
func TestScopeDeadTaskWithoutHeartbeatAttributedWithinLimit(t *testing.T) {
	scopeEnv(t)
	cwd := t.TempDir()
	scopeRepo(t, cwd)
	r := scopeRun(t)
	now := time.Now()
	task := &Task{ID: "task-1", Run: r.ID, Kind: "do", Status: "running", Cwd: cwd, Own: []string{"foreign.txt"},
		Pid: deadPid(t), Started: now.Add(-3 * time.Minute), Dir: taskPath(r.ID, "task-1")}
	if err := os.MkdirAll(task.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeTask(task); err != nil {
		t.Fatal(err)
	}
	if err := withRun(r.ID, func(x *Run) error { x.Tasks = append(x.Tasks, task); return nil }); err != nil {
		t.Fatal(err)
	}
	worker := &Worker{Name: "p", Role: "produce", Cwd: cwd, Status: "closed", Prompted: now.Add(-2 * time.Minute)}
	addScopeWorker(t, r.ID, worker, "- base commit: none\n- Owned files (glob): owned.txt\n")
	// The task's write lands after the producer started and before wait notices the death.
	if err := os.WriteFile(filepath.Join(cwd, "foreign.txt"), []byte("task output"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := waitWorkers(r.ID, []string{task.ID}, time.Second, false); err != nil {
		t.Fatal(err)
	}
	attributed, rest := attributeScopeViolations(r.ID, worker, cwd, []string{"foreign.txt"}, time.Now())
	out, status, err := collectWorker(r.ID, worker.Name)
	if err != nil || status != "done" || attributed["foreign.txt"] != r.ID+"/"+task.ID {
		t.Fatalf("collect=%s err=%v attributed=%v rest=%v output=%s", status, err, attributed, rest, out)
	}
}

// The same fixture before waitWorkers has saved the death: the record is still running
// with a dead pid, and the file is still credited to the task.
func TestScopeDeadRunningTaskWithoutHeartbeatAttributedBeforeWait(t *testing.T) {
	scopeEnv(t)
	cwd := t.TempDir()
	scopeRepo(t, cwd)
	r := scopeRun(t)
	now := time.Now()
	task := &Task{ID: "task-1", Run: r.ID, Kind: "do", Status: "running", Cwd: cwd, Own: []string{"foreign.txt"},
		Pid: deadPid(t), Started: now.Add(-3 * time.Minute), Dir: taskPath(r.ID, "task-1")}
	if err := os.MkdirAll(task.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeTask(task); err != nil {
		t.Fatal(err)
	}
	if err := withRun(r.ID, func(x *Run) error { x.Tasks = append(x.Tasks, task); return nil }); err != nil {
		t.Fatal(err)
	}
	// The producer starts two minutes after the task, not at the same instant.
	worker := &Worker{Name: "p", Role: "produce", Cwd: cwd, Status: "closed", Prompted: task.Started.Add(2 * time.Minute)}
	addScopeWorker(t, r.ID, worker, "- base commit: none\n- Owned files (glob): owned.txt\n")
	if err := os.WriteFile(filepath.Join(cwd, "foreign.txt"), []byte("task output"), 0600); err != nil {
		t.Fatal(err)
	}
	attributed, rest := attributeScopeViolations(r.ID, worker, cwd, []string{"foreign.txt"}, time.Now())
	if attributed["foreign.txt"] != r.ID+"/"+task.ID {
		t.Fatalf("attributed=%v rest=%v", attributed, rest)
	}
	if got, err := readTask(r.ID, task.ID); err != nil || got.Status != "running" {
		t.Fatalf("the fixture must still be running: %v %v", got, err)
	}
}

// Records finalized before the dead-task window existed carry Finished == Started.
func TestScopeZeroLengthDeadTaskRecordGetsBoundedWindow(t *testing.T) {
	cases := []struct {
		name    string
		started time.Duration
		finish  func(started time.Time) time.Time
		want    bool
	}{
		{"recent zero-length record", -3 * time.Minute, func(s time.Time) time.Time { return s }, true},
		// The producer starts long after the task's limit ran out.
		{"old zero-length record", -72 * time.Hour, func(s time.Time) time.Time { return s }, false},
		{"normal finished task unaffected", -3 * time.Minute, func(s time.Time) time.Time { return s.Add(time.Second) }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			scopeEnv(t)
			cwd := t.TempDir()
			scopeRepo(t, cwd)
			r := scopeRun(t)
			now := time.Now()
			started := now.Add(c.started)
			task := &Task{ID: "task-1", Run: r.ID, Kind: "do", Status: "failed", Cwd: cwd, Own: []string{"foreign.txt"},
				Started: started, Finished: c.finish(started), Dir: taskPath(r.ID, "task-1")}
			if err := os.MkdirAll(task.Dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := writeTask(task); err != nil {
				t.Fatal(err)
			}
			if err := withRun(r.ID, func(x *Run) error { x.Tasks = append(x.Tasks, task); return nil }); err != nil {
				t.Fatal(err)
			}
			prompted := started.Add(2 * time.Minute)
			if c.started < -time.Hour {
				prompted = now.Add(-2 * time.Minute)
			}
			worker := &Worker{Name: "p", Role: "produce", Cwd: cwd, Status: "closed", Prompted: prompted}
			addScopeWorker(t, r.ID, worker, "- base commit: none\n- Owned files (glob): owned.txt\n")
			if err := os.WriteFile(filepath.Join(cwd, "foreign.txt"), []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
			attributed, rest := attributeScopeViolations(r.ID, worker, cwd, []string{"foreign.txt"}, time.Now())
			if got := attributed["foreign.txt"] == r.ID+"/"+task.ID; got != c.want {
				t.Fatalf("attributed=%v rest=%v want attributed=%v", attributed, rest, c.want)
			}
		})
	}
}

// crit-fix 4: a legacy pending task without Queued or Started has no interval.
func TestScopeLegacyPendingTaskNotAttributed(t *testing.T) {
	scopeEnv(t)
	cwd := t.TempDir()
	scopeRepo(t, cwd)
	r := scopeRun(t)
	now := time.Now()
	raw := fmt.Sprintf(`{"id":"task-1","kind":"do","status":"pending","cwd":%q,"own":["extra.txt"],"pid":%d,"heartbeat":%q}`,
		cwd, os.Getpid(), now.Add(-time.Hour).Format(time.RFC3339Nano))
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

// crit-fix 2: in hook mode a reroute checks each candidate under the account that
// candidate's kind would really launch with; a manual refusal does not resolve it.
func TestQuotaFallbackHookAccountPerKind(t *testing.T) {
	quotaHome(t)
	t.Setenv("ORCH_ACCOUNT_CMD", "echo LABEL=$1-user #")
	now := time.Now()
	for _, k := range []string{"codex", "claude"} {
		if err := recordQuota(k, k+"-user", "", k, "", "r/"+k, now); err != nil {
			t.Fatal(err)
		}
	}
	m, _ := modelByKey("codex-low-h")
	acc := Account{Label: "codex-user"}
	o := spawnOpts{Name: "recon", Role: roleRecon, Purpose: "explore", Account: "hook"}
	_, _, err := quotaGate(o, m, acc, "", "", nil, nil, now)
	if err == nil || !strings.Contains(err.Error(), "(account not checked)") {
		t.Fatalf("refusal does not say the account was not checked: %v", err)
	}
	o.QuotaReroute = true
	if got, _, err := quotaGate(o, m, acc, "", "", nil, nil, now); err != nil || strings.HasPrefix(got.Model.Key, "claude-") {
		t.Fatalf("reroute started on a cooling account: %v %s", err, got.Model.Key)
	}
}

// crit-fix 3: a relative profile resolves against the launch directory, and a symlink
// to a cooling profile is the same profile.
func TestQuotaProfileRelativeAndSymlink(t *testing.T) {
	quotaHome(t)
	now := time.Now()
	root := t.TempDir()
	left, right := filepath.Join(root, "left"), filepath.Join(root, "right")
	for _, d := range []string{left, right} {
		os.MkdirAll(filepath.Join(d, "profile"), 0700)
	}
	acc := Account{Label: "same", Env: []string{"CODEX_HOME=profile"}}
	if err := recordQuota("codex", "same", accountProfile("codex", acc, left), "codex-low-h", "", "r/l", now); err != nil {
		t.Fatal(err)
	}
	if _, ok := quotaActive("codex", "same", accountProfile("codex", acc, right), now); ok {
		t.Error("sibling launch directory refused on another profile's stop")
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(left, "profile"), link); err != nil {
		t.Fatal(err)
	}
	alias := Account{Label: "same", Env: []string{"CODEX_HOME=" + link}}
	if _, ok := quotaActive("codex", "same", accountProfile("codex", alias, ""), now); !ok {
		t.Error("symlink to a cooling profile not refused")
	}
}

// crit-fix 5: the inventory probe is handed the readiness deadline, never a later time,
// so a slow probe cannot stretch readiness past ReadyTimeout.
func TestAppWaitReadyInventoryProbeBounded(t *testing.T) {
	appTest(t)
	timings.ReadyTimeout = 2 * time.Second
	timings.ReadyPoll = time.Millisecond
	var mu sync.Mutex
	var seen []time.Time
	var upper time.Time
	// The upper clock read happens inside the first stubbed command call: appWaitReady has
	// already fixed its deadline by then, so the deadline cannot be later than upper+timeout.
	markUpper := func() {
		if upper.IsZero() {
			upper = time.Now()
		}
	}
	hcRun = func(args ...string) ([]byte, error) {
		mu.Lock()
		markUpper()
		mu.Unlock()
		if args[0] == "get" {
			return nil, errHCNotFound
		}
		return []byte(`{}`), nil
	}
	appRunBounded = func(deadline time.Time, args ...string) ([]byte, error) {
		mu.Lock()
		markUpper()
		seen = append(seen, deadline)
		mu.Unlock()
		return []byte(`{"spaces":[{"id":"s","tabs":[{"id":"t","terminals":[{"terminal":"other","pane":"p"}]}]}]}`), nil
	}
	lower := time.Now()
	err := appWaitReady("tw", "/cwd")
	if err == nil {
		t.Fatal("readiness succeeded without a terminal")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 {
		t.Fatalf("the inventory probe never ran; err %v", err)
	}
	earliest, latest := lower.Add(timings.ReadyTimeout), upper.Add(timings.ReadyTimeout)
	for _, d := range seen {
		if d.Before(earliest) || d.After(latest) {
			t.Fatalf("probe deadline %v is not the readiness deadline (between %v and %v)", d, earliest, latest)
		}
	}
}

// inventoryMissesBy hands the probe exactly the deadline it was given.
func TestInventoryProbeReceivesExactDeadline(t *testing.T) {
	appTest(t)
	var got []time.Time
	appRunBounded = func(deadline time.Time, args ...string) ([]byte, error) {
		got = append(got, deadline)
		return []byte(`{"spaces":[{"id":"s","tabs":[{"id":"t","terminals":[{"terminal":"other","pane":"p"}]}]}]}`), nil
	}
	deadline := time.Now().Add(5 * time.Second)
	if !inventoryMissesBy("tw", deadline) {
		t.Fatal("an inventory without the terminal must count as missing")
	}
	if len(got) != 1 || !got[0].Equal(deadline) {
		t.Fatalf("probe received %v, want exactly %v", got, deadline)
	}
}

// A deadline that has passed starts no process.
func TestBoundedAppCommandPastDeadlineStartsNothing(t *testing.T) {
	appTest(t)
	appRun, appRunBounded = defaultAppRun, defaultAppRunBounded
	marker := filepath.Join(t.TempDir(), "started")
	fakeInventory(t, `echo started > "`+marker+`"`)
	if _, err := appRunBounded(time.Now().Add(-time.Second), "ls"); err == nil {
		t.Fatal("a past deadline returned no error")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("a process was started past the deadline: %v", err)
	}
}

// crit-fix 6: a quota seen with the cooldown disabled leaves the worker's record unused.
func TestQuotaDisabledKeepsRecordUnused(t *testing.T) {
	quotaHome(t)
	r := scopeRun(t)
	w := &Worker{Name: "w", Kind: "agy", Account: "same", Key: "gemini-medium-m"}
	withRun(r.ID, func(x *Run) error { x.Workers = append(x.Workers, w); return nil })
	t.Setenv("ORCH_QUOTA_COOLDOWN", "0")
	noteQuota(r.ID, w, "quota")
	if w.QuotaRecorded {
		t.Fatal("disabled cooldown marked the worker recorded")
	}
	t.Setenv("ORCH_QUOTA_COOLDOWN", "")
	noteQuota(r.ID, w, "quota")
	if !w.QuotaRecorded {
		t.Fatal("quota not recorded after re-enabling")
	}
	if _, ok := quotaActive("agy", "same", "", time.Now()); !ok {
		t.Fatal("no entry written")
	}
}

// crit-fix 7: a screen without a quota line gives the default cooldown.
func TestQuotaWindowWithoutMarkerUsesDefault(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	if got := quotaUntil("Agent: cached in 15 minutes", now, defaultQuotaCooldown); !got.Equal(now.Add(defaultQuotaCooldown)) {
		t.Fatalf("until %v", got)
	}
}

// A dead task with no heartbeat may have written until its start plus the kind's default
// limit; a producer that starts inside that window shares it, one that starts later does not.
func TestScopeDeadTaskWindowUsesTaskLimit(t *testing.T) {
	forms := []struct {
		name string
		make func(started time.Time) *Task
	}{
		{"dead running record", func(s time.Time) *Task { return &Task{Status: "running", Pid: deadPid(t), Started: s} }},
		{"saved zero-length record", func(s time.Time) *Task { return &Task{Status: "failed", Started: s, Finished: s} }},
	}
	// The producer starts at the task's start plus the limit itself, or one second later.
	cases := []struct {
		kind  string
		after time.Duration
		want  bool
	}{
		{"do", 30 * time.Minute, true},
		{"do", 30*time.Minute + time.Second, false},
		{"ask", 10 * time.Minute, true},
		{"ask", 10*time.Minute + time.Second, false},
	}
	for _, f := range forms {
		for _, c := range cases {
			t.Run(fmt.Sprintf("%s/%s/%s", f.name, c.kind, c.after), func(t *testing.T) {
				scopeEnv(t)
				cwd := t.TempDir()
				scopeRepo(t, cwd)
				r := scopeRun(t)
				now := time.Now()
				started := now.Add(-40 * time.Minute)
				task := f.make(started)
				task.ID, task.Run, task.Kind, task.Cwd = "task-1", r.ID, c.kind, cwd
				task.Own, task.Dir = []string{"foreign.txt"}, taskPath(r.ID, "task-1")
				if err := os.MkdirAll(task.Dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := writeTask(task); err != nil {
					t.Fatal(err)
				}
				if err := withRun(r.ID, func(x *Run) error { x.Tasks = append(x.Tasks, task); return nil }); err != nil {
					t.Fatal(err)
				}
				worker := &Worker{Name: "p", Role: "produce", Cwd: cwd, Status: "closed", Prompted: started.Add(c.after)}
				addScopeWorker(t, r.ID, worker, "- base commit: none\n- Owned files (glob): owned.txt\n")
				if err := os.WriteFile(filepath.Join(cwd, "foreign.txt"), []byte("x"), 0600); err != nil {
					t.Fatal(err)
				}
				attributed, rest := attributeScopeViolations(r.ID, worker, cwd, []string{"foreign.txt"}, time.Now())
				if got := attributed["foreign.txt"] == r.ID+"/"+task.ID; got != c.want {
					t.Fatalf("attributed=%v rest=%v want attributed=%v", attributed, rest, c.want)
				}
			})
		}
	}
}

func TestDefaultTaskLimits(t *testing.T) {
	for kind, want := range map[string]time.Duration{"ask": 10 * time.Minute, "do": 30 * time.Minute, "test": 30 * time.Minute} {
		if got := defaultTaskLimit(kind); got != want {
			t.Errorf("defaultTaskLimit(%q) = %s, want %s", kind, got, want)
		}
	}
}
