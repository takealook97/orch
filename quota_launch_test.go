package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// launchHerdr extends the overflow fixture with the session calls a full spawn makes.
func launchHerdr(t *testing.T) *Run {
	t.Helper()
	r, f := overflowFixture(t)
	t.Setenv("ORCH_QUOTA_COOLDOWN", "")
	timings.TrustSettlePrompt = 0
	timings.KeyGap = 0
	herdrRun = func(args ...string) ([]byte, error) {
		switch strings.Join(args[:2], " ") {
		case "pane send-text", "agent send-keys":
			return []byte(`{"result":{}}`), nil
		case "pane read", "agent read":
			return []byte(`{"result":{"text":"[orch worker]"}}`), nil
		}
		return f.run(args...)
	}
	return r
}

// launchRepo makes a repository with a committed .profile directory and records a
// live writer in it, so a produce spawn there gets an automatic worktree. It returns
// the checkout and the worktree a spawn named name will get.
func launchRepo(t *testing.T, r *Run, name string) (string, string) {
	t.Helper()
	stubPaneAlive(t, func(string) (bool, error) { return true, nil })
	root := filepath.Join(t.TempDir(), "repo")
	scopeRepo(t, root)
	if err := os.MkdirAll(filepath.Join(root, ".profile"), 0700); err != nil {
		t.Fatal(err)
	}
	putFile(t, root, ".profile/config", "x")
	git(t, root, "add", ".")
	git(t, root, "commit", "-qm", "profile")
	root = canonicalRoot(root)
	if err := withRun(r.ID, func(cur *Run) error {
		cur.Workers = append(cur.Workers, &Worker{Name: "writer", Role: roleProduce, Pane: "live", Status: "prompted", Cwd: root})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(filepath.Dir(root), "repo-wt-"+r.ID[len(r.ID)-6:]+"-"+name)
	return root, wt
}

func coolSame(t *testing.T, kind, profile, key string) {
	t.Helper()
	if err := recordQuota(kind, "same", profile, key, "", "r/old", time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaGateUsesFinalLaunchDir(t *testing.T) {
	t.Run("cooling launch profile refuses", func(t *testing.T) {
		r := launchHerdr(t)
		root, wt := launchRepo(t, r, "impl")
		t.Setenv("CODEX_HOME", ".profile")
		coolSame(t, "codex", filepath.Join(wt, ".profile"), "codex-high-l")
		_, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: "impl", Role: roleProduce, Account: "same", Cwd: root})
		if err == nil || !strings.Contains(err.Error(), "quota exhausted") {
			t.Fatalf("spawn not refused for the launch profile: %v", err)
		}
	})
	t.Run("cooling checkout profile does not refuse", func(t *testing.T) {
		r := launchHerdr(t)
		root, wt := launchRepo(t, r, "impl")
		t.Setenv("CODEX_HOME", ".profile")
		coolSame(t, "codex", filepath.Join(root, ".profile"), "codex-high-l")
		w, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: "impl", Role: roleProduce, Account: "same", Cwd: root})
		if err != nil {
			t.Fatalf("spawn refused on the checkout's profile: %v", err)
		}
		want, err := filepath.EvalSymlinks(filepath.Join(wt, ".profile"))
		if err != nil {
			t.Fatal(err)
		}
		if w.Worktree != wt || w.QuotaProfile != want {
			t.Fatalf("worktree %s profile %s, want %s %s", w.Worktree, w.QuotaProfile, wt, want)
		}
	})
}

// assertDiscarded checks that a spawn left no worktree, branch or worker behind.
func assertDiscarded(t *testing.T, r *Run, root, wt, name string) {
	t.Helper()
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Errorf("worktree directory still exists: %v", err)
	}
	if strings.Contains(git(t, root, "worktree", "list", "--porcelain"), wt) {
		t.Error("worktree still registered")
	}
	if out := git(t, root, "branch", "--list", "orch/"+r.ID+"/"+name); strings.TrimSpace(out) != "" {
		t.Errorf("branch still exists: %s", out)
	}
	if loaded, _ := loadRun(r.ID); loaded.worker(name) != nil {
		t.Error("refused worker recorded")
	}
}

