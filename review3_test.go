package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// crit-fix 5: a slow inventory probe does not stretch readiness past ReadyTimeout.
func TestAppWaitReadyInventoryProbeBounded(t *testing.T) {
	appTest(t)
	timings.ReadyTimeout = 30 * time.Millisecond
	timings.ReadyPoll = 2 * time.Millisecond
	hcRun = func(args ...string) ([]byte, error) {
		if args[0] == "get" {
			return nil, errHCNotFound
		}
		return []byte(`{}`), nil
	}
	// A real command, so the probe's own bound is what stops it; a mock cannot be interrupted.
	appRun, appRunBounded = defaultAppRun, defaultAppRunBounded
	fakeInventory(t, "sleep 30")
	start := time.Now()
	err := appWaitReady("tw", "/cwd")
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("readiness took %v with a 30s probe", took)
	}
	if err == nil || !strings.Contains(err.Error(), "not ready") || strings.Contains(err.Error(), "disappeared") {
		t.Fatalf("err %v", err)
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
