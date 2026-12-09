package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCollectMeasurementReasons(t *testing.T) {
	for _, tc := range []struct{ name, status, final, reason string }{
		{"scope", "done", "failed", FailScopeViolation},
		{"unchecked", "done", "failed", FailScopeUnchecked},
		{"commit", "done", "failed", FailCommitFailed},
		{"blocked", "blocked", "blocked", "blocked"},
		{"partial", "partial", "partial", ""},
		{"startup", "", "", FailStartFailed},
		{"legacy", "done", "failed", FailScopeViolation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ORCH_HOME", t.TempDir())
			t.Setenv("ORCH_RUN", "")
			t.Setenv("HERDR_PANE_ID", "w1:p1")
			r, err := createRun("x", "light", "", "")
			if err != nil {
				t.Fatal(err)
			}
			w := &Worker{Name: "a", Role: roleProduce, Status: "closed", Result: r.resultPath("a")}
			write := func(path, data string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.status != "" {
				write(w.Result, "- status: "+tc.status+"\n")
			}
			switch tc.name {
			case "scope", "legacy":
				w.Cwd = t.TempDir()
				base := scopeRepo(t, w.Cwd)
				w.Contract = r.contractPath("a")
				write(w.Contract, "- base commit: "+base+"\n- Owned files (glob): owned.txt\n")
				write(filepath.Join(w.Cwd, "extra.txt"), "outside")
			case "unchecked":
				w.Cwd, w.Contract = t.TempDir(), r.contractPath("a")
			case "commit":
				w.Branch = "work"
			}
			if err := withRun(r.ID, func(r *Run) error { r.Workers = append(r.Workers, w); return nil }); err != nil {
				t.Fatal(err)
			}
			if tc.name == "startup" {
				abortWorker(r.ID, w.Name, errors.New("agent did not register"))
			}
			if tc.name == "legacy" {
				if err := recordPaneCompletion(r.ID, w, "failed"); err != nil {
					t.Fatal(err)
				}
			}
			msg, status, err := collectWorker(r.ID, w.Name)
			if err != nil || status != tc.final {
				t.Fatalf("status=%q err=%v output=%s", status, err, msg)
			}
			run, err := loadRun(r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.final == "failed" || tc.name == "startup" {
				if got := run.worker(w.Name).FailCause; got != tc.reason {
					t.Fatalf("saved cause %q", got)
				}
			}
			if strings.Contains(msg, "conflicting duplicate") {
				t.Errorf("collect printed a conflict warning:\n%s", msg)
			}
			rows, err := loadMeasurements()
			if err != nil {
				t.Fatal(err)
			}
			want := tc.reason
			if tc.name == "legacy" {
				want = "validation" // the stored row is kept
			}
			if len(rows) != 1 || rows[0].Reason != want {
				t.Errorf("measurement rows=%+v, want one with %q\n%s", rows, want, msg)
			}
		})
	}
}

func TestMeasurementReportCompatibility(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	for _, row := range []struct{ id, reason string }{{"legacy-exit", "exit"}, {"legacy-pane", "validation"}} {
		if err := recordMeasurement(Measurement{Version: 1, ID: row.id, Session: "review", Period: "run", Subject: "pane", Entity: "a", Phase: "execution", Source: "orch-completion-gate", Kind: "missing", Coverage: "unavailable", Event: "failure", Reason: row.reason}); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := measurementCommand([]string{"report"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	var report map[string]json.RawMessage
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"groups", "events", "n_total", "failure_reasons"} {
		if _, ok := report[key]; !ok {
			t.Errorf("missing %s", key)
		}
	}
	var reasons map[string]int
	if err := json.Unmarshal(report["failure_reasons"], &reasons); err != nil || reasons["exit"] != 1 || reasons["validation"] != 1 {
		t.Fatalf("report %s err=%v", &out, err)
	}
}

func TestTestCommandFailureReasons(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	t.Setenv("ORCH_RUN", "")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	cwd := t.TempDir()
	for _, tc := range []struct {
		name, cwd, command string
		limit              int
		want               string
	}{
		{"exit", cwd, "exit 9", 30000, "test-exit"},
		{"timeout", cwd, "sleep 2", 20, "test-timeout"},
		{"did-not-start", filepath.Join(cwd, "missing"), "exit 0", 30000, "exit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := createRun("x", "light", "", "")
			if err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			code := testCommandCached(r.ID, tc.command, tc.cwd, 20, tc.limit, false, true, &out, &stderr)
			if code != 1 {
				t.Fatalf("code %d (%s %s)", code, &out, &stderr)
			}
			rows, err := loadMeasurements()
			if err != nil || len(rows) == 0 {
				t.Fatalf("rows=%+v err=%v", rows, err)
			}
			if got := rows[len(rows)-1].Reason; got != tc.want {
				t.Errorf("got %q, want %q rows=%+v\n%s%s", got, tc.want, rows, &out, &stderr)
			}
		})
	}
}

func TestPaneReplayDuplicateRules(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	base := Measurement{Version: 1, ID: "a-completion-failed", Session: "s", Period: "run", Subject: "pane", Entity: "a", Phase: "execution", Source: "orch-completion-gate", Kind: "missing", Coverage: "unavailable", Event: "failure", Reason: "validation"}
	if err := recordMeasurement(base); err != nil {
		t.Fatal(err)
	}
	same := base
	same.Reason = FailScopeViolation
	if err := recordMeasurement(same); err != nil {
		t.Errorf("reason-only difference warned: %v", err)
	}
	other := same
	other.Phase = "review"
	if err := recordMeasurement(other); err == nil || !strings.Contains(err.Error(), "conflicting duplicate") {
		t.Errorf("other difference err=%v", err)
	}
	rows, _ := loadMeasurements()
	if len(rows) != 1 || rows[0].Reason != "validation" {
		t.Errorf("rows=%+v", rows)
	}
}

func TestStartFailureEventPerAttempt(t *testing.T) {
	setup := func(t *testing.T) *Run {
		t.Helper()
		t.Setenv("ORCH_HOME", t.TempDir())
		t.Setenv("ORCH_RUN", "")
		t.Setenv("HERDR_PANE_ID", "w1:p1")
		r, err := createRun("x", "light", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	add := func(t *testing.T, r *Run, name, model string, started time.Time) {
		t.Helper()
		if err := withRun(r.ID, func(cur *Run) error {
			if err := retireName(cur, name); err != nil {
				return err
			}
			cur.Workers = append(cur.Workers, &Worker{Name: name, Status: "spawned", ModelRaw: model, Started: started, Result: r.resultPath(name)})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	startFailed := func(t *testing.T) []Measurement {
		t.Helper()
		rows, err := loadMeasurements()
		if err != nil {
			t.Fatal(err)
		}
		var out []Measurement
		for _, m := range rows {
			if m.Event == "failure" && m.Reason == FailStartFailed {
				out = append(out, m)
			}
		}
		return out
	}
	t0 := time.Now()
	for _, tc := range []struct{ name, first, second string }{{"same model", "m1", "m1"}, {"different model", "m1", "m2"}} {
		t.Run("reused name, "+tc.name, func(t *testing.T) {
			r := setup(t)
			add(t, r, "original", tc.first, t0)
			abortWorker(r.ID, "original", errors.New("start error"))
			add(t, r, "original", tc.second, t0.Add(time.Second))
			abortWorker(r.ID, "original", errors.New("another start error"))
			if got := startFailed(t); len(got) != 2 || got[0].ID == got[1].ID {
				t.Fatalf("want two distinct start-failed events, got %+v", got)
			}
		})
	}
	t.Run("two aborts of one record", func(t *testing.T) {
		r := setup(t)
		add(t, r, "a", "m1", t0)
		abortWorker(r.ID, "a", errors.New("boom"))
		abortWorker(r.ID, "a", errors.New("boom"))
		if got := startFailed(t); len(got) != 1 {
			t.Fatalf("want one event, got %+v", got)
		}
	})
	t.Run("abort then two collects", func(t *testing.T) {
		r := setup(t)
		add(t, r, "a", "m1", t0)
		abortWorker(r.ID, "a", errors.New("boom"))
		for i := 0; i < 2; i++ {
			if msg, st, err := collectWorker(r.ID, "a"); st != "" || err != nil {
				t.Fatalf("collect %q %q %v", msg, st, err)
			}
		}
		if got := startFailed(t); len(got) != 1 {
			t.Fatalf("want one event, got %+v", got)
		}
	})
}

func TestSilentReplayCoversPaneCompletionRowsOnly(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	rows := []Measurement{
		{Version: 1, ID: "a-recovery", Session: "s", Period: "run", Subject: "pane", Entity: "a", Phase: "rework", Source: "orch-fallback", Kind: "missing", Coverage: "unavailable", Event: "recovery_started", Reason: "capacity"},
		{Version: 1, ID: "imported-1", Session: "s", Period: "run", Subject: "pane", Entity: "a", Phase: "execution", Source: "import", Kind: "missing", Coverage: "unavailable", Event: "failure", Reason: "exit"},
	}
	for _, old := range rows {
		if err := recordMeasurement(old); err != nil {
			t.Fatal(err)
		}
		changed := old
		changed.Reason = "quota"
		if err := recordMeasurement(changed); err == nil || !strings.Contains(err.Error(), "conflicting duplicate") {
			t.Errorf("%s: reason change err=%v, want conflict", old.ID, err)
		}
	}
	stored, _ := loadMeasurements()
	if len(stored) != 2 || stored[0].Reason != "capacity" || stored[1].Reason != "exit" {
		t.Errorf("rows=%+v", stored)
	}
}

func TestPaneCompletionRowsAreToldByIDPrefix(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	initial := "checkout-completion-review"
	if !nameRE.MatchString(initial) {
		t.Fatal("bad fixture worker name")
	}
	name := fallbackName(&Run{}, initial)
	recovery := Measurement{Version: 1, ID: name + "-recovery", Session: "run", Period: "run", Subject: "pane", Entity: name, Phase: "rework", Source: "orch-fallback", Kind: "missing", Coverage: "unavailable", Event: "recovery_started", Reason: "capacity"}
	if err := recordMeasurement(recovery); err != nil {
		t.Fatal(err)
	}
	recovery.Reason = "quota"
	if err := recordMeasurement(recovery); err == nil || !strings.Contains(err.Error(), "conflicting duplicate") {
		t.Errorf("replay of %s returned %v, want conflict", recovery.ID, err)
	}
	completion := Measurement{Version: 1, ID: initial + "-completion-failed", Session: "run", Period: "run", Subject: "pane", Entity: initial, Phase: "execution", Source: "orch-completion-gate", Kind: "missing", Coverage: "unavailable", Event: "failure", Reason: "exit"}
	if err := recordMeasurement(completion); err != nil {
		t.Fatal(err)
	}
	completion.Reason = "quota"
	if err := recordMeasurement(completion); err != nil {
		t.Errorf("replay of pane completion row %s returned %v, want silent", completion.ID, err)
	}
	// A completion-looking ID alone does not make a row a pane completion.
	var stdout strings.Builder
	imported := `{"version":1,"id":"builder-completion-audit","session":"audit","period":"run","subject":"pane","entity":"builder","phase":"review","source":"manual","kind":"missing","coverage":"unavailable","event":"new_defect","reason":"scope"}`
	if err := measurementCommand([]string{"import"}, strings.NewReader(imported), &stdout); err != nil {
		t.Fatal(err)
	}
	imported = strings.Replace(imported, `"reason":"scope"`, `"reason":"validation"`, 1)
	err := measurementCommand([]string{"import"}, strings.NewReader(imported), &stdout)
	if err == nil || !strings.Contains(err.Error(), "conflicting duplicate") {
		t.Errorf("replay of imported row with a completion-looking ID returned %v, want conflict", err)
	}
}
