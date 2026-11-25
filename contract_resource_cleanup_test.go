package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func assertResourceCleanupPrompt(t *testing.T, prompt string) {
	t.Helper()
	for _, clause := range []string{
		workerArtifactGuidance + "\n",
		workerResourceCleanupPolicy,
		workerCleanupReport,
		"Read-only roles gain no resource creation, cleanup, or write permissions.",
		"only if existing task permissions already authorize temporary resource creation and cleanup",
		"fresh, unique run/task-scoped container names, image tags, Compose projects, builders, and cache paths",
		"Never overwrite, reuse, or adopt preexisting user/shared identifiers",
		"Immediately after each creation, before the next action",
		"exact resource ID or path, runtime endpoint/context, and run/task ownership",
		"an authorized evidence manifest or, if manifest writes are prohibited, in existing captured command/output logs",
		"auto-remove for disposable test containers only where supported and only after inspecting the exact immutable image ID and effective runtime mount configuration",
		"proving that auto-remove will delete no volumes, including implicit anonymous volumes created by image VOLUME declarations",
		"Launch auto-remove containers using that exact inspected image ID.",
		"A mutable tag or a newly pulled different image invalidates the proof.",
		"If you cannot prove that auto-remove will delete no volumes or cannot launch using the inspected ID, leave auto-remove disabled and use manual exact-ID container removal with no volume-deletion options.",
		"Immediately before every deletion or stop, recheck the actual runtime endpoint/context and target ownership against creation evidence.",
		"Use explicit recorded builder identifiers and cache paths. Never select the current or default builder implicitly.",
		"success, failure, partial completion, or cancellation",
		"must personally ensure every container you started on the local engine or local VM is gracefully stopped and removed by exact ID, without force or volume deletion.",
		"includes containers started indirectly by tests, Compose, and dedicated builders",
		"Use exact-ID stop and removal yourself unless an eligible auto-remove has already removed the container after graceful stop.",
		"Verify absence even when auto-remove is enabled.",
		"applies even if a container was requested as a deliverable",
		"grants no cleanup rights on remote engines",
		"Verify actual absence of every such ID with a successful query that includes stopped containers on the same local engine or VM and endpoint/context.",
		"Runtime errors or an unreachable runtime leave absence unverified.",
		"If any worker-started local container remains or its absence is unverified, report blocked or partial and withhold success.",
		"Report Local containers as one of none, removed-verified, blocked, or unverified.",
		"include the exact IDs, endpoint/context, and reason",
		"Before each build, record the existing image IDs on the target runtime endpoint/context in the same evidence.",
		"Remove a verified task-built image by exact ID only if the pre-build record and build evidence prove that this task newly introduced that ID, no running or stopped container references it, it has no shared or other tags, and it is not a requested deliverable.",
		"Preserve preexisting, deduplicated, or unknown image IDs and retain tags whose removal could delete one of those images.",
		"Tag removal may also delete the underlying image.",
		"Preserve preexisting or shared services, resources of unknown ownership, and requested deliverable files and images.",
		"owned dedicated builders and caches",
		"durable volumes, and bind data",
		"Never delete volumes, run global Docker or Podman container/image/builder/system prune, or use force-deletion flags.",
		"Timeouts may send immediate SIGKILL.",
		"External runtime containers can survive CLI exit.",
		"Timeout or forced termination can prevent cleanup and reporting.",
		"Treat such execution as failed or interrupted and unevidenced cleanup as unverified.",
		"Never claim successful completion for such execution.",
		"removed, retained, failed, and unverified",
		"Never claim none or successful removal without evidence.",
	} {
		if !strings.Contains(prompt, clause) {
			t.Errorf("prompt missing %q", clause)
		}
	}
}

func TestContractResourceCleanup(t *testing.T) {
	check := func(t *testing.T, body string) {
		t.Helper()
		assertResourceCleanupPrompt(t, body)
		_, report, found := strings.Cut(body, "## Result report\n")
		if !found || !strings.Contains(report, "## Artifact cleanup\n- "+workerCleanupReport+"\n- "+workerLocalContainerReport) {
			t.Error("result template is missing the artifact cleanup section")
		}
		if !strings.Contains(report, "Do not write status: done in that case.") {
			t.Error("result instructions must withhold done when local container cleanup is blocked or unverified")
		}
		if !strings.Contains(report, "- status: done | blocked | partial") {
			t.Error("result template is missing the status line")
		}
	}
	r, _ := reviewFixture(t)
	for _, role := range roles {
		t.Run("normal/"+role, func(t *testing.T) {
			check(t, contractTemplate(r, "worker", role, "codex-high-l"))
		})
	}
	for _, role := range []string{"verify-critical", "verify-neutral", "verify-adversarial"} {
		t.Run("review/"+role, func(t *testing.T) {
			body, err := reviewContract(r, role, role, "codex-high-l", reviewContractOptions{
				Reviews: "author", Diff: "HEAD~1..HEAD", Focus: "edge cases",
			})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(body, "Run verification within existing permissions and only in a temporary copy") {
				t.Error("review verification must remain within existing permissions")
			}
			check(t, body)
		})
	}
}

func TestTaskPromptResourceCleanup(t *testing.T) {
	orchHome := filepath.Join(t.TempDir(), "custom orch home")
	t.Setenv("ORCH_HOME", orchHome)
	for _, kind := range []string{"ask", "do"} {
		t.Run(kind, func(t *testing.T) {
			prompt := taskPrompt(&Task{Kind: kind, Run: "run-1", ID: "task-1", Own: []string{"owned.go"}}, "Check cleanup.")
			assertResourceCleanupPrompt(t, prompt)
			for _, clause := range []string{
				"Run identity: run-1. Task identity: task-1.",
				"Run evidence directory (reference only, grants no write permission): " +
					filepath.Join(orchHome, "runs", "run-1", "evidence") + ".\n",
				"Include a compact Artifact cleanup: line in the final message. " + workerCleanupReport + " Include this outcome on the same line. " + workerLocalContainerReport + "\n",
			} {
				if !strings.Contains(prompt, clause) {
					t.Errorf("prompt missing %q", clause)
				}
			}
			switch kind {
			case "ask":
				if !strings.Contains(prompt, "This is a read-only task.") || strings.Contains(prompt, "SUMMARY:") {
					t.Error("ask should remain read-only without the do output constraints")
				}
			case "do":
				if !strings.Contains(prompt, "first line is SUMMARY: <one line>, followed by at most 10 lines. Count the Artifact cleanup line toward those 10 lines. If blocked or partial, state that in the SUMMARY line.") {
					t.Error("do must include cleanup reporting within its existing output constraints")
				}
			}
		})
	}
}
