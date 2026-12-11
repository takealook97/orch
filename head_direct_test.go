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

func TestHeadGuardOutsideHerdr(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	t.Setenv("HERDR_ENV", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("ORCH_MUX", "")
	t.Setenv("ORCH_RUN", "")

	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	file := filepath.Join(repo, "a.go")
	if err := os.WriteFile(file, []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "add", "a.go").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v %s", err, out)
	}
	edit := directHook("Edit", repo, map[string]string{
		"file_path": file, "old_string": "package a", "new_string": "package b",
	})
	for _, tc := range []struct {
		name, guard, maxLines, role string
		denied                      bool
	}{
		{"unset allows", "", "", "", false},
		{"one denies", "1", "", "", true},
		{"direct edit allowed", "1", "20", "", false},
		{"zero allows", "0", "", "", false},
		{"worker edit allowed", "1", "", "worker", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ORCH_HEAD_GUARD", tc.guard)
			if tc.guard == "" {
				if err := os.Unsetenv("ORCH_HEAD_GUARD"); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("ORCH_HEAD_DIRECT_MAX_LINES", tc.maxLines)
			got := decide(edit, tc.role, inHerdr())
			if tc.denied {
				if !strings.HasPrefix(got, "Head execution is delegated") {
					t.Fatalf("want delegation reason, got %q", got)
				}
			} else if got != "" {
				t.Fatalf("want allowed, got %q", got)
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

func directDenied(t *testing.T, in hookInput) bool {
	t.Helper()
	return strings.HasPrefix(headExecutionReason(in), "Head execution is delegated")
}

func directSwitchOn(t *testing.T) {
	t.Helper()
	t.Setenv("ORCH_HOME", t.TempDir())
	t.Setenv("ORCH_RUN", "")
	t.Setenv("ORCH_HEAD_GUARD", "1")
	t.Setenv("ORCH_HEAD_DIRECT_MAX_LINES", "20")
}

func TestHeadDirectPathEscapeViaSymlinkParent(t *testing.T) {
	directSwitchOn(t)
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	outer := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outer, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(outer, "b.go"), filepath.Join(repo, "b.go")} {
		if err := os.WriteFile(f, []byte("package b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(outer, "deep"), filepath.Join(repo, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "pkg", "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "inner", "c.go"), []byte("package c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	edit := func(path string) hookInput {
		return directHook("Edit", repo, map[string]any{"file_path": path, "old_string": "a\n", "new_string": "b\n"})
	}
	if !directDenied(t, edit(repo+"/sub/../b.go")) {
		t.Error("absolute symlink-parent escape must be denied")
	}
	if !directDenied(t, edit("sub/../b.go")) {
		t.Error("relative symlink-parent escape must be denied")
	}
	if directDenied(t, edit("pkg/inner/c.go")) {
		t.Error("nested file inside the work tree must be allowed")
	}
}

func TestHeadDirectShellPatchForm(t *testing.T) {
	directSwitchOn(t)
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := "*** Begin Patch\n*** Update File: a.go\n@@\n-a\n+b\n*** End Patch\n"
	heredoc := "apply_patch <<'EOF'\n" + body + "EOF"
	cases := []struct {
		name, cmd string
	}{
		{"pure heredoc", heredoc},
		{"pure heredoc with trailing newline", heredoc + "\n"},
		{"followed by command", heredoc + "\nrm a.go"},
		{"semicolon on opener line", "apply_patch <<'EOF'; echo hi\n" + body + "EOF"},
		{"semicolon after terminator", heredoc + "\n; echo hi"},
		{"piped into apply_patch", "cat <<EOF | apply_patch\n" + body + "EOF"},
		{"prefixed command", "echo hi && " + heredoc},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := directHook("Bash", repo, map[string]any{"command": tc.cmd})
			if !directDenied(t, in) {
				t.Fatalf("shell patch must be denied: %q", tc.cmd)
			}
		})
	}
	t.Run("switch off denies", func(t *testing.T) {
		t.Setenv("ORCH_HEAD_DIRECT_MAX_LINES", "")
		if !directDenied(t, directHook("Bash", repo, map[string]any{"command": heredoc})) {
			t.Fatal("want denied when switch is off")
		}
	})
}

func TestHeadDirectGitMarker(t *testing.T) {
	directSwitchOn(t)
	edit := func(dir string) hookInput {
		return directHook("Edit", dir, map[string]any{"file_path": "a.go", "old_string": "a\n", "new_string": "b\n"})
	}
	newDir := func() string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	t.Run("empty .git file denied", func(t *testing.T) {
		dir := newDir()
		if err := os.WriteFile(filepath.Join(dir, ".git"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if !directDenied(t, edit(dir)) {
			t.Fatal("want denied")
		}
	})
	t.Run("empty .git directory denied", func(t *testing.T) {
		dir := newDir()
		if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if !directDenied(t, edit(dir)) {
			t.Fatal("want denied")
		}
	})
	t.Run("HEAD directory denied", func(t *testing.T) {
		dir := newDir()
		if err := os.MkdirAll(filepath.Join(dir, ".git", "HEAD"), 0o755); err != nil {
			t.Fatal(err)
		}
		if !directDenied(t, edit(dir)) {
			t.Fatal("want denied")
		}
	})
	t.Run("linked worktree .git file allowed", func(t *testing.T) {
		repo := t.TempDir()
		dir := filepath.Join(t.TempDir(), "linked")
		for _, args := range [][]string{
			{"init", "-q"},
			{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "initial", "--allow-empty"},
			{"worktree", "add", "-q", "--detach", dir},
		} {
			if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if directDenied(t, edit(dir)) {
			t.Fatal("want allowed")
		}
	})
	t.Run("empty gitdir denied", func(t *testing.T) {
		dir := newDir()
		gitdir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !directDenied(t, edit(dir)) {
			t.Fatal("want denied")
		}
	})
	t.Run("dangling gitdir denied", func(t *testing.T) {
		dir := newDir()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+filepath.Join(dir, "missing")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !directDenied(t, edit(dir)) {
			t.Fatal("want denied")
		}
	})
	t.Run("normal repo allowed", func(t *testing.T) {
		dir := newDir()
		if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
		if directDenied(t, edit(dir)) {
			t.Fatal("want allowed")
		}
	})
}
