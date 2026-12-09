package main

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Regression tests for the quota cooldown review (crit-c findings 1-7).

func TestQuotaReviewProfileIdentity(t *testing.T) {
	quotaHome(t)
	now := time.Now()
	for _, c := range []struct{ kind, env, key string }{
		{"codex", "CODEX_HOME", "codex-low-h"},
		{"claude", "CLAUDE_CONFIG_DIR", "claude-low-h"},
	} {
		a, b := t.TempDir(), t.TempDir()
		t.Setenv(c.env, a)
		accA := sameAccount(c.kind)
		if err := recordQuota(c.kind, accA.Label, accountProfile(c.kind, accA, ""), c.key, "", "r/a", now); err != nil {
			t.Fatal(err)
		}
		t.Setenv(c.env, b)
		accB := sameAccount(c.kind)
		if _, ok := quotaActive(c.kind, accB.Label, accountProfile(c.kind, accB, ""), now); ok {
			t.Errorf("%s: profile B refused on profile A's stop", c.kind)
		}
		if _, ok := quotaActive(c.kind, accA.Label, accountProfile(c.kind, accA, ""), now); !ok {
			t.Errorf("%s: profile A no longer refused", c.kind)
		}
	}
	// A hook label ignores the profile directory.
	if err := recordQuota("codex", "acct1", "/x", "codex-low-h", "", "r/h", now); err != nil {
		t.Fatal(err)
	}
	if _, ok := quotaActive("codex", "acct1", "/y", now); !ok {
		t.Error("hook label affected by profile")
	}
	if _, ok := loadQuotaState().Entries["codex|acct1"]; !ok {
		t.Error("hook label key changed shape")
	}
}

func TestQuotaReviewFallbackSkipsCooling(t *testing.T) {
	quotaHome(t)
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	now := time.Now()
	for _, k := range []string{"codex", "claude"} {
		acc := sameAccount(k)
		if err := recordQuota(k, acc.Label, accountProfile(k, acc, ""), k, "", "r/w", now); err != nil {
			t.Fatal(err)
		}
	}
	m, _ := modelByKey("codex-low-h")
	acc := sameAccount("codex")
	o := spawnOpts{Name: "recon", Role: roleRecon, Purpose: "explore", Account: "same"}
	_, _, err := quotaGate(o, m, acc, "", "", nil, nil, now)
	if err == nil || !strings.Contains(err.Error(), "next in explore chain: gemini-medium-m") {
		t.Fatalf("refusal: %v", err)
	}
	o.QuotaReroute = true
	got, ev, err := quotaGate(o, m, acc, "", "", nil, nil, now)
	if err != nil || got.Model.Key != "gemini-medium-m" || !strings.Contains(ev, "starts on gemini-medium-m") {
		t.Fatalf("reroute: %v %s %q", err, got.Model.Key, ev)
	}
	// With every candidate cooling there is no next-key clause and the node keeps its key.
	agy := sameAccount("agy")
	if err := recordQuota("agy", agy.Label, accountProfile("agy", agy, ""), "gemini-medium-m", "", "r/g", now); err != nil {
		t.Fatal(err)
	}
	got, ev, err = quotaGate(o, m, acc, "", "", nil, nil, now)
	if err != nil || got.Model.Key != m.Key || ev != "" {
		t.Fatalf("no candidate reroute: %v %s %q", err, got.Model.Key, ev)
	}
	o.QuotaReroute = false
	if _, _, err := quotaGate(o, m, acc, "", "", nil, nil, now); err == nil || strings.Contains(err.Error(), "next in") {
		t.Fatalf("no candidate refusal: %v", err)
	}
}

func TestQuotaReviewRerouteNeedsReason(t *testing.T) {
	quotaHome(t)
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	now := time.Now()
	acc := sameAccount("codex")
	if err := recordQuota("codex", acc.Label, accountProfile("codex", acc, ""), "codex-high-l", "", "r/w", now); err != nil {
		t.Fatal(err)
	}
	m, _ := modelByKey("codex-high-l")
	o := spawnOpts{Name: "crit", Role: roleCritical, Purpose: "hard-impl", QuotaReroute: true}
	got, _, err := quotaGate(o, m, acc, "", "", []string{"google"}, nil, now)
	if err != nil || got.Model.Key != "claude-medium-m" {
		t.Fatalf("reroute without reason: %v %s", err, got.Model.Key)
	}
	o.Reason = "settle the lock order"
	if got, _, _ := quotaGate(o, m, acc, "", "", []string{"google"}, nil, now); got.Model.Key != "claude-high-m" {
		t.Fatalf("reroute with reason: %s", got.Model.Key)
	}
}