func TestQuotaRefusalRemovesFreshWorktree(t *testing.T) {
	t.Run("quota refusal", func(t *testing.T) {
		r := launchHerdr(t)
		root, wt := launchRepo(t, r, "impl")
		t.Setenv("CODEX_HOME", ".profile")
		coolSame(t, "codex", filepath.Join(wt, ".profile"), "codex-high-l")
		_, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: "impl", Role: roleProduce, Account: "same", Cwd: root})
		if err == nil || !strings.Contains(err.Error(), "quota exhausted") || strings.Contains(err.Error(), "worktree left") {
			t.Fatalf("refusal: %v", err)
		}
		assertDiscarded(t, r, root, wt, "impl")
	})
	t.Run("launch failure", func(t *testing.T) {
		r := launchHerdr(t)
		root, wt := launchRepo(t, r, "impl")
		quotaSpawnHerdr(t) // every launch call fails
		if _, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: "impl", Role: roleProduce, Account: "same", Cwd: root}); err == nil {
			t.Fatal("spawn succeeded")
		}
		assertDiscarded(t, r, root, wt, "impl")
	})
	t.Run("existing worktree kept", func(t *testing.T) {
		r := launchHerdr(t)
		root, _ := launchRepo(t, r, "impl")
		mine := filepath.Join(filepath.Dir(root), "mine")
		git(t, root, "worktree", "add", "-q", "-b", "mine", mine, "HEAD")
		mine = canonicalRoot(mine)
		t.Setenv("CODEX_HOME", ".profile")
		coolSame(t, "codex", filepath.Join(mine, ".profile"), "codex-high-l")
		_, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: "impl", Role: roleProduce, Account: "same", Cwd: root, Worktree: mine})
		if err == nil || !strings.Contains(err.Error(), "quota exhausted") {
			t.Fatalf("refusal: %v", err)
		}
		if _, err := os.Stat(filepath.Join(mine, ".profile", "config")); err != nil {
			t.Fatalf("existing worktree touched: %v", err)
		}
		if strings.TrimSpace(git(t, root, "branch", "--list", "mine")) == "" {
			t.Fatal("existing branch removed")
		}
	})
	t.Run("removal failure is reported", func(t *testing.T) {
		r := launchHerdr(t)
		root, wt := launchRepo(t, r, "impl")
		// The new worktree gets an untracked file, so a removal without force fails.
		hook := filepath.Join(root, ".git", "hooks", "post-checkout")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\necho junk > untracked.txt\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CODEX_HOME", ".profile")
		coolSame(t, "codex", filepath.Join(wt, ".profile"), "codex-high-l")
		_, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: "impl", Role: roleProduce, Account: "same", Cwd: root})
		if err == nil || !strings.Contains(err.Error(), "quota exhausted") {
			t.Fatalf("refusal: %v", err)
		}
		suffix := "; worktree left at " + wt + " (branch orch/" + r.ID + "/impl): "
		if !strings.Contains(err.Error(), suffix) {
			t.Fatalf("error %q lacks %q", err, suffix)
		}
		if _, serr := os.Stat(filepath.Join(wt, "untracked.txt")); serr != nil {
			t.Fatalf("worktree forced away: %v", serr)
		}
	})
}

// countingHook makes ORCH_ACCOUNT_CMD log one line per call and answer <kind>-user.
func countingHook(t *testing.T) string {
	t.Helper()
	log := filepath.Join(t.TempDir(), "calls")
	t.Setenv("ORCH_ACCOUNT_CMD", `f() { echo "$1 $(date +%s)" >> '`+log+`'; echo "LABEL=$1-user"; }; f`)
	return log
}

func hookCalls(t *testing.T, log string) map[string]int {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	calls := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if kind, _, ok := strings.Cut(line, " "); ok {
			calls[kind]++
		}
	}
	return calls
}

