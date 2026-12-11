package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestRemoveWorktreeProbesRetainedTerminalOfClosedWorker(t *testing.T) {
	for _, tc := range []struct {
		name, status, pane string
		closed             bool
		probe              error
		wantWriter         bool
	}{
		{"closed done, probe clear", "done", "", true, nil, false},
		{"closed done, probe live", "done", "", true, errWorktreeWriter, true},
		{"not closed, terminal kept", "done", "", false, nil, true},
		{"running with pane", "working", "p1", true, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, root, _ := worktreeFixture(t)
			w := fixtureWorktree(t, r, root, "w")
			w.Status, w.Pane, w.Terminal = tc.status, tc.pane, "t1"
			if !tc.closed {
				w.Closed = time.Time{}
			}
			e := worktreeEntries(r)[0]
			if !e.Busy {
				t.Fatal("fixture worker should look busy")
			}
			dir, branch := w.Worktree, w.Branch
			err := removeWorktree(r.ID, e, io.Discard, func(string) error { return tc.probe })
			if got := errors.Is(err, errWorktreeWriter); got != tc.wantWriter {
				t.Fatalf("err=%v, want writer=%v", err, tc.wantWriter)
			}
			if tc.wantWriter {
				return
			}
			if err != nil {
				t.Fatalf("removal failed: %v", err)
			}
			if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("checkout still present: %v", statErr)
			}
			if branchPresent(root, branch) {
				t.Fatal("branch still present")
			}
		})
	}
}

// Fails on 40ad06a: the empty-dir busy entry skipped the probe and lost its branch.
func TestRemoveWorktreeRejectsProbedBranchOnlyEntry(t *testing.T) {
	r, root, _ := worktreeFixture(t)
	w := fixtureWorktree(t, r, root, "w")
	if out, err := exec.Command("git", "-C", root, "worktree", "remove", "--", w.Worktree).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	w.Terminal, w.Worktree = "t1", ""
	e := worktreeEntries(r)[0]
	if !e.Busy {
		t.Fatal("fixture worker should look busy")
	}
	err := removeWorktree(r.ID, e, io.Discard, func(string) error { return nil })
	if !errors.Is(err, errWorktreeWriter) {
		t.Fatalf("err=%v, want writer", err)
	}
	if !branchPresent(root, w.Branch) {
		t.Fatal("branch was deleted")
	}
}

// Fails on 40ad06a: a probe that saw the checkout missing was not repeated once it reappeared.
func TestRemoveWorktreeReprobesExistingCheckout(t *testing.T) {
	r, root, _ := worktreeFixture(t)
	w := fixtureWorktree(t, r, root, "w")
	w.Terminal = "t1"
	e := worktreeEntries(r)[0]
	calls := 0
	err := removeWorktree(r.ID, e, io.Discard, func(string) error {
		calls++
		if calls == 1 {
			return nil
		}
		return errWorktreeWriter
	})
	if !errors.Is(err, errWorktreeWriter) {
		t.Fatalf("err=%v calls=%d, want writer", err, calls)
	}
	if _, statErr := os.Lstat(w.Worktree); statErr != nil {
		t.Fatalf("checkout removed: %v", statErr)
	}
}
