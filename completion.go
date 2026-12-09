package main

import (
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// promptHeadState distinguishes an unborn branch from other Git failures, even
// when the repository has commits on other refs.
func promptHeadState(root string) (string, bool) {
	cmd := exec.Command("git", "-C", root, "rev-parse", "--verify", "-q", "HEAD")
	out, err := cmd.Output()
	if err == nil {
		return strings.TrimSpace(string(out)), false
	}
	if e, ok := err.(*exec.ExitError); ok && e.ExitCode() == 1 {
		return "", exec.Command("git", "-C", root, "symbolic-ref", "-q", "HEAD").Run() == nil
	}
	return "", false
}

// completionChanges unions current working-tree changes, modified/discarded
// baseline dirt, and commits since the supplied start commit. Only working-tree
// changes are baseline-filtered: committing user dirt is still a worker change.
// Commits made only on other branches remain outside this HEAD-based check.
//
// When start is known and base is a commit that HEAD descends from, only commits whose
// committer time is not earlier than start (truncated to the second) count: commits
// created before the worker started, for example brought in by a fast-forward pull,
// were not written by it.
func completionChanges(cwd, root, base string, start time.Time, baseline map[string]string, owned []string) ([]string, []string, error) {
	changed, err := changedFiles(root, "")
	if err != nil {
		return nil, nil, err
	}
	changed = freshChanges(root, changed, baseline)
	seen := make(map[string]bool, len(changed))
	for _, f := range changed {
		seen[f] = true
	}
	add := func(f string) {
		if f != "" && !seen[f] {
			changed = append(changed, f)
			seen[f] = true
		}
	}
	// Discarded dirt can disappear from git diff entirely.
	for f, hash := range baseline {
		if fileHash(root, f) != hash {
			add(f)
		}
	}
	if (explicitBase(base) || base == emptyTree) && exec.Command("git", "-C", root, "rev-parse", "--verify", "--quiet", "HEAD").Run() == nil {
		committed, err := committedChanges(root, base, start)
		if err != nil {
			return nil, nil, err
		}
		for _, f := range committed {
			add(f)
		}
	}
	sort.Strings(changed)
	// Live orch worktrees leave the changed list before ownership matching, so an owned glob
	// such as ** can neither stage them as gitlinks nor count them.
	_, changed = splitOrchWorktrees(root, changed)
	return changed, repositoryScopeViolations(cwd, root, changed, owned), nil
}

// committedChanges lists files committed since base. With a known start and a base that
// HEAD descends from, it keeps only files of commits created at or after the start. A
// merge commit contributes only the files that differ from every parent (its conflict
// resolutions and edits made in the merge itself), not what came in through a parent.
func committedChanges(root, base string, start time.Time) ([]string, error) {
	if start.IsZero() || base == emptyTree || exec.Command("git", "-C", root, "merge-base", "--is-ancestor", base, "HEAD").Run() != nil {
		out, err := gitOutput(root, "-c", "core.quotepath=off", "diff", "--no-renames", "--name-only", base, "HEAD", "--")
		if err != nil {
			return nil, err
		}
		return strings.Split(out, "\n"), nil
	}
	out, err := gitOutput(root, "-c", "core.quotepath=off", "log", "--no-renames", "--name-only", "--cc", "--format=%x00%ct", base+"..HEAD", "--")
	if err != nil {
		return nil, err
	}
	since := start.Truncate(time.Second).Unix()
	var files []string
	keep := false
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "\x00") {
			at, err := strconv.ParseInt(strings.TrimSpace(line[1:]), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("git log committer time %q: %v", line[1:], err)
			}
			keep = at >= since
			continue
		}
		if keep && line != "" {
			files = append(files, line)
		}
	}
	return files, nil
}

// Commit only accepted fresh paths. Unrelated staged or preexisting changes stay intact.
// If a commit succeeded but its state save failed, retry finds HEAD without adding a commit.
func commitCompletion(dir, runID, name, summary string, fresh []string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("missing worktree directory")
	}
	if len(fresh) == 0 {
		return gitOutput(dir, "rev-parse", "HEAD")
	}
	// --only commits the specified paths from the working tree and preserves other index entries.
	args := []string{"--literal-pathspecs", "diff", "--name-only", "HEAD", "--"}
	args = append(args, fresh...)
	diff, err := gitOutput(dir, args...)
	if err != nil {
		return "", err
	}
	args = []string{"--literal-pathspecs", "ls-files", "--others", "--exclude-standard", "--"}
	args = append(args, fresh...)
	untracked, err := gitOutput(dir, args...)
	if err != nil {
		return "", err
	}
	if diff != "" || untracked != "" {
		args = []string{"--literal-pathspecs", "add", "-A", "--"}
		args = append(args, fresh...)
		if _, err = gitOutput(dir, args...); err != nil {
			return "", err
		}
		args = []string{"--literal-pathspecs", "commit", "--only", "-m", commitSubject(summary), "-m", commitBody(runID, name), "--"}
		args = append(args, fresh...)
		if _, err = gitOutput(dir, args...); err != nil {
			return "", err
		}
	}
	return gitOutput(dir, "rev-parse", "HEAD")
}

var conventionalSubject = regexp.MustCompile(`^(feat|fix|refactor|docs|test|chore|perf|ci)(\([^\r\n)]+\))?!?:\s+`)

// commitSubject keeps the first summary line readable in standard Git log views.
func commitSubject(summary string) string {
	line := ""
	for _, candidate := range strings.Split(summary, "\n") {
		if candidate = strings.TrimSpace(candidate); candidate != "" {
			line = candidate
			break
		}
	}
	if len(line) >= len("summary:") && strings.EqualFold(line[:len("summary:")], "summary:") {
		line = strings.TrimSpace(line[len("summary:"):])
	}
	if line == "" {
		line = "complete work"
	}
	if !conventionalSubject.MatchString(line) {
		line = "chore: " + line
	}
	runes := []rune(line)
	if len(runes) > 72 {
		line = string(runes[:72])
	}
	return strings.TrimRightFunc(line, func(r rune) bool { return r == '.' || unicode.IsSpace(r) })
}

func commitBody(runID, name string) string {
	return fmt.Sprintf("orch-run: %s\norch-worker: %s", runID, name)
}
