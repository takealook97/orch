package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCapacityRouteUsesPurposePeers(t *testing.T) {
	cleanModelEnv(t)
	for _, tc := range []struct {
		name, purpose, selected, role, spent, want string
		tried, authors                             []string
	}{
		{name: "Haiku to Luna", purpose: "explore", selected: "claude-low-m", want: "codex-low-h"},
		{name: "Luna to Haiku", purpose: "explore", selected: "codex-medium-h", want: "claude-low-h"},
		{name: "Sonnet to Terra", purpose: "mech-impl", selected: "claude-medium-m", want: "codex-medium-m"},
		{name: "Terra to Sonnet", purpose: "mech-impl", selected: "codex-medium-m", want: "claude-medium-m"},
		{name: "Mechanical verification to Sonnet", purpose: "verify-mech", selected: "codex-low-h", want: "claude-medium-m"},
		{name: "Opus to Sol medium", purpose: "hard-impl", selected: "claude-high-m", want: "codex-high-m"},
		{name: "Critical excludes authors", purpose: "verify-critical", selected: "claude-high-m", role: roleCritical, authors: []string{familyOpenAI}},
		{name: "Critical uses purpose effort", purpose: "verify-critical", selected: "claude-high-m", role: roleCritical, authors: []string{familyGoogle}, want: "codex-high-l"},
		{name: "Alias already tried", purpose: "explore", selected: "claude-low-m", tried: []string{"codex-medium-h"}, want: "codex-medium-m"},
		{name: "Spent Codex", purpose: "explore", selected: "claude-low-m", spent: "codex", want: "gemini-medium-m"},
		{name: "Spent Claude", purpose: "extract", selected: "codex-low-h", spent: "claude", want: "codex-medium-m"},
		{name: "Planned Sol low to Opus low", purpose: "mech-impl", selected: "codex-high-l", want: "claude-high-l"},
		{name: "Planned Opus low to Sol low", purpose: "mech-impl", selected: "claude-high-l", want: "codex-high-l"},
		{name: "No second effort for tried Opus", purpose: "mech-impl", selected: "codex-high-l", tried: []string{"claude-high-m"}, want: "claude-medium-m"},
		{name: "No second effort for tried Sol", purpose: "mech-impl", selected: "claude-high-l", tried: []string{"codex-high-m"}, want: "codex-medium-m"},
		{name: "Exhausted planned chain stays at low effort", purpose: "mech-impl", selected: "codex-high-l", tried: []string{"claude-high-l", "claude-medium-m", "codex-medium-m"}},
		{name: "Exhausted chain", purpose: "explore", selected: "claude-low-m", tried: []string{"codex-medium-h", "codex-medium-m", "gemini-medium-m"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tried := withoutKind(tc.purpose, tc.spent, tc.tried)
			m, ok := selectFallback(tc.purpose, tc.selected, tc.role, tc.authors, nil, tried, true)
			if m.Key != tc.want || ok != (tc.want != "") {
				t.Fatalf("got %q (%t), want %q", m.Key, ok, tc.want)
			}
		})
	}
}

func TestCapacityRouteUsesClaudeCLIModelIdentity(t *testing.T) {
	cleanModelEnv(t)
	t.Setenv("CLAUDE_LOW_M", "claude-haiku-5-5")
	m, ok := selectFallback("explore", "codex-low-h", roleRecon, nil, nil, []string{"claude-low-m"}, true)
	if !ok || m.Key != "codex-medium-m" {
		t.Fatalf("got %q (%t), want Terra after Haiku exhausted", m.Key, ok)
	}
}

func TestFallbackRequiresExplicitFrontierReplacement(t *testing.T) {
	cleanModelEnv(t)
	for _, key := range []string{"codex-top-h", "codex-top-m", "claude-top-h", "claude-top-m"} {
		for _, capacity := range []bool{false, true} {
			if m, ok := selectFallback("explore", key, roleRecon, nil, nil, nil, capacity); ok {
				t.Errorf("%s capacity=%t unexpectedly fell back to %s", key, capacity, m.Key)
			}
		}
	}
}

