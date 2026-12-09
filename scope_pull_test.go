package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// gitAt runs git with fixed author and committer dates so commit times do not depend on the clock.
func gitAt(t *testing.T, dir string, at time.Time, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	stamp := at.Format(time.RFC3339)
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+stamp, "GIT_AUTHOR_DATE="+stamp, "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func commitFileAt(t *testing.T, dir, name, body string, at time.Time) string {
	t.Helper()
	putFile(t, dir, name, body)
	gitAt(t, dir, at, "add", "--", name)
	gitAt(t, dir, at, "commit", "-qm", "change "+name)
	return gitAt(t, dir, at, "rev-parse", "HEAD")
}

// pulledRepos builds an upstream with commits A then B (B touches upstream.txt, made an hour
// before start) and a clone at A. It returns the clone, the upstream and A.
func pulledRepos(t *testing.T, start time.Time) (string, string, string) {
	t.Helper()
	up := filepath.Join(t.TempDir(), "up")
	a := scopeRepo(t, up)
	commitFileAt(t, up, "upstream.txt", "b\n", start.Add(-time.Hour))
	clone := filepath.Join(t.TempDir(), "clone")
	git(t, filepath.Dir(clone), "clone", "-q", up, clone)
	git(t, clone, "config", "user.name", "test")
	git(t, clone, "config", "user.email", "test@example.com")
	git(t, clone, "reset", "-q", "--hard", a)
	return clone, up, a
}

