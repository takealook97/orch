package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuotaDiscardSameBranchConcurrentAdd(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	for _, samePath := range []bool{true, false} {
		name := "elsewhere"
		if samePath {
			name = "same-path"
		}
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(canonicalRoot(t.TempDir()), "repo")
			scopeRepo(t, root)
			target := filepath.Join(filepath.Dir(root), "dest")
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("REAL_GIT", realGit)
			t.Setenv("COMPETING_PATH", target)
			if !samePath {
				t.Setenv("COMPETING_PATH", filepath.Join(filepath.Dir(root), "other"))
			}
			t.Setenv("COMPETING_REMOVE", map[bool]string{true: "", false: "1"}[samePath])
			bin := t.TempDir()
			// The competing client creates the same branch just before this call's own
			// git branch runs.
			script := `#!/bin/sh
if [ "$3" = branch ] && [ "$4" = orch/run-impl ]; then
  "$REAL_GIT" -C "$2" worktree add -b "$4" "$COMPETING_PATH" HEAD || exit 99
  if [ -n "$COMPETING_REMOVE" ]; then
    "$REAL_GIT" -C "$2" worktree remove "$COMPETING_PATH" || exit 98
  fi
fi
exec "$REAL_GIT" "$@"
`
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			_, err = prepareWorktree("run", "impl", root, target, false, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "already exists") || strings.Contains(strings.ReplaceAll(err.Error(), "may have been created and was left", ""), "left") {
				t.Fatalf("fixture: %v", err)
			}
			if samePath {
				if _, e := os.Stat(target); e != nil {
					t.Errorf("competing checkout removed: %v", e)
				}
			}
			if !branchPresent(root, "orch/run-impl") {
				t.Errorf("competing branch removed; original error: %v", err)
			}
		})
	}
}

func TestQuotaLeftoverNote(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	for _, mode := range []string{"detached", "ambiguous-short-ref"} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(canonicalRoot(t.TempDir()), "repo")
			scopeRepo(t, root)
			target := filepath.Join(filepath.Dir(root), "dest")
			hook := "#!/bin/sh\ngit update-ref --no-deref HEAD HEAD || exit 99\nexit 7\n"
			if mode == "ambiguous-short-ref" {
				git(t, root, "tag", "orch/run-impl")
				hook = "#!/bin/sh\nexit 7\n"
			}
			if err := os.WriteFile(filepath.Join(root, ".git", "hooks", "post-checkout"), []byte(hook), 0700); err != nil {
				t.Fatal(err)
			}
			_, err := prepareWorktree("run", "impl", root, target, false, io.Discard)
			if err == nil {
				t.Fatal("expected failure")
			}
			_, statErr := os.Stat(target)
			switch mode {
			case "detached":
				want := "path " + target + " left in place (not a checkout of orch/run-impl)"
				if statErr != nil || !strings.Contains(err.Error(), want) || branchPresent(root, "orch/run-impl") {
					t.Errorf("want the directory left and named, branch deleted (stat %v, branch %v): %v", statErr, branchPresent(root, "orch/run-impl"), err)
				}
			default:
				if !os.IsNotExist(statErr) || branchPresent(root, "orch/run-impl") || strings.Contains(err.Error(), "left") {
					t.Errorf("a same-name tag must not stop the removal (stat %v, branch %v): %v", statErr, branchPresent(root, "orch/run-impl"), err)
				}
			}
		})
	}
}

