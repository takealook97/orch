package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A quota cooldown remembers a provider usage-limit stop per CLI kind and account,
// so orch spawn refuses that key until the limit resets instead of opening a pane
// that only waits for the same stop.

const (
	defaultQuotaCooldown = 3 * time.Hour
	maxQuotaCooldown     = 24 * time.Hour
)

type quotaEntry struct {
	Key    string    `json:"key"`
	Seen   time.Time `json:"seen"`
	Until  time.Time `json:"until"`
	Source string    `json:"source,omitempty"`
}

type quotaState struct {
	Entries map[string]quotaEntry `json:"entries"`
}

func quotaPath() string { return filepath.Join(orchHome(), "quota.json") }

// quotaCooldown reads ORCH_QUOTA_COOLDOWN; 0 disables the feature.
func quotaCooldown() time.Duration {
	v := envOrch("QUOTA_COOLDOWN")
	if v == "" {
		return defaultQuotaCooldown
	}
	if v == "0" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return defaultQuotaCooldown
	}
	return d
}

func quotaID(kind, account string) string { return kind + "|" + account }

// stableAccount reports whether a pane account names one login. A cr-rotated
// pane (label "cr") may run on any account, so it is neither recorded nor checked.
func stableAccount(account string) bool { return account != "" && account != "cr" }

// loadQuotaState treats a missing or corrupt file as empty.
func loadQuotaState() quotaState {
	st := quotaState{Entries: map[string]quotaEntry{}}
	b, err := os.ReadFile(quotaPath())
	if err != nil {
		return st
	}
	var loaded quotaState
	if json.Unmarshal(b, &loaded) != nil || loaded.Entries == nil {
		return st
	}
	return loaded
}

