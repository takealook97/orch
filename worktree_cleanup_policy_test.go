package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunEndWorktreeCleanupPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		setup        func(*testing.T, *Run, string, *Worker)
	}{
		{"stale merge metadata", "", nil},
		{"generated outputs", "", func(t *testing.T, _ *Run, root string, w *Worker) {
			prunePut(t, filepath.Join(w.Worktree, "node_modules", "pkg", "data"), "temporary")
			prunePut(t, filepath.Join(w.Worktree, ".next", "output"), "temporary")
			prunePut(t, filepath.Join(root, "node_modules", ".env"), "keep")
			if err := os.Symlink(filepath.Join(root, "node_modules"), filepath.Join(w.Worktree, "node_modules", "outside")); err != nil {
				t.Fatal(err)
			}
		}},
		{"unmerged despite metadata", "HEAD is not merged", func(t *testing.T, r *Run, _ string, w *Worker) {
			fixtureCommit(t, r, w, "more.txt", "not merged")
			w.Merged = true
		}},
		{"ignored env", "ignored content", func(t *testing.T, _ *Run, _ string, w *Worker) {
			putFile(t, w.Worktree, ".env", "secret")
			prunePut(t, filepath.Join(w.Worktree, "dist", "output"), "temporary")
		}},
		{"env inside generated directory", "dist/.env", func(t *testing.T, _ *Run, _ string, w *Worker) {
			prunePut(t, filepath.Join(w.Worktree, "dist", ".env"), "secret")
		}},
		{"env variant inside generated directory", "dist/pkg/.env.local", func(t *testing.T, _ *Run, _ string, w *Worker) {
			prunePut(t, filepath.Join(w.Worktree, "dist", "pkg", ".env.local"), "secret")
		}},
		{"nested repository inside generated directory", "node_modules/pkg/.git", func(t *testing.T, _ *Run, _ string, w *Worker) {
			scopeRepo(t, filepath.Join(w.Worktree, "node_modules", "pkg"))
		}},
		{"detached source HEAD", "source HEAD is detached", func(t *testing.T, _ *Run, root string, w *Worker) {
			git(t, root, "reset", "--hard", "HEAD^")
			git(t, root, "checkout", "--detach", w.Branch)
		}},
		{"ignored file named dist", "ignored content", func(t *testing.T, _ *Run, _ string, w *Worker) {
			putFile(t, w.Worktree, "dist", "keep")
		}},
		{"ignored symlink named dist", "ignored content", func(t *testing.T, _ *Run, root string, w *Worker) {
			if err := os.Symlink(root, filepath.Join(w.Worktree, "dist")); err != nil {
				t.Fatal(err)
			}
		}},
		{"nested ignored directory", "ignored content", func(t *testing.T, _ *Run, _ string, w *Worker) {
			prunePut(t, filepath.Join(w.Worktree, "nested", "dist", "output"), "keep")
		}},
		{"branch mismatch", "branch mismatch", func(t *testing.T, _ *Run, _ string, w *Worker) {
			git(t, w.Worktree, "checkout", "-qb", "different")
		}},
		{"detached HEAD", "branch mismatch", func(t *testing.T, _ *Run, _ string, w *Worker) {
			git(t, w.Worktree, "checkout", "--detach")
		}},
		{"foreign checkout", "not a linked worktree", func(t *testing.T, _ *Run, root string, w *Worker) {
			w.Worktree = filepath.Join(filepath.Dir(root), "foreign")
			scopeRepo(t, w.Worktree)
		}},
		{"replaced checkout at registered path", "replaced linked worktree", func(t *testing.T, _ *Run, _ string, w *Worker) {
			if err := os.Rename(w.Worktree, w.Worktree+"-saved"); err != nil {
				t.Fatal(err)
			}
			scopeRepo(t, w.Worktree)
		}},
		{"symlink replacing registered path", "symlinked", func(t *testing.T, _ *Run, _ string, w *Worker) {
			if err := os.Rename(w.Worktree, w.Worktree+"-saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(w.Worktree+"-saved", w.Worktree); err != nil {
				t.Fatal(err)
			}
		}},
		{"tracked changes", "tracked or untracked changes", func(t *testing.T, _ *Run, _ string, w *Worker) {
			putFile(t, w.Worktree, "owned.txt", "keep")
		}},
		{"untracked changes", "tracked or untracked changes", func(t *testing.T, _ *Run, _ string, w *Worker) {
			putFile(t, w.Worktree, "new-source.txt", "keep")
			git(t, w.Worktree, "config", "status.showUntrackedFiles", "no")
		}},
		{"hidden tracked changes", "index flags", func(t *testing.T, _ *Run, _ string, w *Worker) {
			git(t, w.Worktree, "update-index", "--assume-unchanged", "owned.txt")
			putFile(t, w.Worktree, "owned.txt", "keep")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, root, _ := worktreeFixture(t)
			w := fixtureWorktree(t, r, root, "impl")
			fixtureCommit(t, r, w, ".gitignore", "node_modules/\n.next/\ndist\n.env\n")
			git(t, root, "merge", "--no-ff", "--no-edit", w.Branch)
			if tc.setup != nil {
				tc.setup(t, r, root, w)
			}
			saveFixture(t, r)

			notes, err := closeRun(r.ID, true)
			if err != nil {
				t.Fatal(notes, err)
			}
			fresh := mustLoad(t, r.ID)
			got := fresh.worker(w.Name)
			if tc.reason != "" {
				if !strings.Contains(strings.Join(notes, "\n"), tc.reason) || got.Worktree != w.Worktree {
					t.Fatalf("expected retention (%s): %v %+v", tc.reason, notes, got)
				}
				if _, err := os.Lstat(w.Worktree); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(tc.reason, "/") {
					pruneExists(t, filepath.Join(w.Worktree, tc.reason), true)
				}
				git(t, root, "show-ref", "--verify", "refs/heads/"+w.Branch)
			} else {
				if got.Worktree != "" || !got.Merged || fresh.Status != "closed" {
					t.Fatalf("cleanup was not persisted: %v %+v", notes, got)
				}
				if _, err := os.Lstat(w.Worktree); !os.IsNotExist(err) {
					t.Fatal("worktree remains", err)
				}
				if _, err := gitOutput(root, "show-ref", "--verify", "refs/heads/"+w.Branch); err == nil {
					t.Fatal("branch remains")
				}
				if tc.name == "generated outputs" {
					pruneExists(t, filepath.Join(root, "node_modules", ".env"), true)
				}
			}
		})
	}
}