func TestScopeIgnoresCommitsPulledIn(t *testing.T) {
	start := time.Date(2026, 12, 9, 12, 0, 0, 500_000_000, time.UTC)
	owned := []string{"owned.txt"}
	t.Run("fast-forward", func(t *testing.T) {
		clone, _, a := pulledRepos(t, start)
		git(t, clone, "merge", "-q", "--ff-only", "origin/HEAD")
		putFile(t, clone, "owned.txt", "worker\n")
		changed, bad, err := completionChanges(clone, clone, a, start, nil, owned)
		if err != nil || len(bad) != 0 || slices.Contains(changed, "upstream.txt") || !slices.Equal(changed, []string{"owned.txt"}) {
			t.Fatalf("changed=%v bad=%v err=%v", changed, bad, err)
		}
	})
	t.Run("commit after start is a violation", func(t *testing.T) {
		clone, _, a := pulledRepos(t, start)
		git(t, clone, "merge", "-q", "--ff-only", "origin/HEAD")
		commitFileAt(t, clone, "outside.txt", "x\n", start.Add(time.Minute))
		_, bad, err := completionChanges(clone, clone, a, start, nil, owned)
		if err != nil || !slices.Equal(bad, []string{"outside.txt"}) {
			t.Fatalf("bad=%v err=%v", bad, err)
		}
	})
	t.Run("commit in the start second counts", func(t *testing.T) {
		clone, _, a := pulledRepos(t, start)
		commitFileAt(t, clone, "outside.txt", "x\n", start.Truncate(time.Second))
		_, bad, err := completionChanges(clone, clone, a, start, nil, owned)
		if err != nil || !slices.Equal(bad, []string{"outside.txt"}) {
			t.Fatalf("bad=%v err=%v", bad, err)
		}
	})
	t.Run("base not an ancestor keeps git diff", func(t *testing.T) {
		clone, _, a := pulledRepos(t, start)
		git(t, clone, "merge", "-q", "--ff-only", "origin/HEAD")
		b := git(t, clone, "rev-parse", "HEAD")
		git(t, clone, "reset", "-q", "--hard", a)
		// base B, HEAD A: B is not an ancestor; the diff lists upstream.txt.
		_, bad, err := completionChanges(clone, clone, strings.TrimSpace(b), start, nil, owned)
		if err != nil || !slices.Equal(bad, []string{"upstream.txt"}) {
			t.Fatalf("bad=%v err=%v", bad, err)
		}
	})
	t.Run("empty tree keeps git diff", func(t *testing.T) {
		clone, _, _ := pulledRepos(t, start)
		git(t, clone, "merge", "-q", "--ff-only", "origin/HEAD")
		_, bad, err := completionChanges(clone, clone, emptyTree, start, nil, owned)
		if err != nil || !slices.Equal(bad, []string{"upstream.txt"}) {
			t.Fatalf("bad=%v err=%v", bad, err)
		}
	})
	t.Run("unknown start keeps git diff", func(t *testing.T) {
		clone, _, a := pulledRepos(t, start)
		git(t, clone, "merge", "-q", "--ff-only", "origin/HEAD")
		_, bad, err := completionChanges(clone, clone, a, time.Time{}, nil, owned)
		if err != nil || !slices.Equal(bad, []string{"upstream.txt"}) {
			t.Fatalf("bad=%v err=%v", bad, err)
		}
	})
	t.Run("uncommitted unowned change after a pull", func(t *testing.T) {
		clone, _, a := pulledRepos(t, start)
		git(t, clone, "merge", "-q", "--ff-only", "origin/HEAD")
		putFile(t, clone, "upstream.txt", "worker edit\n")
		_, bad, err := completionChanges(clone, clone, a, start, nil, owned)
		if err != nil || !slices.Equal(bad, []string{"upstream.txt"}) {
			t.Fatalf("bad=%v err=%v", bad, err)
		}
	})
	// A non-fast-forward pull makes a merge commit after the start. The rule: upstream
	// commits keep their own (earlier) committer time and are left out; the merge commit
	// counts only for files that differ from every parent, so a file that merged cleanly
	// from upstream is not the worker's, while a conflict resolution the worker wrote is.
	t.Run("merge commit after start", func(t *testing.T) {
		clone, up, a := pulledRepos(t, start)
		commitFileAt(t, up, "shared.txt", "upstream\n", start.Add(-30*time.Minute))
		gitAt(t, clone, start, "fetch", "-q", "origin")
		commitFileAt(t, clone, "owned.txt", "worker\n", start.Add(time.Minute))
		commitFileAt(t, clone, "shared.txt", "worker\n", start.Add(2*time.Minute))
		cmd := exec.Command("git", "-C", clone, "merge", "-q", "--no-edit", "origin/HEAD")
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("expected a conflict: %s", out)
		}
		putFile(t, clone, "shared.txt", "resolved\n")
		gitAt(t, clone, start.Add(3*time.Minute), "add", "shared.txt")
		gitAt(t, clone, start.Add(3*time.Minute), "commit", "-q", "--no-edit")
		changed, bad, err := completionChanges(clone, clone, a, start, nil, owned)
		if err != nil || slices.Contains(changed, "upstream.txt") || !slices.Equal(bad, []string{"shared.txt"}) {
			t.Fatalf("changed=%v bad=%v err=%v", changed, bad, err)
		}
		// Without the worker's own shared.txt commit the clean merge brings nothing in.
		clone2, up2, a2 := pulledRepos(t, start)
		commitFileAt(t, up2, "shared.txt", "upstream\n", start.Add(-30*time.Minute))
		gitAt(t, clone2, start, "fetch", "-q", "origin")
		commitFileAt(t, clone2, "owned.txt", "worker\n", start.Add(time.Minute))
		gitAt(t, clone2, start.Add(2*time.Minute), "merge", "-q", "--no-edit", "origin/HEAD")
		changed, bad, err = completionChanges(clone2, clone2, a2, start, nil, owned)
		if err != nil || len(bad) != 0 || !slices.Equal(changed, []string{"owned.txt"}) {
			t.Fatalf("clean merge: changed=%v bad=%v err=%v", changed, bad, err)
		}
	})
}

