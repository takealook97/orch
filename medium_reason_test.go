package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCheckMediumReasonTable(t *testing.T) {
	keys := []string{"codex-medium-h"}
	for _, m := range catalog {
		keys = append(keys, m.Key)
	}
	for _, key := range keys {
		for _, role := range roles {
			for _, reason := range []string{"", " \t\n", "resolve an ambiguous interface"} {
				want := (key == "codex-high-m" || key == "claude-high-m") &&
					(role == roleProduce || role == roleIntegrate || role == roleCritical) &&
					strings.TrimSpace(reason) == ""
				err := checkMediumReason(key, role, reason)
				if (err != nil) != want || want && (!strings.Contains(err.Error(), "claude-high-l") || !strings.Contains(err.Error(), "codex-high-l")) {
					t.Errorf("%s %s %q: refusal=%v, want %v", key, role, reason, err, want)
				}
			}
		}
	}
}

func TestSpawnMediumReason(t *testing.T) {
	r, f := overflowFixture(t)
	o := spawnOpts{Run: r.ID, Key: "codex-high-m", Name: "gated", Role: roleProduce, Account: "same", Cwd: t.TempDir()}
	herdrRun = func(args ...string) ([]byte, error) {
		if strings.Join(args[:2], " ") == "pane process-info" {
			return []byte(fmt.Sprintf(`{"result":{"process_info":{"shell_pid":%d}}}`, os.Getpid())), nil
		}
		return f.run(args...)
	}
	var out, errs bytes.Buffer
	args := []string{"spawn", "--run", r.ID, "--model", o.Key, "--name", o.Name, "--role", o.Role, "--account", o.Account, "--cwd", o.Cwd}
	if code := run(args, strings.NewReader(""), &out, &errs); code != 1 || !strings.Contains(errs.String(), "needs --reason") {
		t.Fatalf("code=%d stderr=%s", code, &errs)
	}
	saved, err := loadRun(r.ID)
	if err != nil || len(saved.Workers) != 0 || f.next != 0 {
		t.Fatalf("refusal created state or pane: %+v, splits=%d, err=%v", saved, f.next, err)
	}
	const reason = `confirm "ownership" across packages`
	errs.Reset()
	if code := run(append(args, "--reason", reason), strings.NewReader(""), &out, &errs); code != 0 {
		t.Fatalf("code=%d stderr=%s", code, &errs)
	}
	saved, err = loadRun(r.ID)
	if err != nil || saved.worker(o.Name).Reason != reason || !slices.ContainsFunc(saved.Events, func(e Event) bool {
		return strings.HasPrefix(e.What, "spawn gated ") && strings.HasSuffix(e.What, fmt.Sprintf(" reason=%q", reason))
	}) {
		t.Fatalf("spawn reason not saved: %+v %v", saved, err)
	}
	o.Name, o.Role = "design", roleDesign
	if _, err := spawn(o); err != nil {
		t.Fatal(err)
	}
}

func TestContractNewMediumReasonNote(t *testing.T) {
	r, _ := reviewFixture(t)
	t.Setenv("ORCH_ROLE", "")
	if err := saveRun(r); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	args := []string{"contract", "new", "writer", "--run", r.ID, "--role", roleProduce, "--model", "codex-high-m"}
	if code := run(args, strings.NewReader(""), &out, &errs); code != 0 || !strings.Contains(errs.String(), "will need --reason") || !fileExists(r.contractPath("writer")) {
		t.Fatalf("code=%d stderr=%s", code, &errs)
	}
}