func TestQuotaCreationOwnership(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	setup := func(t *testing.T) (string, string) {
		root := filepath.Join(canonicalRoot(t.TempDir()), "repo")
		scopeRepo(t, root)
		return root, filepath.Join(filepath.Dir(root), "dest")
	}
	t.Run("branch exists before the call", func(t *testing.T) {
		root, wt := setup(t)
		other := filepath.Join(filepath.Dir(root), "theirs")
		git(t, root, "worktree", "add", "-b", "orch/run-impl", other, "HEAD")
		_, err := prepareWorktree("run", "impl", root, wt, false, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "already exists") || strings.Contains(err.Error(), "left") {
			t.Fatalf("unexpected: %v", err)
		}
		if _, e := os.Stat(other); e != nil || !branchPresent(root, "orch/run-impl") {
			t.Fatal("the other checkout or branch was touched")
		}
		if _, e := os.Stat(wt); !os.IsNotExist(e) {
			t.Fatal("a checkout was created")
		}
	})
	t.Run("path is a plain directory when the add runs", func(t *testing.T) {
		root, wt := setup(t)
		if err := os.Mkdir(wt, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "keep"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := prepareWorktree("run", "impl", root, wt, false, io.Discard)
		if err == nil || strings.Contains(err.Error(), "left") || strings.Contains(err.Error(), wt+" ") && strings.Contains(err.Error(), "left in place") {
			t.Fatalf("unexpected: %v", err)
		}
		if _, e := os.Stat(filepath.Join(wt, "keep")); e != nil {
			t.Fatal("the directory was touched")
		}
		if branchPresent(root, "orch/run-impl") {
			t.Fatal("own branch remains")
		}
	})
	t.Run("same-name tag, hook failure removes both", func(t *testing.T) {
		root, wt := setup(t)
		git(t, root, "tag", "orch/run-impl")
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
}

// The two-command form leaves the same commit and branch.<name> configuration as the
// single git worktree add -b did, for a local and a remote-tracking start point.
func TestQuotaTwoCommandCreationMatchesSingle(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	dir := canonicalRoot(t.TempDir())
	origin := filepath.Join(dir, "origin")
	scopeRepo(t, origin)
	main := strings.TrimSpace(git(t, origin, "rev-parse", "--abbrev-ref", "HEAD"))
	git(t, origin, "branch", "feature", "HEAD")
	clone := func(name string) string {
		path := filepath.Join(dir, name)
		git(t, dir, "clone", "-q", origin, path)
		return path
	}
	for _, start := range []string{main, "origin/feature"} {
		control, subject := clone("control"+strings.ReplaceAll(start, "/", "-")), clone("subject"+strings.ReplaceAll(start, "/", "-"))
		git(t, control, "worktree", "add", "-b", "orch/x", filepath.Join(dir, "c-"+strings.ReplaceAll(start, "/", "-")), start)
		git(t, subject, "branch", "orch/x", start)
		git(t, subject, "worktree", "add", filepath.Join(dir, "s-"+strings.ReplaceAll(start, "/", "-")), "orch/x")
		got := git(t, subject, "rev-parse", "orch/x") + branchConfig(subject)
		want := git(t, control, "rev-parse", "orch/x") + branchConfig(control)
		if start != main && !strings.Contains(want, "remote origin") {
			t.Fatalf("control has no tracking configuration to compare: %q", want)
		}
		if got != want {
			t.Errorf("start %s: two commands differ from the single one:\n%s\nwant\n%s", start, got, want)
		}
	}
}

// branchConfig prints the branch.orch/x.* settings; git config exits 1 when none exist.
func branchConfig(repo string) string {
	out, _ := exec.Command("git", "-C", repo, "config", "--get-regexp", `^branch\.orch/x\.`).Output()
	return string(out)
}

// A failed git branch that still wrote the ref is named; nothing is deleted.
func TestQuotaBranchCreationFailureNamesBranch(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	root := filepath.Join(canonicalRoot(t.TempDir()), "repo")
	scopeRepo(t, root)
	target := filepath.Join(filepath.Dir(root), "dest")
	git(t, root, "config", "branch.autoSetupMerge", "always")
	if err := os.WriteFile(filepath.Join(root, ".git", "config.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := prepareWorktree("run", "impl", root, target, false, io.Discard)
	if err == nil {
		t.Fatal("expected prepare failure")
	}
	exists := branchPresent(root, "orch/run-impl")
	named := strings.Contains(err.Error(), "branch orch/run-impl may have been created and was left")
	if exists != named {
		t.Errorf("branch present %v but named %v: %v", exists, named, err)
	}
	if !exists {
		t.Skipf("this Git did not write the ref before failing: %v", err)
	}
}

// A path that this call did not prove to be its own checkout is named neutrally and kept.
func TestQuotaForeignPathNote(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"file", "foreign-worktree", "unrelated-directory"} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(canonicalRoot(t.TempDir()), "repo")
			scopeRepo(t, root)
			target := filepath.Join(filepath.Dir(root), "dest")
			bin := t.TempDir()
			t.Setenv("REAL_GIT", realGit)
			t.Setenv("MODE", mode)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			shim := `#!/bin/sh
if [ "$3" = worktree ] && [ "$4" = add ] && [ "$6" = orch/run-impl ]; then
  case "$MODE" in
    file) touch "$5" || exit 98;;
    foreign-worktree) "$REAL_GIT" -C "$2" worktree add -b foreign "$5" HEAD || exit 98;;
    unrelated-directory) mkdir "$5" && touch "$5/keep" || exit 98;;
  esac
fi
exec "$REAL_GIT" "$@"
`
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0700); err != nil {
				t.Fatal(err)
			}
			_, err := prepareWorktree("run", "impl", root, target, false, io.Discard)
			if err == nil {
				t.Fatal("expected prepare failure")
			}
			if _, e := os.Lstat(target); e != nil {
				t.Errorf("the competing path was removed: %v", e)
			}
			if branchPresent(root, "orch/run-impl") {
				t.Error("own branch remains")
			}
			if want := "; path " + target + " left in place (not a checkout of orch/run-impl)"; !strings.Contains(err.Error(), want) {
				t.Errorf("want the neutral note %q: %v", want, err)
			}
			if strings.Contains(err.Error(), "checkout at") {
				t.Errorf("old wording: %v", err)
			}
		})
	}
}