func TestDagCapacityRecoveryIsBoundedToConfirmedProviderStops(t *testing.T) {
	for _, tc := range []struct {
		name, model, output, status string
		replaced                    bool
	}{
		{"capacity", "claude-low-m", `{"type":"error","error":{"type":"overloaded_error"}}`, "done", true},
		{"policy", "claude-low-m", `{"type":"error","message":"safety policy: quota exceeded"}`, "failed", false},
		{"permission", "claude-low-m", `{"type":"error","message":"permission denied: quota exceeded"}`, "failed", false},
		{"quoted tool output", "claude-low-m", `{"type":"item.completed","item":{"text":"quota exceeded","error":"model is at capacity"}}`, "failed", false},
		{"unknown error", "claude-low-m", "Error: tests failed after printing quota exceeded", "failed", false},
		{"structured unknown error", "claude-low-m", `{"type":"error","message":"Tests failed after printing quota exceeded"}`, "failed", false},
		{"plain denial after structured capacity", "claude-low-m", `{"type":"error","error":{"type":"overloaded_error"}}` + "\nPermission denied", "failed", false},
		{"frontier medium", "claude-top-m", `{"type":"error","error":{"type":"overloaded_error"}}`, "blocked", false},
		{"frontier high", "claude-top-h", `{"type":"error","error":{"type":"overloaded_error"}}`, "blocked", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeCLI(t, "claude", "echo '"+tc.output+"'; exit 1")
			fakeCLI(t, "codex", `printf 'found it\nstatus: done\n'`)
			y := "nodes:\n  - {name: recon, model: " + tc.model + ", role: recon, purpose: explore, pane: false}\n"
			r := dagRunFixture(t, y, "recon")
			var out strings.Builder
			st, err := dagRun(r.ID, time.Minute, &out)
			if st == nil {
				t.Fatalf("DAG state unavailable: %v\n%s", err, out.String())
			}
			if ns := st.Nodes["recon"]; ns.Status != tc.status || (ns.Worker == "task-2") != tc.replaced {
				t.Fatalf("recon = %+v\n%s", ns, out.String())
			}
		})
	}
}