func TestMergeWorktreeCleanupChecksIgnoredContent(t *testing.T) {
	r, root, _ := worktreeFixture(t)
	w := fixtureWorktree(t, r, root, "impl")
	fixtureCommit(t, r, w, ".gitignore", ".env\ndist/\n")
	putFile(t, w.Worktree, ".env", "keep")
	prunePut(t, filepath.Join(w.Worktree, "dist", "artifact"), "temporary")

	var out bytes.Buffer
	err := mergeWorktrees(r.ID, nil, "", false, true, &out, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "ignored content") {
		t.Fatalf("merge cleanup: %v\n%s", err, out.String())
	}
	pruneExists(t, filepath.Join(w.Worktree, ".env"), true)
	if err := os.Remove(filepath.Join(w.Worktree, ".env")); err != nil {
		t.Fatal(err)
	}
	if err := mergeWorktrees(r.ID, nil, "", false, false, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	pruneExists(t, w.Worktree, false)
}

func TestWorktreeBranchOnlyRetryChecksSourceHEAD(t *testing.T) {
	r, root, _ := worktreeFixture(t)
	w := fixtureWorktree(t, r, root, "impl")
	fixtureCommit(t, r, w, "new.txt", "worker")
	git(t, root, "worktree", "remove", w.Worktree)
	w.Worktree, w.Merged = "", false
	saveFixture(t, r)

	notes, err := cleanupRunWorktreesChecked(r, false)
	if err != nil || !strings.Contains(strings.Join(notes, "\n"), "HEAD is not merged") {
		t.Fatal(notes, err)
	}
	git(t, root, "show-ref", "--verify", "refs/heads/"+w.Branch)
	git(t, root, "merge", "--no-ff", "--no-edit", w.Branch)
	notes, err = cleanupRunWorktreesChecked(r, false)
	if err != nil || len(notes) != 0 {
		t.Fatal(notes, err)
	}
	if _, err := gitOutput(root, "show-ref", "--verify", "refs/heads/"+w.Branch); err == nil {
		t.Fatal("merged branch remains")
	}
}

func TestCloseRunMissingWorktree(t *testing.T) {
	for _, registered := range []bool{false, true} {
		for _, merged := range []bool{false, true} {
			name := fmt.Sprintf("registered=%t/merged=%t", registered, merged)
			t.Run(name, func(t *testing.T) {
				r, root, _ := worktreeFixture(t)
				w := fixtureWorktree(t, r, root, "impl")
				fixtureCommit(t, r, w, "new.txt", "worker")
				if merged {
					git(t, root, "merge", "--no-ff", "--no-edit", w.Branch)
				}
				other := filepath.Join(filepath.Dir(root), "unrelated")
				git(t, root, "worktree", "add", "-b", "unrelated", other)
				if err := os.Rename(other, other+"-saved"); err != nil {
					t.Fatal(err)
				}
				if registered {
					if err := os.RemoveAll(w.Worktree); err != nil {
						t.Fatal(err)
					}
				} else {
					git(t, root, "worktree", "remove", w.Worktree)
				}
				notes, err := closeRun(r.ID, true)
				if err != nil {
					t.Fatal(notes, err)
				}
				fresh := mustLoad(t, r.ID)
				if fresh.Status != "closed" || runHoldsWorktree(fresh) == merged {
					t.Errorf("unexpected retention after run end: %v %+v", notes, fresh.worker(w.Name))
				}
				if got, err := worktreeRegistration(root, w.Worktree); err != nil || (got != "") != (registered && !merged) {
					t.Errorf("unexpected owned registration: %q %v", got, err)
				}
				if got, err := worktreeRegistration(root, other); err != nil || got == "" {
					t.Errorf("unrelated registration removed: %q %v", got, err)
				}
			})
		}
	}
}

func TestCloseRunWorktreeCleanupWithCorruptNeighbor(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(fmt.Sprintf("owned=%t", owned), func(t *testing.T) {
			r, root, _ := worktreeFixture(t)
			var w *Worker
			if owned {
				w = fixtureWorktree(t, r, root, "impl")
			}
			prunePut(t, filepath.Join(runsDir(), "corrupt", "run.json"), "{")
			notes, err := closeRun(r.ID, true)
			if !owned {
				if err != nil || mustLoad(t, r.ID).Status != "closed" {
					t.Fatal(notes, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), `cannot verify writer state for run "corrupt"`) {
				t.Fatal(notes, err)
			}
			pruneExists(t, w.Worktree, true)
			git(t, root, "show-ref", "--verify", "refs/heads/"+w.Branch)
		})
	}
}
