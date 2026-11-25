package main

import (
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
