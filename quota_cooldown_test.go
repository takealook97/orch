package main

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func quotaHome(t *testing.T) {
	t.Helper()
	t.Setenv("ORCH_HOME", t.TempDir())
	t.Setenv("ORCH_QUOTA_COOLDOWN", "")
}

// quotaSpawnHerdr serves a Head-only layout and fails the test on any launch call.
func quotaSpawnHerdr(t *testing.T) *[]string {
	t.Helper()
	var launches []string
	herdrRun = func(args ...string) ([]byte, error) {
		switch strings.Join(args[:2], " ") {
		case "pane layout":
			return []byte(`{"result":{"layout":{"area":{"width":90,"height":30},"panes":[{"pane_id":"head","rect":{"width":90,"height":30}}]}}}`), nil
		case "pane list":
			return []byte(`{"result":{"panes":[{"pane_id":"head"}]}}`), nil
		case "pane split", "agent start", "pane run":
			launches = append(launches, strings.Join(args, " "))
			return nil, errors.New("launch not expected")
		}
		return []byte(`{"result":{}}`), nil
	}
	return &launches
}

func TestQuotaCooldown(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.Local)

	t.Run("record and query", func(t *testing.T) {
		quotaHome(t)
		if err := recordQuota("agy", "same", "", "gemini-medium-m", "quota reached", "r/w", now); err != nil {
			t.Fatal(err)
		}
		e, ok := quotaActive("agy", "same", "", now.Add(time.Hour))
		if !ok || e.Key != "gemini-medium-m" || !e.Until.Equal(now.Add(3*time.Hour)) {
			t.Fatalf("active entry: %+v %v", e, ok)
		}
		if _, ok := quotaActive("agy", "same", "", now.Add(3*time.Hour)); ok {
			t.Fatal("entry still active at until")
		}
		// The next write drops the expired entry.
		if err := recordQuota("claude", "acct", "", "claude-medium-m", "", "r/x", now.Add(4*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, ok := loadQuotaState().Entries[quotaID("agy", "same", "")]; ok {
			t.Fatal("expired entry kept")
		}
	})

	t.Run("reset parsing", func(t *testing.T) {
		quotaHome(t)
		cases := []struct {
			screen string
			want   time.Time
		}{
			{"limit resets in 2h 15m", now.Add(2*time.Hour + 15*time.Minute)},
			{"try again in 3 hours", now.Add(3 * time.Hour)},
			{"try again in 45 minutes", now.Add(45 * time.Minute)},
			{"resets at 3:00 pm", time.Date(2026, 12, 9, 15, 0, 0, 0, time.Local)},
			{"resets at 15:00", time.Date(2026, 12, 9, 15, 0, 0, 0, time.Local)},
			{"resets at 9:00", time.Date(2026, 12, 10, 9, 0, 0, 0, time.Local)},
			{"usage limit reached", now.Add(3 * time.Hour)},
			{"try again in 40 hours", now.Add(24 * time.Hour)},
		}
		for _, c := range cases {
			// The reset hint is read only from the quota line and the lines after it.
			if got := quotaUntil("usage limit reached\n"+c.screen, now, quotaCooldown()); !got.Equal(c.want) {
				t.Errorf("%q: got %v want %v", c.screen, got, c.want)
			}
		}
	})

	t.Run("cooldown env", func(t *testing.T) {
		quotaHome(t)
		t.Setenv("ORCH_QUOTA_COOLDOWN", "90m")
		if got := quotaUntil("", now, quotaCooldown()); !got.Equal(now.Add(90 * time.Minute)) {
			t.Fatalf("90m cooldown: %v", got)
		}
		t.Setenv("ORCH_QUOTA_COOLDOWN", "0")
		if err := recordQuota("agy", "same", "", "gemini-medium-m", "", "r/w", now); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(quotaPath()); !os.IsNotExist(err) {
			t.Fatal("disabled cooldown wrote state")
		}
		t.Setenv("ORCH_QUOTA_COOLDOWN", "")
		_ = recordQuota("agy", "same", "", "gemini-medium-m", "", "r/w", time.Now())
		t.Setenv("ORCH_QUOTA_COOLDOWN", "0")
		if _, ok := quotaActive("agy", "same", "", time.Now()); ok {
			t.Fatal("disabled cooldown still checked")
		}
	})

	t.Run("spawn refusal", func(t *testing.T) {
		startupTest(t)
		cleanModelEnv(t)
		quotaHome(t)
		t.Setenv("ORCH_ROLE", "")
		t.Setenv("HERDR_ENV", "1")
		t.Setenv("HERDR_PANE_ID", "head")
		r, err := createRun("quota", "light", "", "")
		if err != nil {
			t.Fatal(err)
		}
		launches := quotaSpawnHerdr(t)
		acc := sameAccount("agy").Label
		if err := recordQuota("agy", acc, "", "gemini-medium-m", "", "old/w", time.Now()); err != nil {
			t.Fatal(err)
		}
		next, ok := nextFallback(roleNeutral, "gemini-medium-m", roleNeutral, []string{familyAnthropic}, nil, nil)
		if !ok {
			t.Fatal("no next key")
		}
		w, err := spawn(spawnOpts{Account: "same", Run: r.ID, Key: "gemini-medium-m", Name: "neutral", Role: roleNeutral, AuthorFamilies: []string{familyAnthropic}})
		if err == nil || w != nil {
			t.Fatalf("spawn not refused: %v", err)
		}
		t.Logf("refusal: %v", err)
		for _, want := range []string{"quota exhausted", "next in verify-neutral chain: " + next.Key, "--model " + next.Key, "--ignore-quota"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("message %q lacks %q", err, want)
			}
		}
		if len(*launches) != 0 {
			t.Fatalf("launch calls: %v", *launches)
		}
		loaded, _ := loadRun(r.ID)
		if loaded.worker("neutral") != nil {
			t.Fatal("refused worker recorded")
		}
	})

	t.Run("bypass and exemptions", func(t *testing.T) {
		quotaHome(t)
		m, _ := modelByKey("gemini-medium-m")
		_ = recordQuota("agy", "same", "", m.Key, "", "r/w", time.Now())
		base := spawnOpts{Name: "n", Role: roleNeutral, Purpose: roleNeutral}
		if _, _, err := quotaGate(base, m, Account{Label: "same"}, "", "", nil, nil, time.Now()); err == nil {
			t.Fatal("expected refusal")
		}
		for name, o := range map[string]spawnOpts{
			"ignore":   {Name: "n", Role: roleNeutral, IgnoreQuota: true},
			"fallback": {Name: "n", Role: roleNeutral, Fallback: "old"},
		} {
			if got, _, err := quotaGate(o, m, Account{Label: "same"}, "", "", nil, nil, time.Now()); err != nil || got.Model.Key != m.Key {
				t.Errorf("%s: %v %s", name, err, got.Model.Key)
			}
		}
		if _, _, err := quotaGate(base, m, Account{Label: "other"}, "", "", nil, nil, time.Now()); err != nil {
			t.Errorf("other account refused: %v", err)
		}
	})

	t.Run("unstable account", func(t *testing.T) {
		quotaHome(t)
		noteQuota("r", &Worker{Name: "w", Kind: "claude", Account: "cr", Key: "claude-medium-m"}, "quota")
		if _, err := os.Stat(quotaPath()); !os.IsNotExist(err) {
			t.Fatal("cr-rotated worker recorded")
		}
	})

	t.Run("clear", func(t *testing.T) {
		quotaHome(t)
		seen := time.Now()
		_ = recordQuota("agy", "same", "", "gemini-medium-m", "", "r/w", seen)
		clearQuotaAfterDone(&Worker{Kind: "agy", Account: "same", Started: seen.Add(-time.Minute)}, "done")
		if _, ok := quotaActive("agy", "same", "", time.Now()); !ok {
			t.Fatal("older worker cleared the entry")
		}
		clearQuotaAfterDone(&Worker{Kind: "agy", Account: "same", Started: seen.Add(time.Second)}, "partial")
		if _, ok := quotaActive("agy", "same", "", time.Now()); !ok {
			t.Fatal("partial cleared the entry")
		}
		clearQuotaAfterDone(&Worker{Kind: "agy", Account: "same", Started: seen.Add(time.Second)}, "done")
		if _, ok := quotaActive("agy", "same", "", time.Now()); ok {
			t.Fatal("entry not cleared")
		}
	})

	t.Run("DAG", func(t *testing.T) {
		quotaHome(t)
		m, _ := modelByKey("gemini-medium-m")
		_ = recordQuota("agy", "same", "", m.Key, "", "r/w", time.Now())
		authors := []string{familyAnthropic}
		next, _ := nextFallback(roleNeutral, m.Key, roleNeutral, authors, nil, nil)
		o := spawnOpts{Name: "node", Role: roleNeutral, Purpose: roleNeutral, QuotaReroute: true}
		got, ev, err := quotaGate(o, m, Account{Label: "same"}, "", "", authors, nil, time.Now())
		if err != nil || got.Model.Key != next.Key || ev != "quota cooldown: node starts on "+next.Key+" instead of gemini-medium-m" {
			t.Fatalf("reroute: %v %s %q", err, got.Model.Key, ev)
		}
		o.resumeDAG = true
		if got, _, err := quotaGate(o, m, Account{Label: "same"}, "", "", authors, nil, time.Now()); err != nil || got.Model.Key != m.Key {
			t.Fatalf("resumed node rerouted: %v %s", err, got.Model.Key)
		}
		// No purpose chain: launch on the original key.
		o = spawnOpts{Name: "node", Role: roleNeutral, QuotaReroute: true}
		if got, ev, err := quotaGate(o, m, Account{Label: "same"}, "", "", authors, nil, time.Now()); err != nil || got.Model.Key != m.Key || ev != "" {
			t.Fatalf("no eligible key: %v %s %q", err, got.Model.Key, ev)
		}
	})
}