func withQuotaLock(fn func() error) error {
	if err := os.MkdirAll(orchHome(), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(quotaPath()+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

// updateQuota applies change to a copy without expired entries and writes it atomically.
func updateQuota(now time.Time, change func(map[string]quotaEntry)) error {
	return withQuotaLock(func() error {
		entries := map[string]quotaEntry{}
		for id, e := range loadQuotaState().Entries {
			if now.Before(e.Until) {
				entries[id] = e
			}
		}
		change(entries)
		b, err := json.MarshalIndent(quotaState{Entries: entries}, "", "  ")
		if err != nil {
			return err
		}
		return atomicStateWrite(quotaPath(), append(b, '\n'))
	})
}

func recordQuota(kind, account, key, screen, source string, now time.Time) error {
	cooldown := quotaCooldown()
	if cooldown == 0 || !stableAccount(account) {
		return nil
	}
	id := quotaID(kind, account)
	return updateQuota(now, func(entries map[string]quotaEntry) {
		// The reaper sees the same quota screen on every poll; keep the first record.
		if old, ok := entries[id]; ok && old.Source == source {
			return
		}
		entries[id] = quotaEntry{Key: key, Seen: now, Until: quotaUntil(screen, now, cooldown), Source: source}
	})
}

func quotaActive(kind, account string, now time.Time) (quotaEntry, bool) {
	if quotaCooldown() == 0 || !stableAccount(account) {
		return quotaEntry{}, false
	}
	e, ok := loadQuotaState().Entries[quotaID(kind, account)]
	if !ok || !now.Before(e.Until) {
		return quotaEntry{}, false
	}
	return e, true
}

func clearQuota(kind, account string) error {
	return updateQuota(time.Now(), func(entries map[string]quotaEntry) {
		delete(entries, quotaID(kind, account))
	})
}

var (
	quotaInRE = regexp.MustCompile(`\bin\s+(?:(\d+)\s*(?:h|hr|hrs|hour|hours)\b)?\s*(?:(\d+)\s*(?:m|min|mins|minute|minutes)\b)?`)
	quotaAtRE = regexp.MustCompile(`\bat\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)?\b`)
)

// quotaUntil reads a reset hint from the quota screen, else uses now + cooldown.
// The result is capped at now + 24h.
func quotaUntil(screen string, now time.Time, cooldown time.Duration) time.Time {
	until := now.Add(cooldown)
	if t, ok := parseQuotaReset(strings.ToLower(screen), now); ok {
		until = t
	}
	if limit := now.Add(maxQuotaCooldown); until.After(limit) {
		until = limit
	}
	return until
}

func parseQuotaReset(s string, now time.Time) (time.Time, bool) {
	for _, m := range quotaInRE.FindAllStringSubmatch(s, -1) {
		if m[1] == "" && m[2] == "" {
			continue
		}
		h, _ := strconv.Atoi(m[1])
		mins, _ := strconv.Atoi(m[2])
		if d := time.Duration(h)*time.Hour + time.Duration(mins)*time.Minute; d > 0 {
			return now.Add(d), true
		}
	}
	for _, m := range quotaAtRE.FindAllStringSubmatch(s, -1) {
		if m[2] == "" && m[3] == "" {
			continue // a bare number ("at 3") is not a clock time
		}
		h, _ := strconv.Atoi(m[1])
		mins, _ := strconv.Atoi(m[2])
		switch {
		case m[3] != "" && (h < 1 || h > 12):
			continue
		case m[3] == "pm" && h != 12:
			h += 12
		case m[3] == "am" && h == 12:
			h = 0
		}
		if h > 23 || mins > 59 {
			continue
		}
		t := time.Date(now.Year(), now.Month(), now.Day(), h, mins, 0, 0, now.Location())
		if !t.After(now) {
			t = t.AddDate(0, 0, 1)
		}
		return t, true
	}
	return time.Time{}, false
}

// noteQuota records a quota stop seen on a worker's screen; errors go to stderr only.
func noteQuota(runID string, w *Worker, screen string) {
	if w == nil {
		return
	}
	if err := recordQuota(w.Kind, w.Account, w.Key, screen, runID+"/"+w.Name, time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, "orch: warning: record quota cooldown:", err)
	}
}

// clearQuotaAfterDone lifts a cooldown once a worker of that kind and account,
// started after the stop was seen, finished done.
func clearQuotaAfterDone(w *Worker, status string) {
	if status != "done" || w == nil {
		return
	}
	e, ok := quotaActive(w.Kind, w.Account, time.Now())
	if !ok || !w.Started.After(e.Seen) {
		return
	}
	if err := clearQuota(w.Kind, w.Account); err != nil {
		fmt.Fprintln(os.Stderr, "orch: warning: clear quota cooldown:", err)
	}
}

var errQuotaCooldown = errors.New("quota exhausted")

// quotaGate decides a spawn on a key in cooldown. It returns the model to start
// and, when a DAG node is rerouted, the run event to record.
func quotaGate(o spawnOpts, m Model, account string, authors, critics []string, now time.Time) (Model, string, error) {
	if o.IgnoreQuota || o.Fallback != "" {
		return m, "", nil
	}
	e, ok := quotaActive(m.Kind, account, now)
	if !ok {
		return m, "", nil
	}
	var next Model
	hasNext := false
	if o.Purpose != "" {
		next, hasNext = nextFallback(o.Purpose, m.Key, o.Role, authors, critics, o.Tried)
	}
	if o.QuotaReroute {
		if o.resumeDAG || !hasNext {
			return m, "", nil
		}
		return next, fmt.Sprintf("quota cooldown: %s starts on %s instead of %s", o.Name, next.Key, m.Key), nil
	}
	msg := fmt.Sprintf("%s %v (seen %s, until %s)", m.Key, errQuotaCooldown, e.Seen.Local().Format("15:04"), e.Until.Local().Format("15:04"))
	if hasNext {
		return m, "", fmt.Errorf("%s; next in %s chain: %s; rerun with --model %s or pass --ignore-quota", msg, o.Purpose, next.Key, next.Key)
	}
	return m, "", fmt.Errorf("%s; pass --ignore-quota", msg)
}
