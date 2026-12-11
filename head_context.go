package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// headContextWarnDefault is the inclusive-input token count that triggers the
// one-time context warning when ORCH_HEAD_CONTEXT_WARN is unset or invalid.
const headContextWarnDefault = 250000

// headContextThreshold returns the warning threshold, or 0 when disabled.
func headContextThreshold() int64 {
	raw := strings.TrimSpace(envOrch("HEAD_CONTEXT_WARN"))
	if raw == "" {
		return headContextWarnDefault
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return headContextWarnDefault
	}
	return n
}

// headContextWarning returns the one-line warning once per session and
// threshold when the session's last request crossed the threshold. Every
// failure stays silent so the prompt hook never blocks.
func headContextWarning(data []byte) string {
	if envOrch("ROLE") == "worker" {
		return ""
	}
	threshold := headContextThreshold()
	if threshold <= 0 {
		return ""
	}
	var in struct {
		Session string `json:"session_id"`
	}
	if json.Unmarshal(data, &in) != nil || !evidenceID.MatchString(in.Session) || strings.ContainsAny(in.Session, "/\\") {
		return ""
	}
	last, ok := headLastContext(in.Session)
	if !ok || last <= threshold {
		return ""
	}
	want := strconv.FormatInt(threshold, 10)
	dir, ok := headWarnDir()
	if !ok {
		return ""
	}
	path := filepath.Join(dir, in.Session)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return ""
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX) != nil {
		return ""
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); !ok || sys.Nlink > 1 || int(sys.Uid) != os.Getuid() {
		return ""
	}
	prior, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil || strings.TrimSpace(string(prior)) == want {
		return ""
	}
	tmp, err := os.CreateTemp(dir, ".tmp-"+in.Session+"-")
	if err != nil {
		return ""
	}
	_, werr := tmp.WriteString(want)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		os.Remove(tmp.Name())
		return ""
	}
	return fmt.Sprintf("Head context is %dk tokens (warn at %dk). Record state in the run files (final.md, decisions.md), then /compact or start a fresh session and run orch resume.", last/1000, threshold/1000)
}

// headLastContext reads the selected summary row's last_context under the
// shared lock.
func headLastContext(session string) (int64, bool) {
	f, err := os.OpenFile(headSessionPath(), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_SH) != nil {
		return 0, false
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	rows, _, err := readHeadSessions(f)
	if err != nil {
		return 0, false
	}
	h, ok := rows[session]
	if !ok || h.LastContext == nil {
		return 0, false
	}
	return *h.LastContext, true
}

// headWarnDir returns the marker directory only when it and its parent are real
// directories owned by the current user, never symlinks.
func headWarnDir() (string, bool) {
	cache := filepath.Join(orchHome(), "cache")
	st, err := os.Lstat(cache)
	if os.IsNotExist(err) {
		if err := os.Mkdir(cache, 0700); err != nil && !os.IsExist(err) {
			return "", false
		}
		st, err = os.Lstat(cache)
	}
	if err != nil || !st.IsDir() {
		return "", false
	}
	dir := filepath.Join(cache, "context-warn")
	if os.MkdirAll(dir, 0700) != nil {
		return "", false
	}
	for _, d := range []string{cache, dir} {
		st, err := os.Lstat(d)
		if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
		if sys, ok := st.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != os.Getuid() {
			return "", false
		}
	}
	return dir, true
}
