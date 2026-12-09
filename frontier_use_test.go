package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var frontierKeys = []string{"claude-top-m", "claude-top-h", "codex-top-m", "codex-top-h"}

func TestCheckFrontierUseTable(t *testing.T) {
	refusedPurpose := []string{"mech-impl", "impl", "hard-impl", "integrate"}
	for _, key := range frontierKeys {
		for _, role := range append([]string{""}, roles...) {
			for _, purpose := range append([]string{""}, purposeNames()...) {
				err := checkFrontierUse(key, role, purpose)
				want := role == roleProduce || role == roleIntegrate || slices.Contains(refusedPurpose, purpose)
				if (err != nil) != want {
					t.Fatalf("%s %q %q: err=%v want refusal=%v", key, role, purpose, err, want)
				}
				if err != nil {
					msg := err.Error()
					if !strings.Contains(msg, key) || !strings.Contains(msg, "reasoning-only") || !strings.Contains(msg, "; use ") {
						t.Fatalf("message %q", msg)
					}
					if role == roleProduce || role == roleIntegrate {
						if !strings.Contains(msg, `role "`+role+`"`) {
							t.Fatalf("role not named: %q", msg)
						}
					} else if !strings.Contains(msg, `purpose "`+purpose+`"`) {
						t.Fatalf("purpose not named: %q", msg)
					}
					if chain, ok := chains[purpose]; ok && role != roleProduce && role != roleIntegrate {
						for _, k := range chain {
							if !frontierKey(canonicalModelKey(k)) {
								if !strings.HasSuffix(msg, "use "+k) {
									t.Fatalf("suggestion %q, want %s", msg, k)
								}
								break
							}
						}
					}
				}
			}
		}
	}
	for _, key := range []string{"claude-high-l", "claude-high-m", "codex-high-l", "codex-low-h", "claude-low-m", "codex-medium-h"} {
		for _, role := range roles {
			for _, purpose := range purposeNames() {
				if err := checkFrontierUse(key, role, purpose); err != nil {
					t.Fatalf("non-frontier %s refused: %v", key, err)
				}
			}
		}
	}
	if err := checkFrontierUse("claude-top-h", roleProduce, ""); err == nil || !strings.Contains(err.Error(), "claude-high-m (unresolved reasoning) or claude-high-l (complete plan)") {
		t.Fatal(err)
	}
}

func TestSpawnRefusesFrontierForImplementation(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	t.Setenv("ORCH_ROLE", "")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "head-pane")
	for _, key := range frontierKeys {
		for _, o := range []spawnOpts{
			{Key: key, Name: "impl", Role: roleProduce, Account: "same"},
			{Key: key, Name: "merge", Role: roleIntegrate, Account: "same"},
			{Key: key, Name: "plan", Role: roleDesign, Purpose: "hard-impl", Account: "same"},
		} {
			_, err := spawn(o)
			if err == nil || !strings.Contains(err.Error(), "reasoning-only") {
				t.Fatalf("%+v: %v", o, err)
			}
		}
		// A design lane with a reasoning purpose passes the gate (it fails later for other reasons).
		_, err := spawn(spawnOpts{Key: key, Name: "plan", Role: roleDesign, Purpose: "analysis", Account: "same"})
		if err != nil && strings.Contains(err.Error(), "reasoning-only") {
			t.Fatal(err)
		}
	}
}

func TestContractNewRefusesFrontierProduce(t *testing.T) {
	r, _ := reviewFixture(t)
	t.Setenv("ORCH_ROLE", "")
	t.Setenv("HERDR_PANE_ID", "")
	if err := saveRun(r); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := run([]string{"contract", "new", "x", "--run", r.ID, "--role", "produce", "--model", "codex-top-h"}, strings.NewReader(""), &out, &errs); code == 0 || !strings.Contains(errs.String(), "reasoning-only") {
		t.Fatalf("code=%d %s", code, errs.String())
	}
	if fileExists(r.contractPath("x")) {
		t.Fatal("refused contract written")
	}
	errs.Reset()
	if code := run([]string{"contract", "new", "d", "--run", r.ID, "--role", "design", "--model", "codex-top-h"}, strings.NewReader(""), &out, &errs); code != 0 {
		t.Fatalf("design refused: %s", errs.String())
	}
}

func TestDagCheckRefusesFrontierImplementation(t *testing.T) {
	text := `nodes:
  - {name: impl, model: claude-top-h, role: produce, purpose: impl}
  - {name: plan, model: codex-top-m, role: design, purpose: hard-impl}
  - {name: think, model: claude-top-m, role: design, purpose: analysis}
`
	r := dagRunFixture(t, text, "impl", "plan", "think")
	d, err := loadDag(r)
	if err != nil {
		t.Fatal(err)
	}
	errs := strings.Join(validateDag(r, d), "\n")
	if !strings.Contains(errs, `impl: frontier key claude-top-h is reasoning-only`) || !strings.Contains(errs, `plan: frontier key codex-top-m`) || strings.Contains(errs, "think:") {
		t.Fatalf("errs:\n%s", errs)
	}
}

func TestDoRefusesFrontierKeyAskAccepts(t *testing.T) {
	taskEnv(t)
	dir := t.TempDir()
	for _, key := range frontierKeys {
		var out bytes.Buffer
		if c := taskCommand("do", []string{"--model", key, "--own", "x.txt", "--cwd", dir, "edit"}, &out, &out); c != 1 || !strings.Contains(out.String(), "reasoning-only") || !strings.Contains(out.String(), "orch ask") {
			t.Fatal(key, c, out.String())
		}
		r, _ := taskRun("")
		if _, err := newTaskIn(r, "do", key, "edit", dir); err == nil || !strings.Contains(err.Error(), "reasoning-only") {
			t.Fatal(err)
		}
	}
	if err := checkFrontierUse("claude-top-h", "", ""); err != nil {
		t.Fatal("ask path refused:", err)
	}
}

