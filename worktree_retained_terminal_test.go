package main

import (
	"errors"
	"io"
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
			err := removeWorktree(r.ID, e, io.Discard, func(string) error { return tc.probe })
			if got := errors.Is(err, errWorktreeWriter); got != tc.wantWriter {
				t.Fatalf("err=%v, want writer=%v", err, tc.wantWriter)
			}
		})
	}
}
