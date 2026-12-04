package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func recallGitRun(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// The generic (non-native) signature path must still read and match plain files.
func TestRecallPortableSignatureFallback(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	repo := t.TempDir()
	recallRunFixture(t, "g1", repo, map[string]string{"knowledge.md": "configneedle here", "results/w.md": "configneedle two"})
	want, err := recallSearch("configneedle", repo, true, 10)
	if err != nil || len(want) != 2 {
		t.Fatalf("baseline: %v %+v", err, want)
	}
	oldNative, oldOff := recallNativeSig, recallCacheOff
	recallNativeSig = func(os.FileInfo) (recallSig, bool) { return recallSig{}, false }
	recallCacheOff = true
	t.Cleanup(func() { recallNativeSig, recallCacheOff = oldNative, oldOff })
	got, err := recallSearch("configneedle", repo, true, 10)
	if err != nil || len(got) != len(want) {
		t.Fatalf("portable path dropped hits: %v %+v", err, got)
	}
	if recallLoadCache([]string{"x"}) != nil {
		t.Fatal("cache must stay off without native signatures")
	}
	if s, err := recallStat(filepath.Join(runsDir(), "g1", "knowledge.md")); err != nil || !s.isType(recallIFREG) {
		t.Fatalf("portable stat: %+v %v", s, err)
	}
}

func TestRecallCacheCoreWorktreeChange(t *testing.T) {
	newRecallProbe(t)
	a, other := taskRepo(t), t.TempDir()
	sub := filepath.Join(a, "sub")
	os.MkdirAll(sub, 0700)
	recallRunFixture(t, "w1", a, map[string]string{"results/w.md": "needle w"})
	recallCheck(t, "prime", "needle", other, false, 10)
	recallGitRun(t, "-C", a, "config", "core.worktree", sub)
	if hits := recallCheck(t, "after core.worktree", "needle", sub, false, 10); len(hits) == 0 {
		t.Fatal("expected scope to follow core.worktree")
	}
}

func TestRecallCacheLinkedWorktreeNotMemoized(t *testing.T) {
	newRecallProbe(t)
	repo := taskRepo(t)
	recallGitRun(t, "-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "--allow-empty", "-qm", "x")
	wt := filepath.Join(t.TempDir(), "wt")
	recallGitRun(t, "-C", repo, "worktree", "add", "--detach", "-q", wt)
	deep := filepath.Join(wt, "deep")
	os.MkdirAll(deep, 0700)
	recallRunFixture(t, "l1", deep, map[string]string{"results/w.md": "needle l"})
	recallCheck(t, "prime", "needle", wt, false, 10)
	recallCheck(t, "prime deep", "needle", deep, false, 10)
	gitdir := strings.TrimSpace(readGitFile(t, filepath.Join(wt, ".git")))
	moved := gitdir + ".moved"
	if err := os.Rename(gitdir, moved); err != nil {
		t.Fatal(err)
	}
	recallCheck(t, "admin dir moved", "needle", wt, false, 10)
	recallCheck(t, "admin dir moved deep", "needle", deep, false, 10)
}

// Same-size, same-inode HEAD corruption with a restored mtime keeps the file type, so only the full
// signature can notice it. Git then fails to discover the repository and the cache must not reuse it.
func TestRecallCacheHeadContentCorruptionNotTrusted(t *testing.T) {
	newRecallProbe(t)
	repo := taskRepo(t)
	deep := filepath.Join(repo, "deep")
	os.MkdirAll(deep, 0700)
	recallRunFixture(t, "h1", deep, map[string]string{"knowledge.md": "headneedle"})
	recallCheck(t, "prime repo", "headneedle", repo, false, 10)
	recallCheck(t, "prime deep", "headneedle", deep, false, 10)
	head := filepath.Join(repo, ".git", "HEAD")
	before, err := os.Stat(head)
	if err != nil {
		t.Fatal(err)
	}
	orig, err := os.ReadFile(head)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(head, []byte(strings.Repeat("x", len(orig)-1)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(head, before.ModTime(), before.ModTime())
	after, err := os.Stat(head)
	if err != nil || !os.SameFile(before, after) || after.Size() != before.Size() {
		t.Fatalf("fixture must keep inode and size: %v", err)
	}
	recallCheck(t, "corrupt HEAD repo", "headneedle", repo, false, 10)
	recallCheck(t, "corrupt HEAD deep", "headneedle", deep, false, 10)
}

func readGitFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimPrefix(strings.TrimSpace(string(b)), "gitdir: ")
}

func TestRecallCacheFIFOSlotDoesNotHang(t *testing.T) {
	newRecallProbe(t)
	repo, _ := recallFixtures(t)
	recallSearch("needle", repo, true, 10)
	slots, _ := filepath.Glob(filepath.Join(recallCacheDir(), "q-*.json"))
	if len(slots) != 1 {
		t.Fatalf("slots %v", slots)
	}
	os.Remove(slots[0])
	if err := syscall.Mkfifo(slots[0], 0600); err != nil {
		t.Skip("mkfifo unavailable")
	}
	done := make(chan struct{})
	go func() { defer close(done); recallCheck(t, "fifo", "needle", repo, true, 10) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("FIFO slot hung recall")
	}
}

func TestRecallEvictOnlyTouchesSlotFiles(t *testing.T) {
	newRecallProbe(t)
	dir := recallCacheDir()
	os.MkdirAll(dir, 0700)
	hex32 := strings.Repeat("a", 32)
	keep := []string{"q-notes.json", "q-" + hex32 + ".json.bak", "q-" + strings.Repeat("A", 32) + ".json", "other.json"}
	for _, n := range keep {
		os.WriteFile(filepath.Join(dir, n), []byte("x"), 0600)
	}
	for i := 0; i < recallCacheSlots+3; i++ {
		p := filepath.Join(dir, "q-"+fmt.Sprintf("%032x", i+1)+".json")
		os.WriteFile(p, []byte("x"), 0600)
		ts := time.Now().Add(time.Duration(-i) * time.Minute)
		os.Chtimes(p, ts, ts)
	}
	recallEvict(dir)
	for _, n := range keep {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Fatalf("foreign file %s removed", n)
		}
	}
	left := 0
	for i := 0; i < recallCacheSlots+3; i++ {
		if _, err := os.Stat(filepath.Join(dir, "q-"+fmt.Sprintf("%032x", i+1)+".json")); err == nil {
			left++
		}
	}
	if left != recallCacheSlots {
		t.Fatalf("%d slots left, want %d", left, recallCacheSlots)
	}
}
