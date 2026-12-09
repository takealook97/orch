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

// candidateAccount resolves the account a candidate kind would really launch with,
// the way spawn does: the pane account mode for hook, best and cr, else the shared
// labels as the kind's own Head login. ok is false when it cannot be resolved.
func candidateAccount(o spawnOpts, kind string, acc Account) (Account, bool) {
	if o.Account == "hook" || o.Account == "best" || acc.Label == "cr" {
		got, _, err := paneAccount(o.Account, kind, o.Exclude)
		return got, err == nil
	}
	if acc.Label == "same" || acc.Label == "default" {
		return sameAccount(kind), true
	}
	return acc, true
}

// quotaLaunchDir is the directory spawn launches in before a worktree exists.
func quotaLaunchDir(o spawnOpts) string {
	dir := o.Cwd
	if o.Worktree != "" {
		dir = o.Worktree
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	return dir
}

// quotaCooling reports whether a candidate key would itself be refused for cooldown,
// or cannot be checked because its account does not resolve.
func quotaCooling(o spawnOpts, m Model, acc Account, now time.Time) bool {
	cand, ok := candidateAccount(o, m.Kind, acc)
	if !ok {
		return true
	}
	_, cooling := quotaActive(m.Kind, cand.Label, accountProfile(m.Kind, cand, quotaLaunchDir(o)), now)
	return cooling
}

// quotaFallback walks the purpose chain for the first candidate that is not in
// cooldown under the account it would launch with, and that spawn's own
// pre-launch validation would accept.
func quotaFallback(o spawnOpts, m Model, acc Account, authors, critics []string, now time.Time) (Model, bool) {
	if o.Purpose == "" {
		return Model{}, false
	}
	tried := slices.Clone(o.Tried)
	for {
		next, ok := nextFallback(o.Purpose, m.Key, o.Role, authors, critics, tried)
		if !ok {
			return Model{}, false
		}
		tried = append(tried, next.Key)
		if checkFrontierUse(next.Key, o.Role, o.Purpose) != nil || checkMediumReason(next.Key, o.Role, o.Reason) != nil || quotaCooling(o, next, acc, now) {
			continue
		}
		return next, true
	}
}

// quotaGate decides a spawn on a key in cooldown. It returns the model to start
// and, when a DAG node is rerouted, the run event to record.
func quotaGate(o spawnOpts, m Model, acc Account, authors, critics []string, now time.Time) (Model, string, error) {
	if o.IgnoreQuota || o.Fallback != "" {
		return m, "", nil
	}
	e, ok := quotaActive(m.Kind, acc.Label, accountProfile(m.Kind, acc, quotaLaunchDir(o)), now)
	if !ok {
		return m, "", nil
	}
	if o.QuotaReroute && o.resumeDAG {
		return m, "", nil
	}
	next, hasNext := quotaFallback(o, m, acc, authors, critics, now)
	if o.QuotaReroute {
		if !hasNext {
			return m, "", nil
		}
		return next, fmt.Sprintf("quota cooldown: %s starts on %s instead of %s", o.Name, next.Key, m.Key), nil
	}
	const stamp = "2006-01-02 15:04"
	msg := fmt.Sprintf("%s %v for %s account %s (seen %s, until %s)", m.Key, errQuotaCooldown, m.Kind, acc.Label, e.Seen.Local().Format(stamp), e.Until.Local().Format(stamp))
	if hasNext {
		return m, "", fmt.Errorf("%s; next in %s chain: %s; rerun with --model %s or pass --ignore-quota", msg, o.Purpose, next.Key, next.Key)
	}
	return m, "", fmt.Errorf("%s; pass --ignore-quota", msg)
}
