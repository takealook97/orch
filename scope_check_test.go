package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func scopeEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ORCH_HOME", t.TempDir())
	t.Setenv("ORCH_RUN", "")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
}

func scopeRun(t *testing.T) *Run {
	t.Helper()
	r, err := createRun("x", "light", "", "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// addScopeWorker writes a contract and result and saves the worker into run id.
func addScopeWorker(t *testing.T, id string, w *Worker, contract string) {
	t.Helper()
	r, err := loadRun(id)
	if err != nil {
		t.Fatal(err)
	}
	w.Contract, w.Result = r.contractPath(w.Name), r.resultPath(w.Name)
	if err := os.WriteFile(w.Contract, []byte(contract), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(w.Result, []byte("- status: done\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := withRun(id, func(r *Run) error { r.Workers = append(r.Workers, w); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestPromptRejectsUnresolvableBase(t *testing.T) {
	scopeEnv(t)
	cwd := t.TempDir()
	head := scopeRepo(t, cwd)
	for _, tc := range []struct {
		base string
		bad  bool
	}{
		{"작업 시작 시점", true},
		{"git rev-parse HEAD", true},
		{strings.Repeat("f", 40), true},
		{head, false},
		{"`" + head + "`", false},
		{head[:7] + " (before this work)", false},
		{"none", false},
		{"<hash or none>", false},
	} {
		t.Run(tc.base, func(t *testing.T) {
			r := scopeRun(t)
			body := strings.Replace(contractTemplate(r, "a", "produce", "codex-high-m"), "<hash or none>", tc.base, 1)
			os.WriteFile(r.contractPath("a"), []byte(body), 0600)
			withRun(r.ID, func(r *Run) error {
				r.Workers = append(r.Workers, &Worker{Name: "a", Cwd: cwd, Pane: "w1:p2", Result: r.resultPath("a"), Status: "spawned"})
				return nil
			})
			sent := false
			old, oldT := herdrRun, timings
			t.Cleanup(func() { herdrRun, timings = old, oldT })
			timings.TrustSettlePrompt, timings.KeyGap = 0, 0
			herdrRun = func(args ...string) ([]byte, error) {
				if len(args) > 1 && args[0] == "agent" && args[1] == "send-keys" {
					sent = true
					return nil, os.WriteFile(r.resultPath("a"), []byte("- status: done\n"), 0600)
				}
				return []byte(`{"result":{"agent":{"agent_status":"idle"}}}`), nil
			}
			err := prompt(r.ID, "a", "", false, 0)
			isBase := err != nil && strings.Contains(err.Error(), "does not resolve to a commit")
			got, _ := loadRun(r.ID)
			if tc.bad {
				if !isBase || !strings.Contains(err.Error(), r.contractPath("a")) || sent || !got.worker("a").Prompted.IsZero() {
					t.Fatalf("err=%v sent=%v", err, sent)
				}
				for _, e := range got.Events {
					if strings.Contains(e.What, "prompt") {
						t.Fatalf("prompt event recorded: %s", e.What)
					}
				}
			} else if isBase {
				t.Fatalf("valid base rejected: %v", err)
			}
		})
	}
	for _, in := range []string{"`abc1234`", "\"abc1234\"", "'abc1234'", "abc1234.", "abc1234,", "abc1234;"} {
		if got := contractBase("- base commit: " + in + "\n"); got != "abc1234" {
			t.Errorf("%s -> %q", in, got)
		}
	}
}

func TestScopeIgnoresOrchWorktrees(t *testing.T) {
	scopeEnv(t)
	outer := t.TempDir()
	scopeRepo(t, outer)
	inner := filepath.Join(outer, "b2b")
	scopeRepo(t, inner)
	// The nested repository is the outer repository's ignored child, as in a workspace.
	os.WriteFile(filepath.Join(outer, ".gitignore"), []byte("b2b/\n"), 0600)
	git(t, outer, "add", ".gitignore")
	git(t, outer, "commit", "-qm", "ignore b2b")
	wt := filepath.Join(outer, "b2b-wt-abc123-a4")
	git(t, inner, "worktree", "add", "-q", "-b", "orch/a4", wt)
	other := scopeRun(t)
	withRun(other.ID, func(r *Run) error {
		r.Workers = append(r.Workers, &Worker{Name: "a4", Cwd: wt, Worktree: wt, Branch: "orch/a4", WorktreeBase: inner, Status: "closed"})
		return nil
	})
	os.MkdirAll(filepath.Join(outer, "docs"), 0700)
	os.WriteFile(filepath.Join(outer, "docs", "x.md"), []byte("x"), 0600)
	r := scopeRun(t)
	contract := "- base commit: none\n- Owned files (glob): docs/**\n"
	addScopeWorker(t, r.ID, &Worker{Name: "a", Role: "produce", Cwd: outer, Status: "closed", Prompted: time.Now()}, contract)
	out, st, err := collectWorker(r.ID, "a")
	if err != nil || st != "done" {
		t.Fatalf("st=%s err=%v out=%s", st, err, out)
	}
	os.MkdirAll(filepath.Join(outer, "stray"), 0700)
	os.WriteFile(filepath.Join(outer, "stray", "f"), []byte("x"), 0600)
	addScopeWorker(t, r.ID, &Worker{Name: "b", Role: "produce", Cwd: outer, Status: "closed", Prompted: time.Now()}, contract)
	out, st, _ = collectWorker(r.ID, "b")
	got, _ := loadRun(r.ID)
	if st != "failed" || got.worker("b").FailCause != FailScopeViolation || strings.Contains(got.worker("b").FailDetail, "b2b-wt") {
		t.Fatalf("st=%s out=%s", st, out)
	}
}

func TestScopeAttributesConcurrentWorkers(t *testing.T) {
	for _, mode := range []string{"open", "closed-before", "task"} {
		t.Run(mode, func(t *testing.T) {
			scopeEnv(t)
			cwd := t.TempDir()
			scopeRepo(t, cwd)
			r := scopeRun(t)
			now := time.Now()
			prompted := now.Add(-time.Minute)
			switch mode {
			case "open":
				addScopeWorker(t, r.ID, &Worker{Name: "p", Role: "produce", Cwd: cwd, Status: "prompted", Started: now.Add(-2 * time.Minute)}, "- base commit: none\n- Owned files (glob): src/**\n")
			case "closed-before":
				addScopeWorker(t, r.ID, &Worker{Name: "p", Role: "produce", Cwd: cwd, Status: "closed", Started: now.Add(-3 * time.Minute), Closed: now.Add(-2 * time.Minute)}, "- base commit: none\n- Owned files (glob): src/**\n")
			case "task":
				withRun(r.ID, func(r *Run) error {
					r.Tasks = append(r.Tasks, &Task{ID: "task-1", Run: r.ID, Status: "running", Cwd: cwd, Own: []string{"src/**"}, Started: now.Add(-2 * time.Minute)})
					return nil
				})
			}
			os.MkdirAll(filepath.Join(cwd, "src"), 0700)
			os.WriteFile(filepath.Join(cwd, "src", "x.go"), []byte("x"), 0600)
			addScopeWorker(t, r.ID, &Worker{Name: "rv", Role: "verify-critical", Cwd: cwd, Status: "closed", Started: prompted, Prompted: prompted}, "- base commit: none\n- Owned files (glob): none\n")
			out, st, err := collectWorker(r.ID, "rv")
			got, _ := loadRun(r.ID)
			attributed := strings.Contains(out, "scope check excluded paths owned by another worker or task active in the same checkout")
			if err != nil || st != "done" {
				t.Fatalf("st=%s err=%v out=%s", st, err, out)
			}
			if mode == "closed-before" {
				if attributed || got.worker("rv").ScopeWarning == "" {
					t.Fatalf("closed worker attributed: %s", out)
				}
				return
			}
			want := r.ID + "/p"
			if mode == "task" {
				want = r.ID + "/task-1"
			}
			if !attributed || !strings.Contains(out, want) || got.worker("rv").ScopeWarning != "" {
				t.Fatalf("out=%s warning=%q", out, got.worker("rv").ScopeWarning)
			}
		})
	}
}

func TestReadOnlyRoleScopeWarning(t *testing.T) {
	for _, tc := range []struct {
		role     string
		worktree bool
		want     string
	}{
		{"verify-critical", false, "done"},
		{"produce", false, "failed"},
		{"verify-critical", true, "failed"},
	} {
		t.Run(tc.role, func(t *testing.T) {
			scopeEnv(t)
			cwd := t.TempDir()
			scopeRepo(t, cwd)
			r := scopeRun(t)
			w := &Worker{Name: "a", Role: tc.role, Cwd: cwd, Status: "closed", Prompted: time.Now()}
			if tc.worktree {
				wt := filepath.Join(t.TempDir(), "wt")
				git(t, cwd, "worktree", "add", "-q", "-b", "orch/a", wt)
				w.Cwd, w.Worktree, w.Branch, w.WorktreeBase, w.Committed = wt, wt, "orch/a", cwd, true
				cwd = wt
			}
			os.WriteFile(filepath.Join(cwd, "extra.txt"), []byte("x"), 0600)
			addScopeWorker(t, r.ID, w, "- base commit: none\n- Owned files (glob): owned.txt\n")
			out, st, _ := collectWorker(r.ID, "a")
			got, _ := loadRun(r.ID)
			x := got.worker("a")
			if st != tc.want {
				t.Fatalf("st=%s out=%s", st, out)
			}
			if tc.want == "done" {
				n := 0
				for _, e := range got.Events {
					if strings.HasPrefix(e.What, "scope warning a") {
						n++
					}
				}
				if !strings.Contains(x.ScopeWarning, "extra.txt") || n != 1 || x.FailCause != "" || !strings.Contains(out, "scope warning: unattributed changes outside owned files in a shared checkout; the read-only worker's status is unchanged; review these paths:") {
					t.Fatalf("x=%+v events=%d out=%s", x, n, out)
				}
			} else if x.FailCause != FailScopeViolation {
				t.Fatalf("cause=%q out=%s", x.FailCause, out)
			}
		})
	}
}
