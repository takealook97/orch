package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const codexSession = "01a262de-6241-73b3-9f9d-953452cd43a3"

func codexFixture() string {
	lines := []string{
		`{"timestamp":"2026-12-11T10:00:00Z","type":"session_meta","payload":{"id":"` + codexSession + `"}}`,
		`{"timestamp":"2026-12-11T10:00:01Z","type":"turn_context","payload":{"model":"gpt-astra"}}`,
		`{"timestamp":"2026-12-11T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /x"}]}}`,
		`{"timestamp":"2026-12-11T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>x</environment_context>"}]}}`,
		`{"timestamp":"2026-12-11T10:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"fix the bug"}]}}`,
		`{"timestamp":"2026-12-11T10:00:03Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"c1","input":"text(await tools.exec_command({cmd: \"orch do --key x 'go'\"}))"}}`,
		`{"timestamp":"2026-12-11T10:00:04Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c1","output":[{"type":"input_text","text":"12345"}]}}`,
		`not json`,
		`{"timestamp":"2026-12-11T10:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":10},"last_token_usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":10}}}}`,
		`{"timestamp":"2026-12-11T10:00:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":10},"last_token_usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":10}}}}`,
		`{"timestamp":"2026-12-11T10:00:06Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"c2","input":"const r = await tools.exec_command({cmd: 'rg foo .'}); await tools.apply_patch(\"*** Begin Patch\")"}}`,
		`{"timestamp":"2026-12-11T10:00:07Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c2","output":"abc"}}`,
		`{"timestamp":"2026-12-11T10:00:07Z","type":"response_item","payload":{"type":"function_call","name":"shell","call_id":"c3","arguments":"{\"command\":[\"bash\",\"-lc\",\"orch wait r1\"]}"}}`,
		`{"timestamp":"2026-12-11T10:00:07Z","type":"response_item","payload":{"type":"function_call","name":"apply_patch","call_id":"c4","arguments":"{}"}}`,
		`{"timestamp":"2026-12-11T10:00:08Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":350,"cached_input_tokens":200,"output_tokens":30},"last_token_usage":{"input_tokens":250,"cached_input_tokens":120,"output_tokens":20}}}}`,
		`{"timestamp":"2026-12-11T10:00:09Z","type":"turn_context","payload":{"model":"gpt-terra"}}`,
		`{"timestamp":"2026-12-11T10:00:10Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":550,"cached_input_tokens":300,"output_tokens":35},"last_token_usage":{"input_tokens":200,"cached_input_tokens":100,"output_tokens":5}}}}`,
		`{"timestamp":"2026-12-11T10:00:11Z","type":"event_msg","payload":{"type":"token_count","info":null}}`,
	}
	return strings.Join(lines, "\n") + "\n"
}