// The reproduced case through orch do: the repository is fast-forwarded during the task.
func TestDoScopeIgnoresFastForwardPull(t *testing.T) {
	taskEnv(t)
	dir := taskRepo(t)
	up := filepath.Join(t.TempDir(), "up")
	git(t, filepath.Dir(up), "clone", "-q", dir, up)
	git(t, up, "config", "user.name", "test")
	git(t, up, "config", "user.email", "test@example.com")
	commitFileAt(t, up, "upstream.txt", "b\n", time.Now().Add(-time.Hour))
	git(t, dir, "remote", "add", "up", up)
	fakeCLI(t, "claude", "set -eu\ngit pull -q --ff-only up HEAD\nprintf 'worker\\n' > owned.txt\necho '{\"result\":\"SUMMARY: pulled\"}'\n")
	var out, stderr bytes.Buffer
	code := run([]string{"do", "--model", "claude-medium-m", "--no-worktree", "--own", "owned.txt", "--cwd", dir, "--json", "pull and edit"}, strings.NewReader(""), &out, &stderr)
	var task Task
	if err := json.Unmarshal(out.Bytes(), &task); err != nil {
		t.Fatalf("decode: %v; output=%s stderr=%s", err, out.String(), stderr.String())
	}
	if code != 0 || task.Status != "done" || len(task.ScopeViolations) != 0 || slices.Contains(task.Changed, "upstream.txt") {
		t.Fatalf("code=%d status=%s violations=%v changed=%v stderr=%s", code, task.Status, task.ScopeViolations, task.Changed, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "upstream.txt")); err != nil {
		t.Fatalf("pull did not happen: %v", err)
	}
}

// The prompt is sent after the worker started, so a commit made while the delivery was
// still being confirmed lies between Started and Prompted. The window opens at Started.
func TestPaneScopeCountsCommitBeforePromptStamp(t *testing.T) {
	start := time.Date(2026, 12, 9, 12, 0, 0, 500_000_000, time.UTC)
	contract := "- base commit: none\n- Owned files (glob): owned.txt\n"
	t.Run("commit before the prompt stamp is a violation", func(t *testing.T) {
		scopeEnv(t)
		dir := t.TempDir()
		a := scopeRepo(t, dir)
		commitFileAt(t, dir, "outside.txt", "worker\n", start.Add(2*time.Second))
		r := scopeRun(t)
		addScopeWorker(t, r.ID, &Worker{Name: "a", Role: "produce", Cwd: dir, Worktree: dir, Branch: "orch/a", WorktreeBase: dir, StartHead: a, Status: "closed", Started: start, Prompted: start.Add(10 * time.Second)}, contract)
		out, st, err := collectWorker(r.ID, "a")
		if err != nil || st != "failed" || !strings.Contains(out, "outside.txt") {
			t.Fatalf("st=%s err=%v out=%s", st, err, out)
		}
	})
	t.Run("commit pulled in before the start is not counted", func(t *testing.T) {
		scopeEnv(t)
		clone, _, a := pulledRepos(t, start)
		git(t, clone, "merge", "-q", "--ff-only", "origin/HEAD")
		r := scopeRun(t)
		addScopeWorker(t, r.ID, &Worker{Name: "a", Role: "produce", Cwd: clone, Worktree: clone, Branch: "orch/a", WorktreeBase: clone, StartHead: a, Status: "closed", Started: start, Prompted: start.Add(10 * time.Second)}, contract)
		out, st, err := collectWorker(r.ID, "a")
		if err != nil || st != "done" || strings.Contains(out, "upstream.txt") {
			t.Fatalf("st=%s err=%v out=%s", st, err, out)
		}
	})
	t.Run("unknown start keeps the git diff", func(t *testing.T) {
		scopeEnv(t)
		clone, _, a := pulledRepos(t, start)
		git(t, clone, "merge", "-q", "--ff-only", "origin/HEAD")
		r := scopeRun(t)
		addScopeWorker(t, r.ID, &Worker{Name: "a", Role: "produce", Cwd: clone, Worktree: clone, Branch: "orch/a", WorktreeBase: clone, StartHead: a, Status: "closed"}, contract)
		out, st, err := collectWorker(r.ID, "a")
		if err != nil || st != "failed" || !strings.Contains(out, "upstream.txt") {
			t.Fatalf("st=%s err=%v out=%s", st, err, out)
		}
	})
}
