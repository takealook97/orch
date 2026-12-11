package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHeadContextWarning(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	t.Setenv("ORCH_ROLE", "")
	t.Setenv("ORCH_HEAD_CONTEXT_WARN", "")
	now := time.Now().UTC()
	big, small := int64(260000), int64(1000)
	writeHeadRows(t,
		HeadSession{Version: 1, Session: "s-big", FirstTS: now, LastTS: now, LastContext: &big},
		HeadSession{Version: 1, Session: "s-small", FirstTS: now, LastTS: now, LastContext: &small})
	payload := []byte(`{"session_id":"s-big","prompt":"hi"}`)
	want := "Head context is 260k tokens (warn at 250k). Record state in the run files (final.md, decisions.md), then /compact or start a fresh session and run orch resume."
	if got := headContextWarning(payload); got != want {
		t.Fatalf("first: %q", got)
	}
	if got := headContextWarning(payload); got != "" {
		t.Fatalf("repeated: %q", got)
	}
	t.Setenv("ORCH_HEAD_CONTEXT_WARN", "200000")
	if got := headContextWarning(payload); !strings.Contains(got, "warn at 200k") {
		t.Fatalf("new threshold: %q", got)
	}
	if got := headContextWarning([]byte(`{"session_id":"s-small"}`)); got != "" {
		t.Fatalf("below threshold: %q", got)
	}
	t.Setenv("ORCH_HEAD_CONTEXT_WARN", "1000")
	for name, tc := range map[string]struct{ env, role, payload string }{
		"disabled": {"0", "", `{"session_id":"s-small"}`},
		"worker":   {"1000", "worker", `{"session_id":"s-small"}`},
		"bad id":   {"1000", "", `{"session_id":"../s-small"}`},
		"slash":    {"1000", "", `{"session_id":"a/s-small"}`},
		"no row":   {"1000", "", `{"session_id":"missing"}`},
		"bad json": {"1000", "", `{`},
	} {
		t.Setenv("ORCH_HEAD_CONTEXT_WARN", tc.env)
		t.Setenv("ORCH_ROLE", tc.role)
		if got := headContextWarning([]byte(tc.payload)); got != "" {
			t.Fatalf("%s: %q", name, got)
		}
	}
	t.Setenv("ORCH_ROLE", "")
	t.Setenv("ORCH_HEAD_CONTEXT_WARN", "1000")
	if got := headContextWarning([]byte(`{"session_id":"s-small"}`)); got != "" {
		t.Fatalf("equal to threshold must not warn: %q", got)
	}
	t.Setenv("ORCH_HEAD_CONTEXT_WARN", "999")
	if got := headContextWarning([]byte(`{"session_id":"s-small"}`)); !strings.Contains(got, "1k tokens (warn at 0k)") {
		t.Fatalf("small after cases: %q", got)
	}
}

func warnTestSetup(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("ORCH_HOME", home)
	t.Setenv("ORCH_ROLE", "")
	t.Setenv("ORCH_HEAD_CONTEXT_WARN", "")
	now := time.Now().UTC()
	big := int64(260000)
	writeHeadRows(t, HeadSession{Version: 1, Session: "s-big", FirstTS: now, LastTS: now, LastContext: &big})
	return home
}

func TestHeadContextWarningSymlinkDir(t *testing.T) {
	home := warnTestSetup(t)
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "cache"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, "cache", "context-warn")); err != nil {
		t.Fatal(err)
	}
	if got := headContextWarning([]byte(`{"session_id":"s-big"}`)); got != "" {
		t.Fatalf("symlinked dir: %q", got)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("wrote outside: %v", entries)
	}
}

func TestHeadContextWarningHardLinkedMarker(t *testing.T) {
	home := warnTestSetup(t)
	dir := filepath.Join(home, "cache", "context-warn")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(other, []byte("precious"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(other, filepath.Join(dir, "s-big")); err != nil {
		t.Fatal(err)
	}
	if got := headContextWarning([]byte(`{"session_id":"s-big"}`)); got != "" {
		t.Fatalf("hard link: %q", got)
	}
	if b, _ := os.ReadFile(other); string(b) != "precious" {
		t.Fatalf("other link changed: %q", b)
	}
}

func TestHeadContextWarningSymlinkCache(t *testing.T) {
	home := warnTestSetup(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, "cache")); err != nil {
		t.Fatal(err)
	}
	if got := headContextWarning([]byte(`{"session_id":"s-big"}`)); got != "" {
		t.Fatalf("symlinked cache: %q", got)
	}
	if _, err := os.Lstat(filepath.Join(outside, "context-warn")); !os.IsNotExist(err) {
		t.Fatalf("expected no directory in symlink target, stat error: %v", err)
	}
}
