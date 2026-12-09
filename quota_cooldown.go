package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

// quotaID keys an entry by kind and account label. The shared labels "same" and
// "default" name whatever login the profile directory holds, so their key also
// carries that directory.
func quotaID(kind, account, profile string) string {
	if account == "same" || account == "default" {
		return kind + "|" + account + "|" + profile
	}
	return kind + "|" + account
}

// profileVars name the environment variable that selects each kind's profile directory.
var profileVars = map[string]string{"codex": "CODEX_HOME", "claude": "CLAUDE_CONFIG_DIR"}

// accountProfile returns the profile directory a "same" or "default" account launches
// with, as the worker sees it from dir: a relative value is joined to dir, then
// symlinks are resolved (the cleaned absolute path when that fails). It returns ""
// for other labels and unset variables.
func accountProfile(kind string, acc Account, dir string) string {
	if acc.Label != "same" && acc.Label != "default" {
		return ""
	}
	prefix := profileVars[kind] + "="
	if prefix == "=" {
		return ""
	}
	for _, kv := range acc.Env {
		if v, ok := strings.CutPrefix(kv, prefix); ok && v != "" {
			if !filepath.IsAbs(v) && dir != "" {
				v = filepath.Join(dir, v)
			}
			if abs, err := filepath.Abs(v); err == nil {
				v = abs
			}
			if real, err := filepath.EvalSymlinks(v); err == nil {
				return real
			}
			return filepath.Clean(v)
		}
	}
	return ""
}

// stableAccount reports whether a pane account names one login. A cr-rotated
// pane (label "cr") may run on any account, so it is neither recorded nor checked.
func stableAccount(account string) bool { return account != "" && account != "cr" }

