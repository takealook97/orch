package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuotaRetryDiscardKeepsOldBranch(t *testing.T) {
	r := launchHerdr(t)
	root, wt := launchRepo(t, r, "impl")
	old := "orch/" + r.ID + "/impl"
	git(t, root, "worktree", "add", "-b", old, wt, "HEAD")
	git(t, root, "worktree", "remove", wt)
	if err := withRun(r.ID, func(cur *Run) error {
		cur.Workers = append(cur.Workers, &Worker{Name: "impl", Status: "closed", Worktree: wt, Branch: old, WorktreeBase: root})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", ".profile")
	coolSame(t, "codex", filepath.Join(wt, ".profile"), "codex-high-l")
	_, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: "impl", Role: roleProduce, Account: "same", Cwd: root, Worktree: wt})
	if err == nil || !strings.Contains(err.Error(), "quota exhausted") {
		t.Fatalf("expected quota refusal: %v", err)
	}
	if strings.TrimSpace(git(t, root, "branch", "--list", old)) == "" {
		t.Errorf("deleted preexisting branch %s", old)
	}
	fresh := "orch/" + r.ID + "-impl"
	if strings.TrimSpace(git(t, root, "branch", "--list", fresh)) != "" {
		t.Errorf("left newly created branch %s", fresh)
	}
}

func TestQuotaFailedAddLeavesNothing(t *testing.T) {
	t.Run("hook failure removes what the add created", func(t *testing.T) {
		r := launchHerdr(t)
		root, wt := launchRepo(t, r, "impl")
		hook := filepath.Join(root, ".git", "hooks", "post-checkout")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 7\n"), 0700); err != nil {
			t.Fatal(err)
		}
		_, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: "impl", Role: roleProduce, Account: "same", Cwd: root})
		if err == nil || !strings.Contains(err.Error(), "exit status 7") || strings.Contains(err.Error(), "worktree left") {
			t.Fatalf("expected hook error: %v", err)
		}
		assertDiscarded(t, r, root, wt, "impl")
	})
	t.Run("existing branch is untouched when the add refuses it", func(t *testing.T) {
		r := launchHerdr(t)
		root, wt := launchRepo(t, r, "impl")
		branch := "orch/" + r.ID + "/impl"
		git(t, root, "branch", branch, "HEAD")
		_, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: "impl", Role: roleProduce, Account: "same", Cwd: root})
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("expected branch exists error: %v", err)
		}
		if strings.TrimSpace(git(t, root, "branch", "--list", branch)) == "" {
			t.Errorf("deleted preexisting branch %s", branch)
		}
		if _, err := os.Stat(wt); !os.IsNotExist(err) {
			t.Errorf("worktree directory exists: %v", err)
		}
	})
}

func TestQuotaProfileComputedOncePerSpawn(t *testing.T) {
	r := launchHerdr(t)
	cwd := canonicalRoot(t.TempDir())
	link := filepath.Join(cwd, "profile")
	first, cooled := canonicalRoot(t.TempDir()), canonicalRoot(t.TempDir())
	if err := os.Symlink(first, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", "profile")
	coolSame(t, "codex", cooled, "codex-high-l")
	run := herdrRun
	herdrRun = func(args ...string) ([]byte, error) {
		if strings.Join(args[:2], " ") == "pane split" {
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(cooled, link); err != nil {
				t.Fatal(err)
			}
		}
		return run(args...)
	}
	w, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: "scout", Role: roleRecon, Account: "same", Cwd: cwd})
	if err == nil && w.QuotaProfile == cooled {
		t.Fatalf("spawn launched and recorded the cooling profile %s after checking %s", w.QuotaProfile, first)
	}
}
