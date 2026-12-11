package main

import (
	"io"
	"strings"
	"testing"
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
		w := &Worker{Name: "guard", Status: tc.status, Pane: tc.pane, Terminal: "t1",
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
		status, pane string
		refused      bool
	}{
		{"done", "", false},
		{"working", "p1", true},
	} {
		t.Run(tc.status, func(t *testing.T) {
			scopeEnv(t)
			r := scopeRun(t)
			w := &Worker{Name: "guard", Status: tc.status, Pane: tc.pane, Terminal: "t1",
				Branch: "orch/guard", Worktree: t.TempDir(), Committed: true}
			if err := withRun(r.ID, func(r *Run) error { r.Workers = append(r.Workers, w); return nil }); err != nil {
				t.Fatal(err)
			}
			err := mergeWorktrees(r.ID, []string{"guard"}, "", false, false, io.Discard, io.Discard)
			refused := err != nil && strings.Contains(err.Error(), "writer is still live")
			if refused != tc.refused {
				t.Fatalf("refused=%v err=%v", refused, err)
			}
		})
	}
}
