package main

import (
	"io"
	"os"
	"os/exec"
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

func branchPresent(root, branch string) bool {
	return exec.Command("git", "-C", root, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).Run() == nil
}

func TestQuotaFailedAddQuotedPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	scopeRepo(t, root)
	wt := filepath.Join(filepath.Dir(root), "dest\nquoted")
	hook := filepath.Join(root, ".git", "hooks", "post-checkout")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := prepareWorktree("run", "impl", root, wt, false, io.Discard)
	if err == nil {
		t.Fatal("expected prepare failure")
	}
	if _, statErr := os.Stat(wt); !os.IsNotExist(statErr) {
		t.Errorf("worktree remains: %v; add error %v", statErr, err)
	}
	if branchPresent(root, "orch/run-impl") {
		t.Error("branch remains")
	}
}

func TestQuotaDiscardConcurrentAdd(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	root := canonicalRoot(filepath.Join(t.TempDir(), "repo"))
	scopeRepo(t, root)
	root = canonicalRoot(root)
	wt := filepath.Join(filepath.Dir(root), "dest")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", realGit)
	bin := t.TempDir()
	shim := `#!/bin/sh
if [ "$3" = worktree ] && [ "$4" = add ] && [ "$6" = orch/run-impl ]; then
  "$REAL_GIT" -C "$2" worktree add -b concurrent "$5" HEAD || exit 99
fi
exec "$REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, err = prepareWorktree("run", "impl", root, wt, false, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "already exists") || !branchPresent(root, "concurrent") {
		t.Fatalf("fixture did not establish the competing add: %v", err)
	}
	if _, statErr := os.Stat(wt); statErr != nil {
		t.Fatalf("the losing add removed the competing checkout: %v; add error %v", statErr, err)
	}
}

func TestQuotaDiscardRetargetedParent(t *testing.T) {
	parent := canonicalRoot(t.TempDir())
	root := filepath.Join(parent, "repo")
	scopeRepo(t, root)
	a, b, link := filepath.Join(parent, "a"), filepath.Join(parent, "b"), filepath.Join(parent, "link")
	for _, dir := range []string{a, b} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(b, "dest")
	git(t, root, "worktree", "add", "-b", "old", old, "HEAD")
	t.Setenv("REVIEW_LINK", link)
	t.Setenv("REVIEW_B", b)
	hook := "#!/bin/sh\nln -sfn \"$REVIEW_B\" \"$REVIEW_LINK\"\n"
	if err := os.WriteFile(filepath.Join(root, ".git", "hooks", "post-checkout"), []byte(hook), 0700); err != nil {
		t.Fatal(err)
	}
	state, err := prepareWorktree("run", "impl", root, filepath.Join(link, "dest"), false, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	discardErr := discardWorktree(state)
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("discard removed preexisting worktree %s: %v; discard error %v", old, err, discardErr)
	}
}

func TestQuotaProfileOncePerKind(t *testing.T) {
	for _, useDifferentKind := range []bool{false, true} {
		name := "same-kind-profile-stays-cooling"
		if useDifferentKind {
			name = "cross-kind-stores-chosen-profile"
		}
		t.Run(name, func(t *testing.T) {
			r := launchHerdr(t)
			cwd := canonicalRoot(t.TempDir())
			link := filepath.Join(cwd, "profile")
			cooled, fresh := canonicalRoot(t.TempDir()), canonicalRoot(t.TempDir())
			if err := os.Symlink(cooled, link); err != nil {
				t.Fatal(err)
			}
			t.Setenv("REVIEW_LINK", link)
			t.Setenv("REVIEW_FRESH", fresh)
			claude := "printf 'LABEL=same\\nCLAUDE_CONFIG_DIR=%s\\n' \"$REVIEW_FRESH\""
			if !useDifferentKind {
				claude = "ln -sfn \"$REVIEW_FRESH\" \"$REVIEW_LINK\"; return 1"
			}
			t.Setenv("ORCH_ACCOUNT_CMD", "f() { case \"$1\" in codex) printf 'LABEL=same\\nCODEX_HOME=profile\\n';; claude) "+claude+";; *) echo LABEL=available;; esac; }; f")
			coolSame(t, "codex", cooled, "codex-low-h")
			w, err := spawn(spawnOpts{Run: r.ID, Key: "codex-low-h", Name: "scout", Role: roleRecon, Purpose: "explore", Account: "hook", Cwd: cwd, QuotaReroute: true})
			if err != nil {
				t.Fatal(err)
			}
			if useDifferentKind {
				if w.Kind != "claude" || w.QuotaProfile != fresh {
					t.Fatalf("wrong chosen identity: %s %s", w.Kind, w.QuotaProfile)
				}
			} else if w.Kind == "codex" {
				t.Fatalf("fallback recomputed the cooling account's identity and launched %s with %s", w.Key, w.QuotaProfile)
			}
		})
	}
}

func TestQuotaDiscardOwnership(t *testing.T) {
	setup := func(t *testing.T) (string, string) {
		root := canonicalRoot(filepath.Join(t.TempDir(), "repo"))
		scopeRepo(t, root)
		root = canonicalRoot(root)
		return root, filepath.Join(filepath.Dir(root), "dest")
	}
	t.Run("add fails before creating anything", func(t *testing.T) {
		root, _ := setup(t)
		wt := filepath.Join(root, ".git", "HEAD", "invalid-child")
		_, err := prepareWorktree("run", "impl", root, wt, false, io.Discard)
		if err == nil || strings.Contains(err.Error(), "left") || branchPresent(root, "orch/run-impl") {
			t.Fatalf("unexpected state: %v", err)
		}
	})
	t.Run("plain directory is untouched", func(t *testing.T) {
		root, wt := setup(t)
		if err := os.Mkdir(wt, 0700); err != nil {
			t.Fatal(err)
		}
		_, err := prepareWorktree("run", "impl", root, wt, false, io.Discard)
		if err == nil || strings.Contains(err.Error(), "left") || branchPresent(root, "orch/run-impl") {
			t.Fatalf("unexpected state: %v", err)
		}
		if _, err := os.Stat(wt); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("hook failure removes both", func(t *testing.T) {
		root, wt := setup(t)
		if err := os.WriteFile(filepath.Join(root, ".git", "hooks", "post-checkout"), []byte("#!/bin/sh\nexit 7\n"), 0700); err != nil {
			t.Fatal(err)
		}
		_, err := prepareWorktree("run", "impl", root, wt, false, io.Discard)
		if err == nil || strings.Contains(err.Error(), "left") {
			t.Fatalf("unexpected: %v", err)
		}
		if _, e := os.Stat(wt); !os.IsNotExist(e) || branchPresent(root, "orch/run-impl") {
			t.Fatal("checkout or branch remains")
		}
	})
	t.Run("dirty checkout stays and is named", func(t *testing.T) {
		root, wt := setup(t)
		if err := os.WriteFile(filepath.Join(root, ".git", "hooks", "post-checkout"), []byte("#!/bin/sh\necho x > untracked\nexit 7\n"), 0700); err != nil {
			t.Fatal(err)
		}
		_, err := prepareWorktree("run", "impl", root, wt, false, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "worktree left at "+wt+" (branch orch/run-impl)") {
			t.Fatalf("missing note: %v", err)
		}
	})
	t.Run("HEAD elsewhere leaves the directory", func(t *testing.T) {
		for _, mode := range []string{"detached", "other-branch", "branch-checked-out-elsewhere"} {
			root, wt := setup(t)
			state, err := prepareWorktree("run", "impl", root, wt, false, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "detached":
				git(t, wt, "checkout", "--detach")
			case "other-branch":
				git(t, wt, "checkout", "-b", "other")
			default:
				git(t, wt, "checkout", "--detach")
				git(t, root, "worktree", "add", filepath.Join(filepath.Dir(root), "elsewhere"), "orch/run-impl")
			}
			derr := discardWorktree(state)
			if _, e := os.Stat(wt); e != nil {
				t.Fatalf("directory touched (%s): %v", mode, e)
			}
			if mode == "branch-checked-out-elsewhere" {
				if derr == nil || !strings.Contains(derr.Error(), "branch orch/run-impl left") || !branchPresent(root, "orch/run-impl") {
					t.Fatalf("%s: expected the branch named as left: %v", mode, derr)
				}
			} else if want := "checkout at " + wt + " left in place (HEAD is not orch/run-impl)"; derr == nil || !strings.Contains(derr.Error(), want) || strings.Contains(derr.Error(), "branch orch/run-impl left") || branchPresent(root, "orch/run-impl") {
				t.Fatalf("%s: own unchecked-out branch should be deleted and the directory named: %v", mode, derr)
			}
		}
	})
}
