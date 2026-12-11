package main

import (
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
	if got := headContextWarning([]byte(`{"session_id":"s-small"}`)); !strings.Contains(got, "1k tokens (warn at 1k)") {
		t.Fatalf("small after cases: %q", got)
	}
}