func TestPaneCapacityRouteReplacesExplicitSonnetWithTerra(t *testing.T) {
	r, f := overflowFixture(t)
	cleanModelEnv(t)
	timings.TrustSettlePrompt = 0
	timings.KeyGap = 0
	herdrRun = func(args ...string) ([]byte, error) {
		switch strings.Join(args[:2], " ") {
		case "pane send-text", "agent send-keys":
			return []byte(`{"result":{}}`), nil
		case "pane read", "agent read":
			return []byte(`{"result":{"text":"[orch worker first-f1]"}}`), nil
		}
		return f.run(args...)
	}
	w, err := spawn(spawnOpts{Run: r.ID, Key: "claude-medium-m", Name: "first", Role: roleProduce,
		Purpose: "mech-impl", Account: "same", Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	contract := r.contractPath(w.Name)
	if err := os.WriteFile(contract, []byte(contractTemplate(r, w.Name, w.Role, w.Key)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := withRun(r.ID, func(r *Run) error { r.worker(w.Name).Contract = contract; return nil }); err != nil {
		t.Fatal(err)
	}
	name, err := capacityFallback(r.ID, w.Name, "quota exhausted", "Error: quota exceeded", false)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := loadRun(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if replacement := saved.worker(name); replacement == nil || replacement.Key != "codex-medium-m" || saved.worker(w.Name).Pane != "" {
		t.Fatalf("old worker = %+v, replacement = %+v", saved.worker(w.Name), replacement)
	}
}

func TestTaskProviderStopOrderingAndQuotaBanner(t *testing.T) {
	const capErr = `{"type":"error","message":"Selected model is at capacity"}` + "\n" +
		`{"type":"turn.failed","error":{"message":"Selected model is at capacity"}}`
	const quoted = `{"type":"item.completed","item":{"type":"agent_message","text":"fixed permission denied bug"}}`
	const banner = "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 140h37m24s."
	for _, tc := range []struct {
		name, raw, note string
		clean           bool
		want            providerStop
	}{
		{"quoted denial then final capacity", quoted + "\n" + capErr, "", false, providerCapacity},
		{"older transient error then success", `{"type":"error","message":"model is at capacity, retrying"}` + "\n" + `{"type":"turn.completed"}`, "", true, providerAvailable},
		{"claude error then ok result", `{"type":"result","is_error":true,"result":"overloaded_error"}` + "\n" + `{"type":"result","is_error":false,"result":"done"}`, "", true, providerAvailable},
		{"success then final capacity", `{"type":"turn.completed"}` + "\n" + capErr, "", false, providerCapacity},
		{"denial event in error", `{"type":"error","message":"permission denied: model is at capacity"}`, "", false, providerAvailable},
		{"denied before final capacity", `{"type":"error","message":"safety policy"}` + "\n" + capErr, "", false, providerAvailable},
		{"denied actions note", capErr, "provider denied required actions", false, providerAvailable},
		{"plain screen denial", "permission denied\n" + "Selected model is at capacity", "", false, providerAvailable},
		{"plain screen capacity", "Error: Selected model is at capacity", "", false, providerCapacity},
		{"non-error quoted output", `{"type":"item.completed","item":{"text":"model is at capacity"}}`, "", false, providerAvailable},
		{"gemini banner", banner, "", false, providerQuota},
		{"gemini banner with marker", "⚠️ " + banner, "", false, providerQuota},
		{"quoted banner prose", `he printed "Individual quota reached" earlier`, "", false, providerAvailable},
		{"banner in agent message", `{"type":"item.completed","item":{"text":"Individual quota reached"}}`, "", false, providerAvailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := taskProviderStop([]byte(tc.raw), tc.note, tc.clean); got != tc.want {
				t.Fatalf("got %d want %d", got, tc.want)
			}
		})
	}
	if !quotaText(banner) || quotaText("> Individual quota reached.\n") || quotaText("  │ Individual quota reached") {
		t.Fatal("quotaText must accept only the anchored banner")
	}
}

func TestDagCodexCompletionAfterTransientCapacityStaysDone(t *testing.T) {
	old := capacityDelay
	capacityDelay = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { capacityDelay = old })
	const events = `'{"type":"error","message":"Selected model is at capacity"}' ` +
		`'{"type":"item.completed","item":{"type":"agent_message","text":"found it\nstatus: done"}}' ` +
		`'{"type":"turn.completed"}'`
	for _, tc := range []struct{ name, session string }{
		{"no session", ""},
		{"with session", `'{"type":"thread.started","thread_id":"t-1"}' `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := t.TempDir() + "/calls"
			fakeCLI(t, "codex", "echo x >> "+calls+"; printf '%s\\n' "+tc.session+events+"; exit 0")
			fakeCLI(t, "claude", "echo replaced; exit 0")
			y := "nodes:\n  - {name: recon, model: codex-low-h, role: recon, purpose: explore, pane: false}\n"
			r := dagRunFixture(t, y, "recon")
			var out strings.Builder
			st, err := dagRun(r.ID, time.Minute, &out)
			if st == nil {
				t.Fatalf("DAG state unavailable: %v\n%s", err, out.String())
			}
			if ns := st.Nodes["recon"]; ns.Status != "done" || ns.Worker == "task-2" {
				t.Fatalf("recon = %+v\n%s", ns, out.String())
			}
			if b, _ := os.ReadFile(calls); strings.Count(string(b), "x") != 1 {
				t.Fatalf("codex ran %d times, want 1 (no resume of a completed turn)", strings.Count(string(b), "x"))
			}
		})
	}
}

func TestWaitIgnoresFencedGeminiBannerButStopsOnRealOne(t *testing.T) {
	const banner = "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 140h37m24s."
	for _, tc := range []struct {
		name, screen string
		quota        bool
	}{
		{"real banner", banner, true},
		{"fenced banner", "```\n" + banner + "\n```", false},
		{"fence opened above the tail", "```text\n" + strings.Repeat("log line\n", 14) + banner + "\n```", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ORCH_HOME", t.TempDir())
			t.Setenv("ORCH_RUN", "")
			t.Setenv("ORCH_MUX", "herdr")
			t.Setenv("HERDR_PANE_ID", "w1:p1")
			r, err := createRun("fence-test", "light", "", "")
			if err != nil {
				t.Fatal(err)
			}
			const name, pane = "g", "w1:p2"
			if err := withRun(r.ID, func(saved *Run) error {
				saved.Workers = append(saved.Workers, &Worker{Name: name, Status: "prompted", Pane: pane, Result: r.resultPath(name)})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			fake := &fakeHerd{panes: []string{"w1:p1", pane}, agents: map[string]string{name: "idle"}}
			previous := herdrRun
			t.Cleanup(func() { herdrRun = previous })
			text, _ := json.Marshal(tc.screen)
			herdrRun = func(args ...string) ([]byte, error) {
				if len(args) >= 2 && args[0] == "agent" && args[1] == "read" {
					return []byte(`{"result":{"text":` + string(text) + `}}`), nil
				}
				return fake.run(args...)
			}
			outcomes, err := waitWorkers(r.ID, []string{name}, time.Second, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(outcomes) == 1 && outcomes[0].Status == "quota"; got != tc.quota {
				t.Fatalf("wait outcomes=%+v, want quota=%t", outcomes, tc.quota)
			}
		})
	}
}