func TestRecordedFrontierProducerStillCollects(t *testing.T) {
	r, root, _ := worktreeFixture(t)
	base := strings.TrimSpace(git(t, root, "rev-parse", "HEAD"))
	w := fixtureWorktree(t, r, root, "impl")
	w = paneScopePrompt(t, r, w, base)
	w.Key, w.Role, w.Purpose = "claude-top-h", roleProduce, "hard-impl"
	putFile(t, w.Cwd, "owned.txt", "worker\n")
	w.Pane, w.Status = "", "closed"
	r, _ = loadRun(r.ID)
	r.Workers = []*Worker{w}
	saveFixture(t, r)
	_ = os.WriteFile(w.Result, []byte("- status: done\n"), 0600)
	out, status, err := collectWorker(r.ID, w.Name)
	if status != "done" || err != nil {
		t.Fatalf("status=%s err=%v out=%s", status, err, out)
	}
	if err := closeWorker(r.ID, w.Name, "close"); err != nil {
		t.Fatal(err)
	}
}

func TestQueuedFrontierDoRefusedAtRun(t *testing.T) {
	taskEnv(t)
	repo := taskRepo(t)
	marker := filepath.Join(t.TempDir(), "frontier-started")
	fakeCLI(t, "claude", "touch '"+marker+"'\necho '{\"result\":\"ok\"}'\n")
	queue := func(kind string) *Task {
		task, err := newTask("ask", "claude-top-h", "queued before upgrade", repo)
		if err != nil {
			t.Fatal(err)
		}
		task.Kind, task.Pid, task.TimeoutMS, task.Account = kind, 0, 30000, "same"
		if kind == "do" {
			task.Own = []string{"owned.txt"}
		}
		if err := saveTask(task); err != nil {
			t.Fatal(err)
		}
		return task
	}
	task := queue("do")
	var out, errs bytes.Buffer
	if code := taskChild(task.Run, task.ID, &out, &errs); code == 0 {
		t.Fatalf("queued frontier do ran: %s", out.String())
	}
	if !strings.Contains(errs.String(), "refused for orch do") {
		t.Fatalf("stderr %q", errs.String())
	}
	if fileExists(marker) {
		t.Fatal("provider started for a frontier do task")
	}
	if saved, err := readTask(task.Run, task.ID); err != nil || saved.Status != "failed" || !strings.Contains(saved.Note, "reasoning-only") {
		t.Fatalf("saved %+v %v", saved, err)
	}
	ask := queue("ask")
	out.Reset()
	errs.Reset()
	taskChild(ask.Run, ask.ID, &out, &errs)
	if !fileExists(marker) {
		t.Fatalf("frontier ask did not reach the provider: %s %s", out.String(), errs.String())
	}
}

const frontierProducerDag = `nodes:
  - {name: impl, model: claude-top-h, role: produce, purpose: impl}
  - {name: check, role: verify-mech, run: 'echo gate', needs: [impl]}
`

func saveFrontierProducerState(t *testing.T, r *Run, status string) {
	t.Helper()
	r, _ = loadRun(r.ID)
	r.Workers = []*Worker{{Name: "impl", Key: "claude-top-h", Role: roleProduce, Purpose: "impl", Status: "closed", Result: r.resultPath("impl")}}
	if err := saveRun(r); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(r.resultPath("impl"), []byte("- status: "+status+"\n"), 0600)
	if err := os.WriteFile(dagStatePath(r), []byte(`{"nodes":{"impl":{"status":"`+status+`","worker":"impl"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDagRunContinuesPastFinishedFrontierProducer(t *testing.T) {
	r := dagRunFixture(t, frontierProducerDag, "impl")
	saveFrontierProducerState(t, r, "done")
	d, _ := loadDag(r)
	if errs := validateDag(r, d); len(errs) > 0 {
		t.Fatalf("dag check: %v", errs)
	}
	st, err := dagRun(r.ID, 5*time.Second, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if ns := st.Nodes["check"]; ns == nil || ns.Status != "done" {
		t.Fatalf("check state %+v", ns)
	}
}

func TestDagRefusesPendingFrontierProducer(t *testing.T) {
	r := dagRunFixture(t, frontierProducerDag, "impl")
	if _, err := dagRun(r.ID, 5*time.Second, io.Discard); err == nil || !strings.Contains(err.Error(), "reasoning-only") {
		t.Fatalf("no state: %v", err)
	}
	saveFrontierProducerState(t, r, "failed")
	if _, err := dagRun(r.ID, 5*time.Second, io.Discard); err == nil || !strings.Contains(err.Error(), "reasoning-only") {
		t.Fatalf("failed state: %v", err)
	}
}

// Lanes are verification lanes the Head launches as verify-* panes (playbook.go:51),
// so a frontier lane model is accepted in any stage.
func TestPlaybookFrontierLaneAccepted(t *testing.T) {
	for _, stage := range []string{"produce", "integrate", "verify"} {
		s := Stage{Lanes: map[string]Lane{"neutral": {Model: "claude-top-h"}}}
		if stage == "verify" {
			s.Purpose = "hard-impl"
		}
		if errs := validatePlaybook(Playbook{Type: "crit", DefaultMode: "light", Stages: map[string]Stage{stage: s}}); len(errs) > 0 {
			t.Fatalf("%s: %v", stage, errs)
		}
	}
}
