package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func countEvents(r *Run, prefix string) int {
	n := 0
	for _, e := range r.Events {
		if strings.Contains(e.What, prefix) {
			n++
		}
	}
	return n
}

func TestCollectRecordsFailCause(t *testing.T) {
	cases := []struct {
		name       string
		base       func(real string) string
		outside    bool
		wantStatus string
		wantCause  string
		wantDetail string
	}{
		{"scope-violation", func(b string) string { return b }, true, "failed", FailScopeViolation, "extra.txt"},
		{"scope-unchecked", func(string) string { return "0123456789abcdef0123456789abcdef01234567" }, false, "failed", FailScopeUnchecked, "0123456789abcdef"},
		{"in-scope", func(b string) string { return b }, false, "done", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ORCH_HOME", t.TempDir())
			t.Setenv("ORCH_RUN", "")
			t.Setenv("HERDR_PANE_ID", "w1:p1")
			cwd := t.TempDir()
			base := scopeRepo(t, cwd)
			os.WriteFile(filepath.Join(cwd, "owned.txt"), []byte("changed"), 0600)
			if tc.outside {
				os.WriteFile(filepath.Join(cwd, "extra.txt"), []byte("outside"), 0600)
			}
			r, err := createRun("x", "light", "", "")
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(r.resultPath("a"), []byte("- status: done\n"), 0600)
			os.WriteFile(r.contractPath("a"), []byte("- base commit: "+tc.base(base)+"\n- Owned files (glob): owned.txt"), 0600)
			if err := withRun(r.ID, func(r *Run) error {
				r.Workers = append(r.Workers, &Worker{Name: "a", Cwd: cwd, Status: "closed", Contract: r.contractPath("a"), Result: r.resultPath("a")})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if _, status, err := collectWorker(r.ID, "a"); err != nil || status != tc.wantStatus {
					t.Fatalf("collect %d: status=%s err=%v", i, status, err)
				}
			}
			got, err := loadRun(r.ID)
			if err != nil {
				t.Fatal(err)
			}
			w := got.worker("a")
			if w.Status != tc.wantStatus || w.FailCause != tc.wantCause || !strings.Contains(w.FailDetail, tc.wantDetail) {
				t.Fatalf("worker=%+v", w)
			}
			if tc.wantCause == "" && w.FailDetail != "" {
				t.Fatalf("detail=%q", w.FailDetail)
			}
			wantEvents := 0
			if tc.wantCause != "" {
				wantEvents = 1
			}
			if n := countEvents(got, "downgraded a: done -> failed ("+tc.wantCause); tc.wantCause != "" && n != 1 {
				t.Fatalf("events=%v", got.Events)
			}
			if n := countEvents(got, "downgraded "); n != wantEvents {
				t.Fatalf("events=%v", got.Events)
			}
		})
	}
	t.Run("start-failed", func(t *testing.T) {
		t.Setenv("ORCH_HOME", t.TempDir())
		t.Setenv("ORCH_RUN", "")
		t.Setenv("HERDR_PANE_ID", "w1:p1")
		r, err := createRun("x", "light", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := withRun(r.ID, func(r *Run) error {
			r.Workers = append(r.Workers, &Worker{Name: "a", Status: "spawned"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		abortWorker(r.ID, "a", errors.New("agent did not register"))
		got, err := loadRun(r.ID)
		if err != nil {
			t.Fatal(err)
		}
		w := got.worker("a")
		if w.Status != "failed" || w.FailCause != FailStartFailed || !strings.Contains(w.FailDetail, "agent did not register") {
			t.Fatalf("worker=%+v", w)
		}
	})
}

func TestTruncateRunes(t *testing.T) {
	s := strings.Repeat("가", 400)
	if got := truncateRunes(s, 300); len([]rune(got)) != 300 {
		t.Fatalf("len=%d", len([]rune(got)))
	}
	if truncateRunes("abc", 300) != "abc" {
		t.Fatal("short string changed")
	}
}
