package main

import (
	"strings"
	"testing"
)

func assertWorkerArtifactPermissions(t *testing.T, body string) {
	t.Helper()
	if err := validateContract(body); err != nil {
		t.Fatal(err)
	}
	_, permissions, ok := strings.Cut(body, "## Permissions\n")
	if !ok {
		t.Fatal("missing permissions")
	}
	permissions, _, _ = strings.Cut(permissions, "\n## ")

	for _, clause := range []string{
		"remove known disposable artifacts you created in the checkout and in your task-specific temp directory",
		"Preserve foreign or shared paths and anything whose ownership is unknown",
		"Never use git clean or rm -rf",
		"Report generated artifacts you leave behind",
	} {
		if !strings.Contains(permissions, clause) {
			t.Errorf("permissions omit artifact cleanup guidance %q", clause)
		}
	}
	if strings.Contains(permissions, "Leave temporary directories in place") {
		t.Error("permissions still require keeping all temporary directories")
	}
}

func TestContractNoTempCleanupRoles(t *testing.T) {
	for _, role := range roles {
		t.Run(role, func(t *testing.T) {
			r, _ := reviewFixture(t)
			assertWorkerArtifactPermissions(t, contractTemplate(r, "worker", role, "codex-high-l"))
		})
	}
}

func TestContractNoTempCleanupReviews(t *testing.T) {
	for _, role := range []string{"verify-critical", "verify-neutral", "verify-adversarial"} {
		t.Run(role, func(t *testing.T) {
			r, _ := reviewFixture(t)
			body, err := reviewContract(r, "reviewer", role, "codex-high-l", reviewContractOptions{Reviews: "author", Diff: "HEAD~1..HEAD", Focus: "edge cases"})
			if err != nil {
				t.Fatal(err)
			}
			assertWorkerArtifactPermissions(t, body)
		})
	}
}