func TestCollectCodexHeadSession(t *testing.T) {
	h, err := collectCodexHeadSession(codexSession, strings.NewReader(codexFixture()))
	if err != nil {
		t.Fatal(err)
	}
	n := func(p *int64) int64 {
		if p == nil {
			return -1
		}
		return *p
	}
	got := []any{h.Model, h.Requests, n(h.MaxContext), n(h.LastContext), n(h.InputSum), n(h.OutputSum), h.HumanTurns,
		h.Delegations, h.Waits, h.InspectBash, h.BashOther, h.Edits, h.Reads,
		n(h.ResultCharsOrch), n(h.ResultCharsInspect), n(h.ResultCharsRead), n(h.ResultCharsOther)}
	want := []any{"gpt-astra", 3, int64(250), int64(200), int64(550), int64(35), 1,
		1, 1, 1, 0, 2, 0,
		int64(5), int64(3), int64(0), int64(0)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if h.FirstTS.Format("15:04:05") != "10:00:00" || h.LastTS.Format("15:04:05") != "10:00:11" {
		t.Fatal(h.FirstTS, h.LastTS)
	}
	if err := h.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestCollectCodexHeadSessionUnknownAndBinding(t *testing.T) {
	meta := `{"timestamp":"2026-12-11T10:00:00Z","type":"session_meta","payload":{"id":"` + codexSession + `"}}` + "\n"
	h, err := collectCodexHeadSession(codexSession, strings.NewReader(meta))
	if err != nil || h.MaxContext != nil || h.InputSum != nil || h.ResultCharsOther != nil {
		t.Fatal(h, err)
	}
	if _, err := collectCodexHeadSession("other-session", strings.NewReader(meta)); err == nil {
		t.Fatal("binding mismatch accepted")
	}
	if _, err := collectCodexHeadSession(codexSession, strings.NewReader("")); err == nil {
		t.Fatal("missing binding accepted")
	}
}

func TestMeasureHeadCodexProvider(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	file := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(file, []byte(codexFixture()), 0600); err != nil {
		t.Fatal(err)
	}
	if err := collectProviderHeadSessionFile(codexSession, file, "codex"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(headSessionPath())
	if err != nil || !bytes.Contains(b, []byte(`"model":"gpt-astra"`)) {
		t.Fatal(string(b), err)
	}
	var stderr bytes.Buffer
	if measureHeadCommand([]string{"--provider", "gemini", "--session", codexSession, "--session-file", file}, &stderr) == 0 {
		t.Fatal("unknown provider accepted")
	}
}

func TestCodexStopHookSpawnsProvider(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	t.Setenv("ORCH_ROLE", "")
	t.Setenv("ORCH_AUTO_MEASURE", "")
	var got []string
	old := spawnHeadMeasure
	spawnHeadMeasure = func(_ string, args []string, _ *os.File) error { got = args; return nil }
	defer func() { spawnHeadMeasure = old }()
	in := `{"session_id":"` + codexSession + `","transcript_path":"/tmp/rollout.jsonl"}`
	runHook("codex-stop", strings.NewReader(in), new(bytes.Buffer), new(bytes.Buffer))
	want := []string{"__measure-head", "--session", codexSession, "--session-file", "/tmp/rollout.jsonl", "--provider", "codex"}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	got = nil
	t.Setenv("ORCH_ROLE", "worker")
	runHook("codex-stop", strings.NewReader(in), new(bytes.Buffer), new(bytes.Buffer))
	if got != nil {
		t.Fatal("worker spawned collector")
	}
}

func TestCodexStopInstallUninstall(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ORCH_HOME", filepath.Join(home(), ".orch"))
	repo := t.TempDir()
	if e := os.MkdirAll(filepath.Join(repo, "skill"), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(repo, "skill", "SKILL.md"), []byte("skill"), 0600); e != nil {
		t.Fatal(e)
	}
	foreign := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "python3 /x/offon_gate.py"}}}
	if e := os.MkdirAll(filepath.Dir(codexHooks()), 0700); e != nil {
		t.Fatal(e)
	}
	if e := writeJSONFile(codexHooks(), map[string]any{"hooks": map[string]any{"Stop": []any{foreign}}}); e != nil {
		t.Fatal(e)
	}
	var first []byte
	for i := 0; i < 2; i++ {
		if _, e := install(repo, false); e != nil {
			t.Fatal(e)
		}
		s, e := readJSONFile(codexHooks())
		if e != nil {
			t.Fatal(e)
		}
		groups := s["hooks"].(map[string]any)["Stop"].([]any)
		if len(groups) != 2 || !reflect.DeepEqual(groups[0], foreign) {
			t.Fatalf("%v", groups)
		}
		b, _ := os.ReadFile(codexHooks())
		if !bytes.Contains(b, []byte("hook codex-stop")) {
			t.Fatal("codex-stop not installed")
		}
		if i == 0 {
			first = b
		} else if !bytes.Equal(first, b) {
			t.Fatal("install not idempotent")
		}
	}
	if _, e := uninstall(repo, true); e != nil {
		t.Fatal(e)
	}
	s, e := readJSONFile(codexHooks())
	if e != nil {
		t.Fatal(e)
	}
	groups := s["hooks"].(map[string]any)["Stop"].([]any)
	if len(groups) != 1 || !reflect.DeepEqual(groups[0], foreign) {
		t.Fatal(groups)
	}
}

func TestCollectCodexHeadSessionLatestInputUnknown(t *testing.T) {
	rollout := `{"type":"session_meta","payload":{"id":"` + codexSession + `"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":300000,"output_tokens":1},"last_token_usage":{"input_tokens":300000,"output_tokens":1}}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"output_tokens":2},"last_token_usage":{"output_tokens":1}}}}
`
	h, err := collectCodexHeadSession(codexSession, strings.NewReader(rollout))
	if err != nil {
		t.Fatal(err)
	}
	if h.Requests != 2 || h.MaxContext == nil || *h.MaxContext != 300000 {
		t.Fatalf("unexpected request count or max context: %+v", h)
	}
	if h.LastContext != nil {
		t.Fatalf("last context = %d, want unknown", *h.LastContext)
	}
}

func TestCodexCellCategoriesComments(t *testing.T) {
	t.Run("comment only", func(t *testing.T) {
		categories, edits, reads := codexCellCategories(`// tools.exec_command({cmd: "orch do x"})
/* tools.apply_patch("patch")
   tools.view_image({path: "x"}) */
text("finished")`)
		if len(categories) != 0 || edits != 0 || reads != 0 {
			t.Fatalf("unexpected calls: %v, %d edits, %d reads", categories, edits, reads)
		}
	})
	t.Run("real calls with quotes and non-inline arguments", func(t *testing.T) {
		cell := `const sample = ` + "`// template /* text */`" + `;
const argument = '/* escaped \'quote */';
/* comment */ await tools.exec_command({/* command */ cmd: "rg 'https://example.invalid' ."});
await tools.apply_patch("patch"); await tools.view_image({path: "x"});
await tools.exec_command(args); // tools.apply_patch("comment")`
		categories, edits, reads := codexCellCategories(cell)
		if !reflect.DeepEqual(categories, []string{"inspect_bash"}) || edits != 1 || reads != 1 {
			t.Fatalf("got %v, %d edits, %d reads", categories, edits, reads)
		}
	})
}
