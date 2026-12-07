package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func isolateAutoAccount(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CR_HOME", filepath.Join(home, "cr"))
	t.Setenv("ORCH_ACCOUNT_CMD", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CR_CODEX_NO_DAEMON", "")
	return home
}

func TestAccountAutoUsesHookCommand(t *testing.T) {
	isolateAutoAccount(t)
	t.Setenv("ORCH_ACCOUNT_CMD", "printf 'LABEL=acct-a\\nCODEX_HOME=/tmp/a\\n' #")
	acc, note := autoAccount("codex", nil)
	if acc.Label != "acct-a" || note != "" || !envHas(acc.Env, "CODEX_HOME=/tmp/a") {
		t.Fatalf("acc=%+v note=%q", acc, note)
	}
	if got, err := pickAccount("auto", "claude", nil); err != nil || got.Label != "acct-a" {
		t.Fatalf("pickAccount auto = %+v, %v", got, err)
	}
}

func TestAccountAutoBundledAdapterWithRegistry(t *testing.T) {
	home := isolateAutoAccount(t)
	cr := filepath.Join(home, "cr")
	if err := os.MkdirAll(cr, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cr, "registry.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".codex", "skills", "orch", "scripts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "orch-account-cr"), []byte("#!/bin/sh\necho LABEL=bundled-$1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	acc, note := autoAccount("codex", nil)
	if acc.Label != "bundled-codex" || note != "" {
		t.Fatalf("acc=%+v note=%q", acc, note)
	}
}

func TestAccountAutoWithoutAdapterFallsBackToSame(t *testing.T) {
	isolateAutoAccount(t)
	acc, note := autoAccount("codex", nil)
	if acc.Label != "default" || !strings.Contains(note, "same fallback") {
		t.Fatalf("acc=%+v note=%q", acc, note)
	}
}

func TestAccountAutoAdapterErrorFallsBackToSame(t *testing.T) {
	isolateAutoAccount(t)
	t.Setenv("ORCH_ACCOUNT_CMD", "exit 1 #")
	acc, note := autoAccount("claude", nil)
	if acc.Label != "default" || !strings.Contains(note, "same fallback") {
		t.Fatalf("acc=%+v note=%q", acc, note)
	}
	if got, err := pickAccount("auto", "claude", nil); err != nil || got.Label != "default" {
		t.Fatalf("pickAccount auto = %+v, %v", got, err)
	}
}

func TestAccountAutoOtherKindUsesSame(t *testing.T) {
	isolateAutoAccount(t)
	t.Setenv("ORCH_ACCOUNT_CMD", "echo LABEL=hooked #")
	acc, note := autoAccount("agy", nil)
	if acc.Label != "default" || note != "" {
		t.Fatalf("acc=%+v note=%q", acc, note)
	}
}

func TestAccountAuthFailureMarkers(t *testing.T) {
	for _, raw := range []string{
		"error: 401 Unauthorized",
		`{"code":"token_revoked"}`,
		"Your refresh token was revoked. Please log out and sign in again.",
		"Invalid API key · Please run /login",
		"OAuth token has expired",
	} {
		if !authFailure(raw) {
			t.Errorf("authFailure(%q) = false", raw)
		}
	}
	for _, raw := range []string{"", "429 Too Many Requests", "usage limit reached", "all good"} {
		if authFailure(raw) {
			t.Errorf("authFailure(%q) = true", raw)
		}
	}
}

func TestAccountTaskFlagDefaultsToAuto(t *testing.T) {
	src, err := os.ReadFile("task.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(src, []byte(`fs.String("account", "auto", "auto|same|hook")`)) {
		t.Fatal("one-off task account default is not auto")
	}
}

func TestAccountAuthFailureLines(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{`{"type":"item.completed","item":{"type":"agent_message","text":"saw 401 Unauthorized"}}`, false},
		{`{"type":"error","message":"stream error: Your refresh token was revoked"}`, true},
		{`{"type":"error","status":401,"message":"Unauthorized"}`, true},
		{`{"type":"item.completed","item":{"type":"agent_message","text":"token_revoked"}}`, false},
		{"2026-12-07 ERROR 401 Unauthorized", true},
		{`{"type":"result","subtype":"success","is_error":false,"result":"401 Unauthorized"}`, false},
	}
	for _, c := range cases {
		if got := authFailureLines([]byte(c.raw)); got != c.want {
			t.Errorf("authFailureLines(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
}

func TestAccountShouldRotate(t *testing.T) {
	bad := []byte(`{"type":"error","status":401,"message":"Unauthorized"}`)
	answer := []byte(`{"type":"assistant","message":"401 Unauthorized"}` + "\n" + "401 Unauthorized")
	if shouldRotateAccount(execResult{Code: 0}, answer, "auto", "a", 0, time.Minute) {
		t.Error("rotated after a successful exit")
	}
	if !shouldRotateAccount(execResult{Code: 1}, bad, "auto", "a", 0, time.Minute) {
		t.Error("did not rotate on auth error")
	}
	if shouldRotateAccount(execResult{Code: 1, Timed: true}, bad, "auto", "a", 0, time.Minute) {
		t.Error("rotated after timeout")
	}
	if shouldRotateAccount(execResult{Code: 1}, bad, "hook", "a", time.Minute, time.Minute) {
		t.Error("rotated with no budget left")
	}
	if shouldRotateAccount(execResult{Code: 1}, bad, "auto", "default", 0, time.Minute) {
		t.Error("rotated the default account")
	}
}