func TestTaskMediumReason(t *testing.T) {
	taskEnv(t)
	dir := taskRepo(t)
	fakeCLI(t, "codex", `echo '{"type":"item.completed","item":{"type":"agent_message","text":"SUMMARY: ok"}}'`)
	var out, errs bytes.Buffer
	args := []string{"--model", "codex-high-m", "--account", "same", "--cwd", dir, "--json"}
	execute := func(kind string, flags ...string) int {
		out.Reset()
		errs.Reset()
		argv := append([]string{kind}, args...)
		argv = append(argv, flags...)
		return run(append(argv, "check this"), strings.NewReader(""), &out, &errs)
	}
	if code := execute("do", "--own", "owned.txt"); code != 1 || !strings.Contains(errs.String(), "needs --reason for orch do") {
		t.Fatalf("code=%d stderr=%s", code, &errs)
	}
	entries, err := os.ReadDir(runsDir())
	if err != nil && !os.IsNotExist(err) || len(entries) != 0 {
		t.Fatalf("refusal created run or task: %v %v", entries, err)
	}
	if code := execute("do", "--own", "owned.txt", "--reason", "resolve edge cases"); code != 0 {
		t.Fatalf("code=%d out=%s stderr=%s", code, &out, &errs)
	}
	var reply struct {
		ID  string `json:"task"`
		Run string `json:"run"`
	}
	if err := json.Unmarshal(out.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	saved, err := readTask(reply.Run, reply.ID)
	if err != nil || saved.Reason != "resolve edge cases" {
		t.Fatalf("saved=%+v err=%v", saved, err)
	}
	if code := execute("ask"); code != 0 {
		t.Fatalf("code=%d out=%s stderr=%s", code, &out, &errs)
	}
	queued, err := newTaskIn(reply.Run, "do", "codex-high-m", "queued before upgrade", dir)
	if err != nil {
		t.Fatal(err)
	}
	queued.Own, queued.TimeoutMS = []string{"owned.txt"}, 30000
	if err := runTask(queued); err != nil {
		t.Fatalf("pre-upgrade task: %v", err)
	}
}

func TestDagMediumReasonFreshAndResumed(t *testing.T) {
	const noReason = `nodes:
  - {name: build, model: codex-high-m, role: produce}
  - {name: review, model: claude-high-m, role: verify-critical, pane: false, author_family: [openai]}
`
	taskEnv(t)
	r := dagRunFixture(t, noReason, "build", "review")
	t.Setenv("ORCH_ROLE", "")
	check := func(want int) string {
		t.Helper()
		var out, errs bytes.Buffer
		if code := run([]string{"dag", "check", "--run", r.ID}, strings.NewReader(""), &out, &errs); code != want {
			t.Fatalf("check code=%d want=%d out=%s stderr=%s", code, want, &out, &errs)
		}
		return out.String() + errs.String()
	}
	if msg := check(1); !strings.Contains(msg, "build: codex-high-m needs reason:") || !strings.Contains(msg, "review: claude-high-m needs reason:") {
		t.Fatal(msg)
	}
	if _, err := dagRun(r.ID, time.Second, io.Discard); err == nil || !strings.Contains(err.Error(), "needs reason:") || fileExists(dagStatePath(r)) {
		t.Fatalf("fresh DAG: %v", err)
	}
	writeDAG := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(r.dir(), "dag.yaml"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	withReason := strings.ReplaceAll(noReason, "role:", "reason: resolve design details, role:")
	writeDAG(withReason)
	check(0)
	writeDAG(noReason)
	writeState := func(text string) {
		t.Helper()
		if err := os.WriteFile(dagStatePath(r), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeState("corrupt")
	if msg := check(1); !strings.Contains(msg, "build: codex-high-m needs reason:") {
		t.Fatal(msg)
	}
	if _, err := dagRun(r.ID, time.Second, io.Discard); err == nil || !strings.Contains(err.Error(), "build: codex-high-m needs reason:") {
		t.Fatalf("corrupt state exempted build: %v", err)
	}
	for _, status := range []string{"pending", ""} {
		writeState(fmt.Sprintf(`{"nodes":{"build":{"status":%q}}}`, status))
		if msg := check(1); !strings.Contains(msg, "build: codex-high-m needs reason:") {
			t.Fatalf("status %q: %s", status, msg)
		}
		if _, err := dagRun(r.ID, time.Second, io.Discard); err == nil || !strings.Contains(err.Error(), "build: codex-high-m needs reason:") {
			t.Fatalf("status %q exempted build: %v", status, err)
		}
	}
	writeState(`{"nodes":{"build":{"status":"pending"}}}`)
	writeDAG(strings.Replace(noReason, "role: produce", "reason: resolve design details, role: produce", 1))
	if msg := check(1); strings.Contains(msg, "build: codex-high-m needs reason:") || !strings.Contains(msg, "review: claude-high-m needs reason:") {
		t.Fatal(msg)
	}
	if _, err := dagRun(r.ID, time.Second, io.Discard); err == nil || strings.Contains(err.Error(), "build: codex-high-m needs reason:") || !strings.Contains(err.Error(), "review: claude-high-m needs reason:") {
		t.Fatalf("pending node with reason: %v", err)
	}
	writeDAG(noReason)
	for _, status := range []string{"done", "running"} {
		writeState(fmt.Sprintf(`{"nodes":{"build":{"status":%q}}}`, status))
		if msg := check(1); strings.Contains(msg, "build: codex-high-m needs reason:") || !strings.Contains(msg, "review: claude-high-m needs reason:") {
			t.Fatalf("status %q: %s", status, msg)
		}
		if _, err := dagRun(r.ID, time.Second, io.Discard); err == nil || strings.Contains(err.Error(), "build: codex-high-m needs reason:") || !strings.Contains(err.Error(), "review: claude-high-m needs reason:") {
			t.Fatalf("status %q not exempt: %v", status, err)
		}
	}
	writeState(`{"nodes":{"build":{"status":"done"}}}`)
	if msg := check(1); strings.Contains(msg, "build: codex-high-m needs reason:") || !strings.Contains(msg, "review: claude-high-m needs reason:") {
		t.Fatal(msg)
	}
	if _, err := dagRun(r.ID, time.Second, io.Discard); err == nil || strings.Contains(err.Error(), "build: codex-high-m needs reason:") || !strings.Contains(err.Error(), "review: claude-high-m needs reason:") {
		t.Fatalf("added node admission: %v", err)
	}
	fakeCLI(t, "claude", `printf '%s\n' '{"result":"no defects\nstatus: done"}'`)
	writeDAG(strings.Replace(noReason, "role: verify-critical", "reason: resolve design details, role: verify-critical", 1))
	check(0)
	var out bytes.Buffer
	st, err := dagRun(r.ID, 10*time.Second, &out)
	if err != nil || st.Nodes["review"].Status != "done" {
		t.Fatalf("run added node with reason: %v\n%s", err, &out)
	}
	writeDAG(noReason)
	check(0)
	if _, err := dagRun(r.ID, time.Second, io.Discard); err != nil {
		t.Fatalf("both nodes saved: %v", err)
	}
}

func TestHeadFamilyRecordingAndStatus(t *testing.T) {
	taskEnv(t)
	startupTest(t)
	t.Setenv("ORCH_MUX", "herdr")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "head")
	for _, tc := range []struct {
		kind, family string
		adhoc        bool
	}{{"codex", "openai", false}, {"claude", "anthropic", true}, {"agy", "google", false}, {"", "", false}} {
		herdrRun = func(args ...string) ([]byte, error) {
			if tc.kind == "" {
				return nil, errors.New("Head detection unavailable")
			}
			return []byte(fmt.Sprintf(`{"result":{"pane":{"agent":%q}}}`, tc.kind)), nil
		}
		r, err := newRun("family fixture", "light", "", "", tc.adhoc)
		if err != nil {
			t.Fatal(err)
		}
		saved, err := loadRun(r.ID)
		if err != nil || saved.HeadFamily != tc.family || saved.HeadKind != tc.kind {
			t.Fatalf("saved=%+v err=%v", saved, err)
		}
		var out, errs bytes.Buffer
		code := run([]string{"status", "--run", r.ID}, strings.NewReader(""), &out, &errs)
		header, _, _ := strings.Cut(out.String(), "\n")
		want := "Head=head"
		if tc.family != "" {
			want += " (" + tc.family + ")"
		}
		if code != 0 || !strings.HasSuffix(header, want) {
			t.Fatalf("code=%d header=%s stderr=%s", code, header, &errs)
		}
	}
}

func captureMediumStderr(t *testing.T, action func()) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stderr
	os.Stderr = f
	defer func() { os.Stderr = old }()
	action()
	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWarnSameFamilyProducersOnSpawn(t *testing.T) {
	for _, tc := range []struct {
		name, head string
		roles      []string
		mixed      bool
		warning    bool
	}{
		{"third producer", familyOpenAI, []string{roleProduce, roleIntegrate}, false, true},
		{"mixed families", familyOpenAI, []string{roleProduce, roleIntegrate}, true, false},
		{"unknown Head", "", []string{roleProduce, roleIntegrate}, false, false},
		{"other lanes", familyOpenAI, []string{roleProduce, roleRecon, roleCritical}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := overflowFixture(t)
			if err := withRun(r.ID, func(r *Run) error {
				r.HeadFamily = tc.head
				for i, role := range tc.roles {
					family := familyOpenAI
					if i == 0 && tc.mixed {
						family = familyAnthropic
					}
					r.Workers = append(r.Workers, &Worker{Name: fmt.Sprintf("fixture-%d", i), Role: role, Family: family, Status: "closed"})
				}
				r.Workers = append(r.Workers, &Worker{Name: "lost", Role: roleProduce, Family: familyAnthropic, Status: "lost"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			msg := captureMediumStderr(t, func() {
				_, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: "new", Role: roleProduce, Account: "same", Cwd: t.TempDir()})
				if err != nil {
					t.Fatal(err)
				}
			})
			if strings.Contains(msg, "every producer in this run shares the Head family (openai)") != tc.warning {
				t.Fatalf("stderr=%q, expected warning=%v", msg, tc.warning)
			}
		})
	}
	t.Run("fallback and retired producers", func(t *testing.T) {
		r, _ := overflowFixture(t)
		if err := withRun(r.ID, func(r *Run) error {
			r.HeadFamily = familyOpenAI
			r.Workers = []*Worker{
				{Name: "retired", Role: roleProduce, Family: familyOpenAI, Status: "failed"},
				{Name: "retrying", Role: roleIntegrate, Family: familyOpenAI, Status: "closed"},
				{Name: "failed", Role: roleProduce, Family: familyAnthropic, Status: "failed"},
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		spawnAndCheck := func(name, fallback string, wantWarning bool) {
			t.Helper()
			msg := captureMediumStderr(t, func() {
				if _, err := spawn(spawnOpts{Run: r.ID, Key: "codex-high-l", Name: name, Role: roleProduce, Account: "same", Cwd: t.TempDir(), Fallback: fallback}); err != nil {
					t.Fatal(err)
				}
			})
			if strings.Contains(msg, "every producer in this run shares the Head family (openai)") != wantWarning {
				t.Fatalf("%s: stderr=%q, expected warning=%v", name, msg, wantWarning)
			}
		}
		spawnAndCheck("replacement", "retired", false)
		spawnAndCheck("third", "retrying", false)
		saved, err := loadRun(r.ID)
		if err != nil || sameFamilyProducers(saved) {
			t.Fatalf("expected two current producers: state=%+v err=%v", saved, err)
		}
		spawnAndCheck("new", "", true)
		spawnAndCheck("new-f1", "new", false)
	})
}

func TestPromptWarnsOnUnfilledPlan(t *testing.T) {
	for _, tc := range []struct {
		name, plan, role string
		warning          bool
	}{
		{"placeholders", "## Plan\n<placeholder>\n- <placeholder>\n\n", roleProduce, true},
		{"numbered dot", "## Plan\n1. <step>\n", roleProduce, true},
		{"numbered parenthesis", "## Plan\n2) <step>\n", roleProduce, true},
		{"tbd", "## Plan\nTBD\n", roleProduce, true},
		{"todo", "## Plan\n- todo\n", roleProduce, true},
		{"not applicable", "## Plan\n* N/A\n", roleProduce, true},
		{"two tokens in one real step", "## Plan\n- <a> then <b>\n", roleProduce, false},
		{"empty", "## Plan\n \t\n", roleIntegrate, true},
		{"missing", "", roleProduce, true},
		{"real step", "## Plan\n- <placeholder>\n- Update parser.go and run parser tests.\n\n", roleProduce, false},
		{"reviewer", "", roleCritical, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := overflowFixture(t)
			body := "# Contract: plan\n" + tc.plan + strings.Join(requiredSections, "\n")
			if err := os.WriteFile(r.contractPath("plan"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if err := withRun(r.ID, func(r *Run) error {
				r.Workers = append(r.Workers, &Worker{Name: "plan", Role: tc.role, Pane: "pane-1", Result: r.resultPath("plan"), Status: "spawned"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			timings.TrustSettlePrompt = 0
			timings.KeyGap = 0
			herdrRun = func(args ...string) ([]byte, error) {
				switch strings.Join(args[:2], " ") {
				case "agent send-keys":
					return nil, os.WriteFile(r.resultPath("plan"), []byte("- status: done\n"), 0600)
				default:
					return []byte(`{"result":{"agent":{"agent_status":"idle"}}}`), nil
				}
			}
			msg := captureMediumStderr(t, func() {
				if err := prompt(r.ID, "plan", "", false, 0); err != nil {
					t.Fatal(err)
				}
			})
			if strings.Contains(msg, "orch: warning: contract plan has no plan; write the steps (file, function, change, test) so a low-effort key can do the work") != tc.warning {
				t.Fatalf("stderr=%q, expected warning=%v", msg, tc.warning)
			}
			if !fileExists(r.resultPath("plan")) {
				t.Fatal("prompt did not reach mock pane")
			}
		})
	}
}

func TestStatsByHeadFamily(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	now := time.Now()
	for i, family := range []string{familyOpenAI, familyAnthropic, ""} {
		r := &Run{ID: fmt.Sprintf("stats-%d", i), HeadFamily: family, Created: now}
		for range i + 1 {
			r.Workers = append(r.Workers, &Worker{Family: familyOpenAI, Key: "codex-high-l"})
		}
		r.Workers = append(r.Workers, &Worker{Family: familyAnthropic, Key: "claude-high-l", Started: now.Add(-time.Hour)})
		if err := os.MkdirAll(r.dir(), 0700); err != nil {
			t.Fatal(err)
		}
		if err := saveRun(r); err != nil {
			t.Fatal(err)
		}
	}
	want := []headFamilyRow{
		{Head: familyAnthropic, Family: familyOpenAI, Key: "codex-high-l", N: 2},
		{Head: familyOpenAI, Family: familyOpenAI, Key: "codex-high-l", N: 1},
		{Head: "unknown", Family: familyOpenAI, Key: "codex-high-l", N: 3},
	}
	var out bytes.Buffer
	if code := statsCommand([]string{"--json", "--since", "30m"}, &out); code != 0 {
		t.Fatal(out.String())
	}
	var report statsReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || !slices.Equal(report.ByHead, want) {
		t.Fatalf("got=%+v want=%+v err=%v", report.ByHead, want, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(out.Bytes(), &fields); err != nil || fields["rows"] == nil || fields["head"] == nil || fields["skipped"] == nil {
		t.Fatalf("missing existing fields: %s (%v)", &out, err)
	}
	out.Reset()
	if code := statsCommand([]string{"--since", "30m"}, &out); code != 0 || !strings.Contains(out.String(), "by Head family") || !strings.Contains(out.String(), "unknown") {
		t.Fatal(out.String())
	}
}

func TestCatalogLabelsPreserveBaselineArgs(t *testing.T) {
	cleanModelEnv(t)
	baseline := map[string]string{
		"codex-low-h":     `--model gpt-6-luna -c model_reasoning_effort="high"`,
		"codex-medium-m":  `--model gpt-6.1-terra -c model_reasoning_effort="medium"`,
		"codex-high-l":    `--model gpt-6.2-sol -c model_reasoning_effort="low"`,
		"codex-high-m":    `--model gpt-6.2-sol -c model_reasoning_effort="medium"`,
		"codex-top-h":     `--model gpt-6.2-astra -c model_reasoning_effort="high"`,
		"codex-top-m":     `--model gpt-6.2-astra -c model_reasoning_effort="medium"`,
		"claude-low-h":    "--model claude-haiku-5-5 --effort high",
		"claude-low-m":    "--model claude-haiku-5-5 --effort medium",
		"claude-medium-m": "--model claude-sonnet-5-5 --effort medium",
		"claude-high-l":   "--model claude-opus-5-5 --effort low",
		"claude-high-m":   "--model claude-opus-5-5 --effort medium",
		"claude-top-h":    "--model claude-fable-5-2 --effort high",
		"claude-top-m":    "--model claude-fable-5-2 --effort medium",
		"gemini-medium-m": "--model gemini-3.8-flash-medium",
	}
	check := func(m Model) {
		t.Helper()
		m, id, _, err := freezeModel(m)
		if err != nil {
			t.Fatal(err)
		}
		args, err := modelArgs(m)
		if got := strings.Join(args, " "); err != nil || got != baseline[m.Key] {
			t.Fatalf("%s: args=%q err=%v, want %q", m.Key, got, err, baseline[m.Key])
		}
		want := id
		if m.Kind == "claude" {
			g := claudeNameRe.FindStringSubmatch(id)
			want = strings.TrimSuffix(id, "-"+g[4]) + "-" + args[3]
		}
		if got := displayModelID(m, id); got != want {
			t.Fatalf("%s: display=%q want=%q", m.Key, got, want)
		}
	}
	for _, m := range catalog {
		check(m)
	}
	t.Setenv("CLAUDE_HIGH_M", "opus-5.5-medium")
	m, err := modelByKey("claude-high-m")
	if err != nil {
		t.Fatal(err)
	}
	check(m)
}

func TestIntegrateChainAndMediumUse(t *testing.T) {
	want := []string{"codex-medium-m", "codex-high-l", "claude-high-l", "codex-high-m", "claude-high-m"}
	if !slices.Equal(chains["integrate"], want) {
		t.Fatalf("integrate chain=%v, want %v", chains["integrate"], want)
	}
	for _, key := range want[3:] {
		m, err := modelByKey(key)
		if err != nil || !strings.HasSuffix(m.Summary, "; needs --reason to produce, integrate, critically review or run orch do") {
			t.Fatalf("%s: %q, %v", key, m.Summary, err)
		}
	}
}

func TestFallbackMediumReason(t *testing.T) {
	for _, tc := range []struct {
		name, prior, purpose, reason, key, want string
		rotate                                  bool
	}{
		{"move to medium", "codex-high-l", "impl", "", "codex-high-m", "fallback from codex-high-l", false},
		{"between medium keys", "codex-high-m", "impl", "resolve ownership", "claude-high-m", "resolve ownership; fallback from codex-high-m", false},
		{"retry same key", "codex-high-m", "impl", "resolve ownership", "codex-high-m", "resolve ownership", true},
		{"retry legacy key", "codex-high-m", "impl", "", "codex-high-m", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, f := overflowFixture(t)
			timings.TrustSettlePrompt = 0
			timings.KeyGap = 0
			if tc.rotate {
				t.Setenv("ORCH_ACCOUNT_CMD", "echo LABEL=alternate #")
			}
			herdrRun = func(args ...string) ([]byte, error) {
				switch strings.Join(args[:2], " ") {
				case "pane send-text", "agent send-keys":
					return []byte(`{"result":{}}`), nil
				case "pane read", "agent read":
					return []byte(`{"result":{"text":"[orch worker original-f1]"}}`), nil
				}
				return f.run(args...)
			}
			contract := r.contractPath("original")
			if err := os.WriteFile(contract, []byte(contractTemplate(r, "original", roleProduce, tc.prior)), 0600); err != nil {
				t.Fatal(err)
			}
			if err := withRun(r.ID, func(r *Run) error {
				r.Workers = append(r.Workers, &Worker{
					Name: "original", Key: tc.prior, Kind: "codex", Family: familyOpenAI,
					Role: roleProduce, Purpose: tc.purpose, Reason: tc.reason, Account: "primary",
					Cwd: t.TempDir(), Contract: contract, Tried: []string{tc.prior},
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			name, err := doFallback(r.ID, "original", "manual")
			if err != nil {
				t.Fatal(err)
			}
			saved, err := loadRun(r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if worker := saved.worker(name); worker == nil || worker.Key != tc.key || worker.Reason != tc.want {
				t.Fatalf("replacement=%+v, want %s reason %q", worker, tc.key, tc.want)
			}
		})
	}
	t.Run("inline", func(t *testing.T) {
		taskEnv(t)
		cleanModelEnv(t)
		fakeCLI(t, "codex", `echo '{"type":"error","message":"Selected model is at capacity"}'; exit 1`)
		fakeCLI(t, "claude", `printf '%s\n' '{"result":"checked source\nstatus: done"}'`)
		r := dagRunFixture(t, `nodes:
  - {name: recon, model: codex-high-l, role: recon, purpose: impl, pane: false}
`, "recon")
		var out bytes.Buffer
		st, err := dagRun(r.ID, 10*time.Second, &out)
		if err != nil || st.Nodes["recon"].Status != "done" {
			t.Fatalf("inline DAG: %v\n%s", err, &out)
		}
		replacement, err := readTask(r.ID, st.Nodes["recon"].Worker)
		if err != nil || replacement.Key != "claude-high-m" || replacement.Reason != "fallback from codex-high-l" {
			t.Fatalf("inline replacement=%+v err=%v\n%s", replacement, err, &out)
		}
	})
}

func TestMeasurementsPreserveModelID(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	for _, tc := range []struct {
		name, key, display, raw, want string
	}{
		{"new", "claude-high-l", "opus-5.5-low", "opus-5.5-medium", "opus-5.5-medium"},
		{"legacy", "claude-high-l", "opus-5.5-medium", "", "opus-5.5-medium"},
		{"codex", "codex-high-l", "gpt-6.2-sol", "gpt-6.2-sol", "gpt-6.2-sol"},
		{"missing-id", "codex-high-l", "", "", "codex-high-l"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := &Task{ID: "task", Run: tc.name, Key: tc.key, ModelID: tc.display, ModelRaw: tc.raw}
			worker := &Worker{Name: "writer", Role: roleProduce, Key: tc.key, ModelID: tc.display, ModelRaw: tc.raw}
			if err := recordTaskMeasurement(task); err != nil {
				t.Fatal(err)
			}
			if err := recordPaneCompletion(tc.name, worker, "done"); err != nil {
				t.Fatal(err)
			}
			if err := recordPaneCompletion(tc.name, worker, "done"); err != nil {
				t.Fatalf("completion replay: %v", err)
			}
			rows, err := loadMeasurements()
			if err != nil {
				t.Fatal(err)
			}
			var models []string
			for _, row := range rows {
				if row.Session == tc.name {
					models = append(models, row.Model)
				}
			}
			if !slices.Equal(models, []string{tc.want, tc.want}) {
				t.Fatalf("measured task and pane models=%v, want %s", models, tc.want)
			}
		})
	}
}
