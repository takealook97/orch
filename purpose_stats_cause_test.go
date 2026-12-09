package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSpawnDefaultsPurposeByRoleAndKey(t *testing.T) {
	inLater := func(role string, first []string) (string, string) {
		for _, name := range defaultPurposeChains[role][1:] {
			for _, k := range chains[name] {
				if defaultPurpose(role, k) == name && !contains1(first, name) {
					return k, name
				}
			}
		}
		t.Fatalf("no key first found in a later chain for %s", role)
		return "", ""
	}
	implKey, implChain := inLater(roleProduce, []string{"mech-impl"})
	if implChain != "impl" {
		t.Fatalf("first later produce chain %q, want impl", implChain)
	}
	reconKey, reconChain := inLater(roleRecon, []string{"explore"})
	for _, tc := range []struct{ role, key, want string }{
		{roleProduce, "claude-medium-m", "mech-impl"},
		{roleProduce, implKey, "impl"},
		{roleRecon, "codex-low-h", "explore"},
		{roleRecon, reconKey, reconChain},
		{roleProduce, "codex-top-m", ""},
		{roleRecon, "codex-top-h", ""},
		{roleCritical, "codex-high-l", ""},
		{roleNeutral, "gemini-medium-m", ""},
	} {
		if got := defaultPurpose(tc.role, tc.key); got != tc.want {
			t.Errorf("defaultPurpose(%s, %s) = %q, want %q", tc.role, tc.key, got, tc.want)
		}
	}
	// A purpose-dependent check that fails with the default and passes without it keeps the purpose empty.
	if checkFrontierUse("codex-top-m", roleRecon, "impl") == nil || checkFrontierUse("codex-top-m", roleRecon, "") != nil {
		t.Fatal("fixture: frontier check must depend on purpose")
	}
	if got := keepPurposeIfValid("codex-top-m", roleRecon, "impl"); got != "" {
		t.Fatalf("invalid default kept: %q", got)
	}
	if got := keepPurposeIfValid("claude-medium-m", roleProduce, "mech-impl"); got != "mech-impl" {
		t.Fatalf("valid default dropped: %q", got)
	}

	spawnOne := func(t *testing.T, o spawnOpts) (*Worker, string) {
		r, f := overflowFixture(t)
		cleanModelEnv(t)
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
		timings.TrustSettlePrompt = 0
		timings.KeyGap = 0
		herdrRun = func(args ...string) ([]byte, error) {
			switch strings.Join(args[:2], " ") {
			case "pane send-text", "agent send-keys":
				return []byte(`{"result":{}}`), nil
			case "pane read", "agent read":
				return []byte(`{"result":{"text":"[orch worker ` + o.Name + `]"}}`), nil
			}
			return f.run(args...)
		}
		old := os.Stderr
		rd, wr, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = wr
		o.Run, o.Account, o.Cwd = r.ID, "same", t.TempDir()
		w, err := spawn(o)
		wr.Close()
		os.Stderr = old
		var buf bytes.Buffer
		buf.ReadFrom(rd)
		rd.Close()
		if err != nil {
			t.Fatalf("spawn: %v (stderr %s)", err, buf.String())
		}
		saved, err := loadRun(r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if saved.worker(o.Name).Purpose != w.Purpose {
			t.Fatalf("recorded purpose %q, returned %q", saved.worker(o.Name).Purpose, w.Purpose)
		}
		return w, buf.String()
	}
	t.Run("defaulted", func(t *testing.T) {
		w, errOut := spawnOne(t, spawnOpts{Key: "codex-low-h", Name: "scout", Role: roleRecon})
		if w.Purpose != "explore" || !strings.Contains(errOut, "orch: scout: purpose defaulted to explore (role recon, key codex-low-h)\n") {
			t.Fatalf("purpose %q stderr %q", w.Purpose, errOut)
		}
	})
	t.Run("explicit", func(t *testing.T) {
		w, errOut := spawnOne(t, spawnOpts{Key: "codex-low-h", Name: "scout", Role: roleRecon, Purpose: "extract"})
		if w.Purpose != "extract" || strings.Contains(errOut, "defaulted") {
			t.Fatalf("purpose %q stderr %q", w.Purpose, errOut)
		}
	})
	t.Run("role-named", func(t *testing.T) {
		w, errOut := spawnOne(t, spawnOpts{Key: "codex-high-l", Name: "crit", Role: roleCritical, AuthorFamilies: []string{"anthropic"}})
		if w.Purpose != roleCritical || strings.Contains(errOut, "defaulted") {
			t.Fatalf("purpose %q stderr %q", w.Purpose, errOut)
		}
	})
	t.Run("frontier recon stays valid", func(t *testing.T) {
		w, errOut := spawnOne(t, spawnOpts{Key: "codex-top-m", Name: "think", Role: roleRecon})
		if w.Purpose != "" || strings.Contains(errOut, "defaulted") {
			t.Fatalf("purpose %q stderr %q", w.Purpose, errOut)
		}
	})
}

func TestPaneFailureMeasurementCarriesCause(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	cases := []struct {
		name, cause, status, want string
	}{
		{"scope", FailScopeViolation, "failed", FailScopeViolation},
		{"unchecked", FailScopeUnchecked, "failed", FailScopeUnchecked},
		{"commit", FailCommitFailed, "failed", FailCommitFailed},
		{"start", FailStartFailed, "failed", FailStartFailed},
		{"nocause", "", "failed", "validation"},
		{"blocked", "", "blocked", "blocked"},
		{"done", "", "done", ""},
	}
	for _, tc := range cases {
		if err := recordPaneCompletion("run", &Worker{Name: tc.name, Role: roleProduce, FailCause: tc.cause}, tc.status); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
	rows, err := loadMeasurements()
	if err != nil || len(rows) != len(cases) {
		t.Fatalf("rows %d %v", len(rows), err)
	}
	for i, tc := range cases {
		if rows[i].Reason != tc.want || (tc.want == "") != (rows[i].Event == "") {
			t.Errorf("%s: event %q reason %q, want reason %q", tc.name, rows[i].Event, rows[i].Reason, tc.want)
		}
	}
}

func TestTestTaskFailureMeasurementReason(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	cases := []struct {
		kind, status string
		scope        bool
		want         string
	}{
		{"test", "failed", false, "test-exit"},
		{"test", "timeout", false, "test-timeout"},
		{"test", "interrupted", false, "interrupted"},
		{"test", "failed", true, "scope"},
		{"do", "failed", false, "exit"},
		{"ask", "timeout", false, "timeout"},
	}
	for i, tc := range cases {
		task := &Task{ID: "t" + string(rune('a'+i)), Run: "run", Kind: tc.kind, Status: tc.status}
		if tc.scope {
			task.ScopeViolations = []string{"x"}
		}
		if err := recordTaskMeasurement(task); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := loadMeasurements()
	if err != nil || len(rows) != len(cases) {
		t.Fatalf("rows %d %v", len(rows), err)
	}
	for i, tc := range cases {
		if rows[i].Reason != tc.want {
			t.Errorf("%s %s: reason %q, want %q", tc.kind, tc.status, rows[i].Reason, tc.want)
		}
	}
	var out bytes.Buffer
	if err := measurementCommand([]string{"report"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	var report struct {
		Total   int            `json:"n_total"`
		Reasons map[string]int `json:"failure_reasons"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Total != 6 || report.Reasons["test-exit"] != 1 || report.Reasons["exit"] != 1 || len(report.Reasons) != 6 {
		t.Fatalf("report %s %v", out.String(), err)
	}
}

func TestStatsClassifiesUnrecordedDowngrade(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	dir := runDir("r1")
	results := filepath.Join(dir, "results")
	if err := os.MkdirAll(results, 0700); err != nil {
		t.Fatal(err)
	}
	result := func(name, status string) string {
		p := filepath.Join(results, name+".md")
		if err := os.WriteFile(p, []byte("# Result\n- status: "+status+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	now := time.Now()
	w := func(name, status, cause, res string) *Worker {
		return &Worker{Name: name, Key: "claude-high-l", Purpose: "mech-impl", Role: roleProduce, Status: status, FailCause: cause, Result: res, Started: now}
	}
	run := &Run{ID: "r1", Created: now, Workers: []*Worker{
		w("a", "failed", "", result("a", "done")),
		w("b", "failed", FailCommitFailed, result("b", "done")),
		w("c", "failed", "", result("c", "partial")),
		w("d", "failed", "", filepath.Join(results, "d.md")),
		w("e", "done", "", result("e", "done")),
	}}
	b, _ := json.Marshal(run)
	p := filepath.Join(dir, "run.json")
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(p)
	report, err := collectStats(now.Add(-time.Hour))
	if err != nil || len(report.Rows) != 1 {
		t.Fatalf("rows %+v %v", report.Rows, err)
	}
	got := report.Rows[0].FailCauses
	if len(got) != 2 || got[FailDowngradedUnrecorded] != 1 || got[FailCommitFailed] != 1 {
		t.Fatalf("fail causes %v", got)
	}
	after, _ := os.Stat(p)
	data, _ := os.ReadFile(p)
	if !bytes.Equal(data, b) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("stats modified run.json")
	}
}
