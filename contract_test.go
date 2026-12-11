package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestContractTemplateTempStorageGuidance(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	body := contractTemplate(&Run{ID: "storage-guidance"}, "impl", roleProduce, "codex-high-m")
	for _, guidance := range []string{"toolchains, virtualenvs, package/module caches and build outputs", "temp dir ($TMPDIR) outside ~/.orch", "store only small logs/excerpts under evidence/"} {
		if !strings.Contains(body, guidance) {
			t.Errorf("contract template lacks %q", guidance)
		}
	}
}

func TestWorkerArtifactCleanupGuidance(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	for name, prompt := range map[string]string{
		"contract": contractTemplate(&Run{ID: "artifact-cleanup"}, "impl", roleProduce, "codex-high-m"),
		"one-off":  taskPrompt(&Task{Kind: "do"}, "Implement the change."),
	} {
		t.Run(name, func(t *testing.T) {
			for _, clause := range []string{
				"remove known disposable artifacts you created in the checkout and in your task-specific temp directory",
				"Preserve foreign or shared paths and anything whose ownership is unknown",
				"Never use git clean or rm -rf",
				"Report generated artifacts you leave behind",
			} {
				if !strings.Contains(prompt, clause) {
					t.Errorf("prompt lacks %q", clause)
				}
			}
			if strings.Contains(prompt, "Leave temporary directories in place") {
				t.Error("prompt also instructs workers to keep their disposable temporary directories")
			}
		})
	}
}

func TestContractNewValidatesSpawnRole(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	t.Setenv("ORCH_ROLE", "")
	cleanModelEnv(t)
	r, err := createRun("contract role validation", "light", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	args := []string{"contract", "new", "worker", "--run", r.ID, "--model", "codex-high-l", "--role"}
	if code := run(append(args, "explore"), strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Fatalf("exit = %d, stderr = %s", code, &stderr)
	}
	if want := "orch: " + validateWorkerRole("explore").Error() + "\n"; stderr.String() != want {
		t.Fatalf("stderr = %q, want %q", stderr.String(), want)
	}
	if _, err := os.Stat(r.contractPath("worker")); !os.IsNotExist(err) {
		t.Fatalf("invalid role wrote a contract: stat error = %v", err)
	}
	stderr.Reset()
	if code := run(append(args, "produce"), strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, &stderr)
	}
	if _, err := os.Stat(r.contractPath("worker")); err != nil {
		t.Fatal(err)
	}
}