// loadQuotaState treats a missing, corrupt or non-regular file (a FIFO would block) as empty.
func loadQuotaState() quotaState {
	st := quotaState{Entries: map[string]quotaEntry{}}
	if fi, err := os.Lstat(quotaPath()); err != nil || !fi.Mode().IsRegular() {
		return st
	}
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

func recordQuota(kind, account, profile, key, screen, source string, now time.Time) error {
	cooldown := quotaCooldown()
	if cooldown == 0 || !stableAccount(account) {
		return nil
	}
	id := quotaID(kind, account, profile)
	return updateQuota(now, func(entries map[string]quotaEntry) {
		// The reaper sees the same quota screen on every poll; keep the first record.
		if old, ok := entries[id]; ok && old.Source == source {
			return
		}
		entries[id] = quotaEntry{Key: key, Seen: now, Until: quotaUntil(screen, now, cooldown), Source: source}
	})
}

func quotaActive(kind, account, profile string, now time.Time) (quotaEntry, bool) {
	if quotaCooldown() == 0 || !stableAccount(account) {
		return quotaEntry{}, false
	}
	e, ok := loadQuotaState().Entries[quotaID(kind, account, profile)]
	if !ok || !now.Before(e.Until) {
		return quotaEntry{}, false
	}
	return e, true
}

var (
	quotaInRE   = regexp.MustCompile(`\bin\s+(\d+\s*[a-z]+(?:[\s,]*(?:and\s+)?\d+\s*[a-z]+)*)`)
	quotaUnitRE = regexp.MustCompile(`(\d+)\s*([a-z]+)`)
	quotaAtRE   = regexp.MustCompile(`\bat\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)?\b`)
)

// quotaUntil reads a reset hint from the quota lines, else uses now + cooldown.
// The result is capped at now + 24h.
func quotaUntil(screen string, now time.Time, cooldown time.Duration) time.Time {
	until := now.Add(cooldown)
	if t, ok := parseQuotaReset(strings.ToLower(quotaWindow(screen)), now); ok {
		until = t
	}
	if limit := now.Add(maxQuotaCooldown); until.After(limit) {
		until = limit
	}
	return until
}

// quotaWindowLines is how many lines from the quota line on may carry the reset hint.
const quotaWindowLines = 3

// quotaWindow returns the last line quota detection matches plus the two lines after
// it, so unrelated scrollback cannot supply a reset time. A screen without a
// detectable quota line gives an empty window, so the default cooldown applies.
func quotaWindow(screen string) string {
	lines := tailLines(screen)
	at := -1
	for i, l := range lines {
		one := []string{l}
		if containsMarker(one, quotaMarkers) || containsMarker(one, crExhaustedMarkers) || geminiQuotaBanner(l) {
			at = i
		}
	}
	if at < 0 {
		return ""
	}
	return strings.Join(lines[at:min(at+quotaWindowLines, len(lines))], "\n")
}

var quotaUnits = map[string]time.Duration{
	"h": time.Hour, "hr": time.Hour, "hrs": time.Hour, "hour": time.Hour, "hours": time.Hour,
	"m": time.Minute, "min": time.Minute, "mins": time.Minute, "minute": time.Minute, "minutes": time.Minute,
	"s": time.Second, "sec": time.Second, "secs": time.Second, "second": time.Second, "seconds": time.Second,
}

// quotaInDuration parses "2h 15m", "3 hours" or "140h37m24s"; an unknown unit stops the sum.
func quotaInDuration(s string) time.Duration {
	var d time.Duration
	for _, m := range quotaUnitRE.FindAllStringSubmatch(s, -1) {
		unit, ok := quotaUnits[m[2]]
		if !ok {
			break
		}
		n, _ := strconv.Atoi(m[1])
		d += time.Duration(n) * unit
	}
	return d
}

func quotaAtTime(m []string, now time.Time) (time.Time, bool) {
	if m[2] == "" && m[3] == "" {
		return time.Time{}, false // a bare number ("at 3") is not a clock time
	}
	h, _ := strconv.Atoi(m[1])
	mins, _ := strconv.Atoi(m[2])
	switch {
	case m[3] != "" && (h < 1 || h > 12):
		return time.Time{}, false
	case m[3] == "pm" && h != 12:
		h += 12
	case m[3] == "am" && h == 12:
		h = 0
	}
	if h > 23 || mins > 59 {
		return time.Time{}, false
	}
	t := time.Date(now.Year(), now.Month(), now.Day(), h, mins, 0, 0, now.Location())
	if !t.After(now) {
		t = t.AddDate(0, 0, 1)
	}
	return t, true
}

// parseQuotaReset returns the first valid reset hint in text order.
func parseQuotaReset(s string, now time.Time) (time.Time, bool) {
	best, found, pos := time.Time{}, false, len(s)+1
	for _, idx := range quotaInRE.FindAllStringSubmatchIndex(s, -1) {
		if d := quotaInDuration(s[idx[2]:idx[3]]); d > 0 && idx[0] < pos {
			best, found, pos = now.Add(d), true, idx[0]
			break
		}
	}
	for _, idx := range quotaAtRE.FindAllStringSubmatchIndex(s, -1) {
		if idx[0] >= pos {
			break
		}
		m := make([]string, 4)
		for g := 0; g < 4; g++ {
			if idx[2*g] >= 0 {
				m[g] = s[idx[2*g]:idx[2*g+1]]
			}
		}
		if t, ok := quotaAtTime(m, now); ok {
			return t, true
		}
	}
	return best, found
}

// noteQuota records a quota stop seen on a worker's screen once per worker, so an
// unchanged quota screen cannot renew the cooldown; errors go to stderr only.
func noteQuota(runID string, w *Worker, screen string) {
	if w == nil || w.QuotaRecorded {
		return
	}
	if quotaCooldown() == 0 || !stableAccount(w.Account) {
		return // nothing is written, so the worker's one record stays unused
	}
	if err := recordQuota(w.Kind, w.Account, w.QuotaProfile, w.Key, screen, runID+"/"+w.Name, time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, "orch: warning: record quota cooldown:", err)
		return
	}
	w.QuotaRecorded = true
	if err := withRun(runID, func(cur *Run) error {
		if cw := cur.worker(w.Name); cw != nil {
			cw.QuotaRecorded = true
		}
		return nil
	}); err != nil {
		fmt.Fprintln(os.Stderr, "orch: warning: mark quota recorded:", err)
	}
}

// quotaBeforeClear lets tests publish a stop between the unlocked check and the locked update.
var quotaBeforeClear func()

// clearQuotaAfterDone lifts a cooldown once a worker of that kind and account,
// started after the stop was seen, finished done. The Seen comparison and the
// deletion share one locked read-modify-write.
func clearQuotaAfterDone(w *Worker, status string) {
	if status != "done" || w == nil {
		return
	}
	if _, ok := quotaActive(w.Kind, w.Account, w.QuotaProfile, time.Now()); !ok {
		return
	}
	if quotaBeforeClear != nil {
		quotaBeforeClear()
	}
	id := quotaID(w.Kind, w.Account, w.QuotaProfile)
	if err := updateQuota(time.Now(), func(entries map[string]quotaEntry) {
		if e, ok := entries[id]; ok && w.Started.After(e.Seen) {
			delete(entries, id)
		}
	}); err != nil {
		fmt.Fprintln(os.Stderr, "orch: warning: clear quota cooldown:", err)
	}
}

var errQuotaCooldown = errors.New("quota exhausted")

// launchChoice is the key a spawn starts on, with the account and wrapper path it launches with.
type launchChoice struct {
	Model   Model
	Account Account
	Path    string
	// Profile is the account profile identity computed once for this account and
	// launch directory; the check and Worker.QuotaProfile both use it.
	Profile string
}

// quotaAccounts resolves pane accounts for one quota check: each kind at most once,
// through the same call the launch uses, seeded with the account spawn already has.
type quotaAccounts struct {
	mode    string
	exclude []string
	cwd     string
	got     map[string]launchChoice
	failed  map[string]bool
}

