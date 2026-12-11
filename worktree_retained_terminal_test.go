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

// A branch-only entry of a closed worker is decided by probing its retained terminal.
func TestRemoveWorktreeProbesBranchOnlyEntry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		checkPanes bool
		alive      func(string) (bool, error)
		wantWriter bool
	}{
		{"probe not live", true, func(string) (bool, error) { return false, nil }, false},
		{"probe live", true, func(string) (bool, error) { return true, nil }, true},
		{"probe lookup error", true, func(string) (bool, error) { return false, errors.New("lookup") }, true},
		{"disk gc", false, func(string) (bool, error) { return false, nil }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, root, _ := worktreeFixture(t)
			t.Setenv("ORCH_MUX", "app")
			r.Backend = "app"
			w := fixtureWorktree(t, r, root, "w")
			if out, err := exec.Command("git", "-C", root, "worktree", "remove", "--", w.Worktree).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			w.Terminal, w.Worktree = "t1", ""
			e := worktreeEntries(r)[0]
			if !e.Busy {
				t.Fatal("fixture worker should look busy")
			}
			stubPaneAlive(t, tc.alive)
			err := removeWorktree(r.ID, e, io.Discard, cleanupWriterCheck([]*Run{r}, tc.checkPanes))
			if got := errors.Is(err, errWorktreeWriter); got != tc.wantWriter {
				t.Fatalf("err=%v, want writer=%v", err, tc.wantWriter)
			}
			if tc.wantWriter {
				if !branchPresent(root, w.Branch) {
					t.Fatal("branch was deleted")
				}
				return
			}
			if err != nil {
				t.Fatalf("removal failed: %v", err)
			}
			if branchPresent(root, w.Branch) {
				t.Fatal("branch still present")
			}
		})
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

// Fails before appWriterLive: hc get with no state counted as absent and the branch was deleted.
func TestBranchOnlyProbeAppTerminalState(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		notFound   bool
		wantWriter bool
	}{
		{"no state", `{"address":"t1"}`, false, true},
		{"finished", `{"address":"t1","state":"finished"}`, false, false},
		{"live", `{"address":"t1","state":"live"}`, false, true},
		{"not found", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, root, _ := worktreeFixture(t)
			t.Setenv("ORCH_MUX", "app")
			r.Backend = "app"
			w := fixtureWorktree(t, r, root, "w")
			if out, err := exec.Command("git", "-C", root, "worktree", "remove", "--", w.Worktree).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			w.Terminal, w.Worktree = "t1", ""
			e := worktreeEntries(r)[0]
			oldRun, oldAlive := hcRun, paneAliveFn
			t.Cleanup(func() { hcRun, paneAliveFn = oldRun, oldAlive })
			paneAliveFn = writerPaneExists
			hcRun = func(args ...string) ([]byte, error) {
				if tc.notFound {
					return nil, errHCNotFound
				}
				return []byte(tc.body), nil
			}
			err := removeWorktree(r.ID, e, io.Discard, cleanupWriterCheck([]*Run{r}, true))
			if got := errors.Is(err, errWorktreeWriter); got != tc.wantWriter {
				t.Fatalf("err=%v, want writer=%v", err, tc.wantWriter)
			}
			if tc.wantWriter != branchPresent(root, w.Branch) {
				t.Fatalf("branch present=%v, want %v", !tc.wantWriter, tc.wantWriter)
			}
		})
	}
}
