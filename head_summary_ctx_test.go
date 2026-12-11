package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func headResult(id string, content any) map[string]any {
	return map[string]any{"type": "tool_result", "tool_use_id": id, "content": content}
}

func TestCollectHeadSessionContextSources(t *testing.T) {
	read, inspect, orchDo, edit := headTool("Read", ""), headTool("Bash", "rg x ."), headTool("Bash", "orch do --text y"), headTool("Edit", "")
	data := headFixture("a", "model-a", "tool_use", "2026-11-10T01:00:00Z", read, inspect) +
		headUser("r1", []any{headResult(read["id"].(string), "héllo"), headResult(inspect["id"].(string), []any{
			map[string]any{"type": "text", "text": "abc"}, map[string]any{"type": "image", "source": "zzzz"}, map[string]any{"type": "text", "text": "de"}})}) +
		usageJSON(map[string]any{"type": "assistant", "sessionId": "session-1", "timestamp": "2026-11-10T02:00:00Z", "message": map[string]any{
			"id": "b", "model": "model-a", "stop_reason": "tool_use", "content": []any{orchDo, edit},
			"usage": map[string]any{"input_tokens": 1, "cache_read_input_tokens": 2, "cache_creation_input_tokens": 3, "output_tokens": 4}}}) +
		headUser("r2", []any{headResult(orchDo["id"].(string), "1234567"), headResult(edit["id"].(string), "ok"), headResult("unknown", "zz"+usageSecret)})
	h, err := collectHeadSession("session-1", strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"read": 5, "inspect": 5, "orch": 7, "other": 2 + 2 + int64(len([]rune(usageSecret)))}
	got := map[string]*int64{"read": h.ResultCharsRead, "inspect": h.ResultCharsInspect, "orch": h.ResultCharsOrch, "other": h.ResultCharsOther}
	for k, v := range want {
		if got[k] == nil || *got[k] != v {
			t.Fatalf("%s: got %v want %d", k, got[k], v)
		}
	}
	if h.LastContext == nil || *h.LastContext != 6 || h.MaxContext == nil || *h.MaxContext != 60 {
		t.Fatalf("last/max context: %+v", h)
	}
	b, _ := json.Marshal(h)
	for _, text := range []string{usageSecret, "héllo", "1234567"} {
		if bytes.Contains(b, []byte(text)) {
			t.Fatalf("persisted content: %s", text)
		}
	}
}

func TestCollectHeadSessionNoToolsLeavesCountersUnknown(t *testing.T) {
	h, err := collectHeadSession("session-1", strings.NewReader(headFixture("a", "model-a", "end_turn", "2026-11-10T01:00:00Z")))
	if err != nil {
		t.Fatal(err)
	}
	if h.ResultCharsRead != nil || h.ResultCharsOther != nil || h.LastContext == nil {
		t.Fatalf("unexpected: %+v", h)
	}
	h, err = collectHeadSession("session-1", strings.NewReader(headFixture("a", "model-a", "tool_use", "2026-11-10T01:00:00Z", headTool("Read", ""))))
	if err != nil || h.ResultCharsRead == nil || *h.ResultCharsRead != 0 {
		t.Fatalf("tool use without result should be 0: %+v %v", h, err)
	}
}

func TestHeadSessionOldRowAndNegative(t *testing.T) {
	var h HeadSession
	old := `{"version":1,"session":"s1","model":"m","first_ts":"2026-11-10T01:00:00Z","last_ts":"2026-11-10T01:00:00Z","requests":1,"max_context":5,"input_sum":5,"output_sum":1}`
	if err := json.Unmarshal([]byte(old), &h); err != nil || h.validate() != nil || h.LastContext != nil {
		t.Fatalf("old row: %v %+v", err, h)
	}
	neg := int64(-1)
	h.ResultCharsOrch = &neg
	if h.validate() == nil {
		t.Fatal("negative result chars accepted")
	}
}

func writeHeadRows(t *testing.T, rows ...HeadSession) {
	t.Helper()
	p := headSessionPath()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for _, r := range rows {
		json.NewEncoder(&buf).Encode(r)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestHeadStatsSeparatesNonOrch(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	now := time.Now().UTC()
	n := func(v int64) *int64 { return &v }
	writeHeadRows(t,
		HeadSession{Version: 1, Session: "orch", FirstTS: now, LastTS: now, Requests: 4, Delegations: 1, LastContext: n(100), ResultCharsRead: n(30), ResultCharsInspect: n(10), ResultCharsOrch: n(50), ResultCharsOther: n(10)},
		HeadSession{Version: 1, Session: "plain", FirstTS: now, LastTS: now, Requests: 9, Reads: 3, LastContext: n(900), ResultCharsRead: n(999)})
	s, err := collectHeadStats(now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if s.Sessions != 1 || s.NonOrchSessions != 1 || s.Requests != 4 || s.ResultChars["read"] != 30 || s.MedianLastContext == nil || *s.MedianLastContext != 100 {
		t.Fatalf("unexpected stats: %+v", s)
	}
	if got := headContextShare(s.ResultChars); got != "context share: read=30.0% inspect=10.0% orch=50.0% other=10.0%" {
		t.Fatalf("share: %s", got)
	}
	if got := headContextShare(nil); got != "context share: read=- inspect=- orch=- other=-" {
		t.Fatalf("empty share: %s", got)
	}
}

func TestCollectHeadSessionLastContextUnknownWhenFinalHasNoInput(t *testing.T) {
	outputOnly := usageJSON(map[string]any{"type": "assistant", "sessionId": "session-1", "timestamp": "2026-11-10T02:00:00Z", "message": map[string]any{
		"id": "b", "model": "model-a", "stop_reason": "end_turn", "content": []any{},
		"usage": map[string]any{"output_tokens": 4}}})
	data := headFixture("a", "model-a", "end_turn", "2026-11-10T01:00:00Z") + outputOnly
	h, err := collectHeadSession("session-1", strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if h.LastContext != nil {
		t.Fatalf("last_context should be unknown: %d", *h.LastContext)
	}
	if h.MaxContext == nil {
		t.Fatal("max_context should still come from the earlier request")
	}
}

func TestCollectHeadSessionMetaToolResultsCounted(t *testing.T) {
	read := headTool("Read", "")
	meta := usageJSON(map[string]any{"type": "user", "uuid": "m1", "isMeta": true, "sessionId": "session-1", "timestamp": "2026-11-10T01:30:00Z",
		"message": map[string]any{"content": []any{headResult(read["id"].(string), "abc"), map[string]any{"type": "text", "text": "hello"}}}})
	data := headFixture("a", "model-a", "tool_use", "2026-11-10T01:00:00Z", read) + meta
	h, err := collectHeadSession("session-1", strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if h.ResultCharsRead == nil || *h.ResultCharsRead != 3 {
		t.Fatalf("meta tool result not counted: %+v", h.ResultCharsRead)
	}
	if h.HumanTurns != 0 {
		t.Fatalf("meta row counted as human: %d", h.HumanTurns)
	}
}
