package main

import (
	"io"
	"testing"
	"time"
)

func TestMergeAcceptsFinishedWorkerWithoutPane(t *testing.T) {
	for _, tc := range []struct {
		status, pane string
		live         bool
	}{
		{"done", "", false},
		{"failed", "", false},
		{"partial", "", false},
		{"working", "p1", true},
		{"done", "p1", true},
		{"working", "", true},
	} {
		w := &Worker{Name: "guard", Status: tc.status, Pane: tc.pane, Terminal: "t1", Closed: time.Now(),
			Branch: "orch/guard", Worktree: "/tmp/wt-guard", Committed: true}
		if got := finishedWithoutPane(w); got == tc.live {
			t.Fatalf("status=%s pane=%q: finished=%v", tc.status, tc.pane, got)
		}
		// Removal callers keep treating a retained terminal as possibly live.
		if !worktreeWorkerMayWrite(w) {
			t.Fatalf("status=%s pane=%q: removal liveness changed", tc.status, tc.pane)
		}
	}
}

func TestMergeSelectionFinishedWorker(t *testing.T) {
	for _, tc := range []struct {
		name, status, pane, want string
		closed                   bool
	}{
		{name: "done", status: "done", closed: true, want: "guard: missing source checkout"},
		{name: "done without closure", status: "done", want: "guard: worker has no recorded closure; run orch close guard before merging"},
		{name: "closed without closure or terminal", status: "closed", want: "guard: worker has no recorded closure; run orch close guard before merging"},
		{name: "closed with pane", status: "closed", pane: "p1", closed: true, want: "guard: writer is still live; collect it before merging"},
		{name: "working", status: "working", pane: "p1", want: "guard: writer is still live; collect it before merging"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scopeEnv(t)
			r := scopeRun(t)
			w := &Worker{Name: "guard", Status: tc.status, Pane: tc.pane,
				Branch: "orch/guard", Worktree: t.TempDir(), Committed: true}
			if tc.status == "done" {
				w.Terminal = "t1"
			}
			if tc.closed {
				w.Closed = time.Now()
			}
			if err := withRun(r.ID, func(r *Run) error { r.Workers = append(r.Workers, w); return nil }); err != nil {
				t.Fatal(err)
			}
			err := mergeWorktrees(r.ID, []string{"guard"}, "", false, false, io.Discard, io.Discard)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err=%v, want %q", err, tc.want)
			}
		})
	}
}