func TestQuotaFallbackResolvesOncePerKind(t *testing.T) {
	r := launchHerdr(t)
	log := countingHook(t)
	if err := recordQuota("codex", "codex-user", "", "codex-low-h", "", "r/old", time.Now()); err != nil {
		t.Fatal(err)
	}
	w, err := spawn(spawnOpts{Run: r.ID, Key: "codex-low-h", Name: "scout", Role: roleRecon, Purpose: "explore", Account: "hook", Cwd: t.TempDir(), QuotaReroute: true})
	if err != nil {
		t.Fatal(err)
	}
	calls := hookCalls(t, log)
	for kind, n := range calls {
		if n > 1 {
			t.Errorf("hook ran %d times for %s: %v", n, kind, calls)
		}
	}
	if w.Kind == "codex" || w.Account != w.Kind+"-user" || calls[w.Kind] != 1 {
		t.Fatalf("worker %s on %s account %s, calls %v", w.Key, w.Kind, w.Account, calls)
	}
}

func TestQuotaRefusalSkipsCandidateHooks(t *testing.T) {
	for _, mode := range []string{"hook", "best"} {
		t.Run(mode, func(t *testing.T) {
			r := launchHerdr(t)
			quotaSpawnHerdr(t)
			log := countingHook(t)
			if err := recordQuota("codex", "codex-user", "", "codex-low-h", "", "r/old", time.Now()); err != nil {
				t.Fatal(err)
			}
			_, err := spawn(spawnOpts{Run: r.ID, Key: "codex-low-h", Name: "scout", Role: roleRecon, Purpose: "explore", Account: mode, Cwd: t.TempDir()})
			if err == nil || !strings.Contains(err.Error(), "next in explore chain: ") || !strings.Contains(err.Error(), " (account not checked); rerun with --model ") {
				t.Fatalf("refusal: %v", err)
			}
			if calls := hookCalls(t, log); len(calls) != 1 || calls["codex"] != 1 {
				t.Fatalf("hook calls %v, want only the requested key's", calls)
			}
		})
	}
}

func TestQuotaFallbackAutoUsesPaneAccount(t *testing.T) {
	setup := func(t *testing.T) (spawnOpts, Model, Account, string) {
		quotaHome(t)
		t.Setenv("CODEX_HOME", t.TempDir())
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
		for _, k := range []string{"codex", "claude", "agy"} {
			acc := sameAccount(k)
			if err := recordQuota(k, acc.Label, accountProfile(k, acc, ""), k, "", "r/"+k, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		m, _ := modelByKey("gemini-medium-m")
		acc, path, err := paneAccount("auto", m.Kind, nil)
		if err != nil {
			t.Fatal(err)
		}
		return spawnOpts{Name: "scout", Role: roleRecon, Purpose: "web", Account: "auto", QuotaReroute: true}, m, acc, path
	}
	t.Run("no wrapper on PATH", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		o, m, acc, path := setup(t)
		// Every kind is cooling under its own provider login: nothing to start instead.
		got, ev, err := quotaGate(o, m, acc, path, "", nil, nil, time.Now())
		if err != nil || got.Model.Key != m.Key || ev != "" {
			t.Fatalf("rerouted onto a cooling login: %v %s %q", err, got.Model.Key, ev)
		}
		// Lift the Claude stop: the walk now chooses a Claude key on its provider login.
		if err := os.Remove(quotaPath()); err != nil {
			t.Fatal(err)
		}
		agy := sameAccount("agy")
		if err := recordQuota("agy", agy.Label, "", m.Key, "", "r/agy", time.Now()); err != nil {
			t.Fatal(err)
		}
		codex := sameAccount("codex")
		if err := recordQuota("codex", codex.Label, accountProfile("codex", codex, ""), "codex", "", "r/codex", time.Now()); err != nil {
			t.Fatal(err)
		}
		got, _, err = quotaGate(o, m, acc, path, "", nil, nil, time.Now())
		if err != nil || got.Model.Kind != "claude" || got.Account.Label != "same" || got.Path != "" {
			t.Fatalf("walk: %v %s %+v %q", err, got.Model.Key, got.Account, got.Path)
		}
	})
	t.Run("wrapper on PATH", func(t *testing.T) {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "cr"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		o, m, acc, path := setup(t)
		got, ev, err := quotaGate(o, m, acc, path, "", nil, nil, time.Now())
		if err != nil || got.Model.Kind == "agy" || got.Account.Label != "cr" || got.Path != filepath.Join(bin, "cr") || ev == "" {
			t.Fatalf("walk skipped a launch whose label names no single login: %v %s %+v %q", err, got.Model.Key, got.Account, got.Path)
		}
	})
}