func TestQuotaReviewClearKeepsNewerStop(t *testing.T) {
	quotaHome(t)
	now := time.Now()
	if err := recordQuota("codex", "a", "", "codex-low-h", "", "r/old", now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Kind: "codex", Account: "a", Started: now.Add(-time.Second)}
	// A newer stop is published after the unlocked check but before the locked update.
	quotaBeforeClear = func() {
		if err := recordQuota("codex", "a", "", "codex-low-h", "", "r/new", now); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { quotaBeforeClear = nil })
	clearQuotaAfterDone(w, "done")
	e, ok := quotaActive("codex", "a", "", now)
	if !ok || e.Source != "r/new" {
		t.Fatalf("newer stop deleted: %+v %v", e, ok)
	}
}

func TestQuotaReviewRecordOncePerWorker(t *testing.T) {
	startupTest(t)
	quotaHome(t)
	t.Setenv("ORCH_QUOTA_COOLDOWN", "1h")
	r, err := createRun("quota once", "light", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := withRun(r.ID, func(cur *Run) error {
		cur.Workers = append(cur.Workers, &Worker{Name: "w", Kind: "codex", Account: "acct", Key: "codex-low-h"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	screen := "Usage limit reached"
	loaded, _ := loadRun(r.ID)
	noteQuota(r.ID, loaded.worker("w"), screen)
	if _, ok := quotaActive("codex", "acct", "", time.Now()); !ok {
		t.Fatal("first stop not recorded")
	}
	loaded, _ = loadRun(r.ID)
	if !loaded.worker("w").QuotaRecorded {
		t.Fatal("worker not marked QuotaRecorded")
	}
	// Simulate cooldown expiry deterministically instead of sleeping.
	if err := updateQuota(time.Now(), func(entries map[string]quotaEntry) {
		delete(entries, quotaID("codex", "acct", ""))
	}); err != nil {
		t.Fatal(err)
	}
	loaded, _ = loadRun(r.ID)
	noteQuota(r.ID, loaded.worker("w"), screen)
	if _, ok := quotaActive("codex", "acct", "", time.Now()); ok {
		t.Fatal("same screen recorded a second time")
	}
}

func TestQuotaReviewResetWindow(t *testing.T) {
	quotaHome(t)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.Local)
	cases := []struct {
		screen string
		want   time.Time
	}{
		{"Agent: cached in 15 minutes\nUsage limit reached. Try again at 3:00 PM", time.Date(2026, 12, 9, 15, 0, 0, 0, time.Local)},
		{"⚠ Individual quota reached. Resets in 140h37m24s.", now.Add(24 * time.Hour)},
		{"Usage limit reached.\nline two\nline three\nresets in 45m", now.Add(3 * time.Hour)},
		{"Usage limit reached.\ntry again in 45m", now.Add(45 * time.Minute)},
	}
	for _, c := range cases {
		if got := quotaUntil(c.screen, now, quotaCooldown()); !got.Equal(c.want) {
			t.Errorf("%q: got %v want %v", c.screen, got, c.want)
		}
	}
}

func TestQuotaReviewNonRegularState(t *testing.T) {
	quotaHome(t)
	if err := syscall.Mkfifo(quotaPath(), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_, _ = quotaActive("codex", "acct", "", time.Now())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		// Unblock the reader so the test binary can exit.
		if f, err := os.OpenFile(quotaPath(), os.O_WRONLY, 0); err == nil {
			f.Close()
		}
		t.Fatal("FIFO state file blocked the check")
	}
	if err := os.Remove(quotaPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(quotaPath(), 0700); err != nil {
		t.Fatal(err)
	}
	if _, ok := quotaActive("codex", "acct", "", time.Now()); ok {
		t.Fatal("directory state reported active")
	}
}
