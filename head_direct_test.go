package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func directLines(n int) string {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = "x"
	}
	return strings.Join(lines, "\n") + "\n"
}

func directHook(tool, cwd string, input any) hookInput {
	raw, _ := json.Marshal(input)
	return hookInput{ToolName: tool, ToolInput: raw, Cwd: cwd}
}

func TestHeadDirectEditSwitch(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	t.Setenv("ORCH_RUN", "")
	t.Setenv("ORCH_HEAD_GUARD", "1")
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	file := filepath.Join(repo, "a.go")
	if err := os.WriteFile(file, []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(repo, "link.go")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "b.go")
	if err := os.WriteFile(outside, []byte("package b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	edit := func(path string, oldN, newN int) hookInput {
		return directHook("Edit", repo, map[string]any{"file_path": path, "old_string": directLines(oldN), "new_string": directLines(newN)})
	}
	patch := func(body string) hookInput {
		return directHook("apply_patch", repo, map[string]any{"input": body})
	}
	update := "*** Begin Patch\n*** Update File: a.go\n@@\n-a\n-b\n+c\n+d\n+e\n*** End Patch\n"
	cases := []struct {
		name, env string
		in        hookInput
		allowed   bool
	}{
		{"unset denies", "", edit(file, 1, 2), false},
		{"zero is off", "0", edit(file, 1, 2), false},
		{"invalid is off", "abc", edit(file, 1, 2), false},
		{"20 lines allowed", "20", edit(file, 10, 10), true},
		{"relative path allowed", "20", edit("a.go", 1, 1), true},
		{"21 lines denied", "20", edit(file, 10, 11), false},
		{"multiedit within limit", "20", directHook("MultiEdit", repo, map[string]any{"file_path": file, "edits": []map[string]any{
			{"old_string": directLines(5), "new_string": directLines(5)}, {"old_string": directLines(5), "new_string": directLines(5)}}}), true},
		{"multiedit over limit", "20", directHook("MultiEdit", repo, map[string]any{"file_path": file, "edits": []map[string]any{
			{"old_string": directLines(10), "new_string": directLines(5)}, {"old_string": directLines(5), "new_string": directLines(5)}}}), false},
		{"replace_all denied", "20", directHook("Edit", repo, map[string]any{"file_path": file, "old_string": "a", "new_string": "b", "replace_all": true}), false},
		{"missing file denied", "20", edit(filepath.Join(repo, "none.go"), 1, 1), false},
		{"symlink denied", "20", edit(link, 1, 1), false},
		{"outside work tree denied", "20", edit(outside, 1, 1), false},
		{"write denied", "20", directHook("Write", repo, map[string]any{"file_path": file, "content": "x\n"}), false},
		{"notebook denied", "20", directHook("NotebookEdit", repo, map[string]any{"notebook_path": file, "new_source": "x"}), false},
		{"bash sed denied", "20", directHook("Bash", repo, map[string]any{"command": "sed -i '' s/a/b/ a.go"}), false},
		{"codex update allowed", "20", patch(update), true},
		{"codex update over limit", "4", patch(update), false},
		{"codex add denied", "20", patch("*** Begin Patch\n*** Add File: c.go\n+x\n*** End Patch\n"), false},
		{"codex two updates denied", "20", patch("*** Begin Patch\n*** Update File: a.go\n+x\n*** Update File: a.go\n-y\n*** End Patch\n"), false},
		{"codex move denied", "20", patch("*** Begin Patch\n*** Update File: a.go\n*** Move to: z.go\n+x\n*** End Patch\n"), false},
	}
	const reason = "Head execution is delegated, including tiny edits, builds, tests and Git. Use orch do for writes, orch ask for research, or orch test for commands; Head may inspect and write run contracts/acceptance/decisions."
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ORCH_HEAD_DIRECT_MAX_LINES", tc.env)
			got := headExecutionReason(tc.in)
			if tc.allowed && got != "" {
				t.Fatalf("want allowed, got %q", got)
			}
			if !tc.allowed && !strings.HasPrefix(got, reason) {
				t.Fatalf("want delegation reason, got %q", got)
			}
		})
	}
}

func TestLineCount(t *testing.T) {
	for s, want := range map[string]int{"": 0, "a": 1, "a\n": 1, "a\nb": 2, "a\nb\n": 2, "\n": 1} {
		if got := lineCount(s); got != want {
			t.Errorf("lineCount(%q)=%d want %d", s, got, want)
		}
	}
}