// newQuotaAccounts seeds the entry of the spawn's own kind with the account and
// the profile identity the caller already computed for it.
func newQuotaAccounts(o spawnOpts, kind string, acc Account, path, profile, cwd string) *quotaAccounts {
	return &quotaAccounts{
		mode: o.Account, exclude: o.Exclude, cwd: cwd,
		got:    map[string]launchChoice{kind: {Account: acc, Path: path, Profile: profile}},
		failed: map[string]bool{},
	}
}

// resolve returns the kind's account, wrapper path and profile identity. The
// identity is computed once per kind, when the entry is made, and reused after.
func (q *quotaAccounts) resolve(kind string) (launchChoice, bool) {
	if c, ok := q.got[kind]; ok {
		return c, true
	}
	if q.failed[kind] {
		return launchChoice{}, false
	}
	acc, path, err := paneAccount(q.mode, kind, q.exclude)
	if err != nil {
		q.failed[kind] = true
		return launchChoice{}, false
	}
	c := launchChoice{Account: acc, Path: path, Profile: accountProfile(kind, acc, q.cwd)}
	q.got[kind] = c
	return c, true
}

// quotaCooling reports whether an account is in cooldown for a kind, as seen from
// the launch directory. A label that names no single login is never cooling.
func quotaCooling(kind string, acc Account, profile string, now time.Time) (quotaEntry, bool) {
	return quotaActive(kind, acc.Label, profile, now)
}

// quotaFallback walks the purpose chain for the first candidate that spawn's own
// pre-launch validation accepts. With check set, the candidate's account is resolved
// and a candidate that fails to resolve or is in cooldown is skipped; the chosen
// key comes back with the account and wrapper path it launches with.
func quotaFallback(o spawnOpts, m Model, accounts *quotaAccounts, check bool, cwd string, authors, critics []string, now time.Time) (launchChoice, bool) {
	if o.Purpose == "" {
		return launchChoice{}, false
	}
	tried := slices.Clone(o.Tried)
	for {
		next, ok := nextFallback(o.Purpose, m.Key, o.Role, authors, critics, tried)
		if !ok {
			return launchChoice{}, false
		}
		tried = append(tried, next.Key)
		if checkFrontierUse(next.Key, o.Role, o.Purpose) != nil || checkMediumReason(next.Key, o.Role, o.Reason) != nil {
			continue
		}
		if !check {
			return launchChoice{Model: next}, true
		}
		c, ok := accounts.resolve(next.Kind)
		if !ok {
			continue
		}
		if _, cooling := quotaCooling(next.Kind, c.Account, c.Profile, now); cooling {
			continue
		}
		c.Model = next
		return c, true
	}
}

// quotaGate decides a spawn on a key in cooldown, checked from cwd, the directory
// the worker launches in. It returns the key, account and wrapper path to start
// with and, when a DAG node is rerouted, the run event to record.
func quotaGate(o spawnOpts, m Model, acc Account, path, cwd string, authors, critics []string, now time.Time) (launchChoice, string, error) {
	profile := accountProfile(m.Kind, acc, cwd)
	e, ok := quotaCooling(m.Kind, acc, profile, now)
	keep := launchChoice{Model: m, Account: acc, Path: path, Profile: profile}
	if o.IgnoreQuota || o.Fallback != "" {
		return keep, "", nil
	}
	if !ok {
		return keep, "", nil
	}
	if o.QuotaReroute && o.resumeDAG {
		return keep, "", nil
	}
	accounts := newQuotaAccounts(o, m.Kind, acc, path, profile, cwd)
	// A manual refusal under hook-selected accounts names the next key without
	// resolving its account, so no account hook runs for a key that may never start.
	check := o.QuotaReroute || (o.Account != "hook" && o.Account != "best")
	next, hasNext := quotaFallback(o, m, accounts, check, cwd, authors, critics, now)
	if o.QuotaReroute {
		if !hasNext {
			return keep, "", nil
		}
		return next, fmt.Sprintf("quota cooldown: %s starts on %s instead of %s", o.Name, next.Model.Key, m.Key), nil
	}
	const stamp = "2006-01-02 15:04"
	msg := fmt.Sprintf("%s %v for %s account %s (seen %s, until %s)", m.Key, errQuotaCooldown, m.Kind, acc.Label, e.Seen.Local().Format(stamp), e.Until.Local().Format(stamp))
	if hasNext {
		note := ""
		if !check {
			note = " (account not checked)"
		}
		return keep, "", fmt.Errorf("%s; next in %s chain: %s%s; rerun with --model %s or pass --ignore-quota", msg, o.Purpose, next.Model.Key, note, next.Model.Key)
	}
	return keep, "", fmt.Errorf("%s; pass --ignore-quota", msg)
}
