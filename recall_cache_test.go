package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type recallProbe struct {
	mu    sync.Mutex
	reads []string
	git   string
}

func newRecallProbe(t *testing.T) *recallProbe {
	t.Helper()
	if !recallCacheSupported {
		t.Skip("recall cache unsupported on this platform")
	}
	t.Setenv("ORCH_HOME", t.TempDir())
	oldWindow, oldRead := recallRacyWindow, recallReadFile
	recallRacyWindow = 0
	pr := &recallProbe{git: filepath.Join(t.TempDir(), "git-count")}
	recallReadFile = func(p string) ([]byte, error) {
		pr.mu.Lock()
		pr.reads = append(pr.reads, p)
		pr.mu.Unlock()
		return oldRead(p)
	}
	t.Cleanup(func() { recallRacyWindow, recallReadFile = oldWindow, oldRead })
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("RECALL_COUNT", pr.git)
	t.Setenv("REAL_GIT", realGit)
	script := "#!/bin/sh\nprintf 'x\\n' >> \"$RECALL_COUNT\"\nexec \"$REAL_GIT\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return pr
}

// reset clears counters and returns them as they were.
func (pr *recallProbe) reset() ([]string, int) {
	pr.mu.Lock()
	reads := pr.reads
	pr.reads = nil
	pr.mu.Unlock()
	b, _ := os.ReadFile(pr.git)
	os.Remove(pr.git)
	return reads, strings.Count(string(b), "x\n")
}

func recallRunFixture(t *testing.T, id, cwd string, files map[string]string) string {
	t.Helper()
	d := filepath.Join(runsDir(), id)
	td := filepath.Join(d, "tasks", "t1")
	for _, p := range []string{filepath.Join(d, "results"), td} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := json.Marshal(map[string]any{"cwd": cwd, "workers": []map[string]string{{"name": "w", "cwd": cwd}}})
	tb, _ := json.Marshal(Task{ID: "t1", Kind: "ask", Cwd: cwd})
	all := map[string]string{"run.json": string(b), "tasks/t1/task.json": string(tb)}
	for k, v := range files {
		all[k] = v
	}
	past := time.Now().Add(-time.Hour)
	for name, body := range all {
		p := filepath.Join(d, name)
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, past, past)
	}
	return d
}

func recallOracle(t *testing.T, query, cwd string, all bool, limit int) []recallHit {
	t.Helper()
	recallCacheOff = true
	defer func() { recallCacheOff = false }()
	hits, err := recallSearch(query, cwd, all, limit)
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func recallCheck(t *testing.T, label, query, cwd string, all bool, limit int) []recallHit {
	t.Helper()
	want := recallOracle(t, query, cwd, all, limit)
	got, err := recallSearch(query, cwd, all, limit)
	if err != nil {
		t.Fatal(err)
	}
	gb, _ := json.Marshal(got)
	wb, _ := json.Marshal(want)
	if string(gb) != string(wb) {
		t.Fatalf("%s: cached %s\nwant %s", label, gb, wb)
	}
	return got
}

func recallFixtures(t *testing.T) (string, string) {
	repo, other := taskRepo(t), taskRepo(t)
	recallRunFixture(t, "r1", repo, map[string]string{"results/w.md": "needle one\nneedle two", "knowledge.md": "needle k"})
	recallRunFixture(t, "r2", repo, map[string]string{"tasks/t1/answer.md": "the needle answer"})
	recallRunFixture(t, "r3", other, map[string]string{"results/w.md": "needle other"})
	for i := 0; i < 20; i++ {
		recallRunFixture(t, fmt.Sprintf("n%02d", i), repo, map[string]string{"results/w.md": "unrelated"})
	}
	return repo, other
}

func TestRecallCacheWarmRepeatSkipsReadsAndGit(t *testing.T) {
	pr := newRecallProbe(t)
	repo, _ := recallFixtures(t)
	cold := recallCheck(t, "cold", "  NEEDLE ", repo, false, 10)
	if len(cold) != 3 {
		t.Fatalf("%+v", cold)
	}
	pr.reset()
	slot, _ := filepath.Glob(filepath.Join(recallCacheDir(), "q-*.json"))
	if len(slot) != 1 {
		t.Fatalf("slots %v", slot)
	}
	before, _ := os.Stat(slot[0])
	got, err := recallSearch("needle", repo, false, 10)
	if err != nil || !reflect.DeepEqual(got, cold) {
		t.Fatalf("%+v %v", got, err)
	}
	reads, gits := pr.reset()
	if len(reads) != 0 || gits != 0 {
		t.Fatalf("warm repeat read %v and ran git %d times", reads, gits)
	}
	after, _ := os.Stat(slot[0])
	if !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("clean hit rewrote the cache")
	}
	if got, _ := recallSearch("needle", repo, false, 2); !reflect.DeepEqual(got, cold[:2]) {
		t.Fatalf("limit: %+v", got)
	}
	want := recallOracle(t, "needle", repo, true, 10)
	pr.reset()
	if got, _ := recallSearch("needle", repo, true, 10); !reflect.DeepEqual(got, want) || len(want) != 4 {
		t.Fatalf("all repos: %+v", got)
	}
	if reads, _ := pr.reset(); len(reads) != 0 {
		t.Fatalf("scope or limit change reread %d files", len(reads))
	}
	if fi, _ := os.Stat(recallCacheDir()); fi.Mode().Perm() != 0700 {
		t.Fatalf("cache dir mode %v", fi.Mode())
	}
}

func TestRecallCacheColdNoMatchSkipsGit(t *testing.T) {
	pr := newRecallProbe(t)
	repo, _ := recallFixtures(t)
	pr.reset()
	if hits, _ := recallSearch("absent-term", repo, false, 10); len(hits) != 0 {
		t.Fatal(hits)
	}
	if _, gits := pr.reset(); gits != 0 {
		t.Fatalf("cold no-match ran git %d times", gits)
	}
}

func TestRecallCacheInvalidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, repo string)
		only   string // run whose files alone may be reread; "" = no restriction
	}{
		{"same-size rewrite with restored mtime", func(t *testing.T, repo string) {
			p := filepath.Join(runsDir(), "r1", "results", "w.md")
			fi, _ := os.Stat(p)
			os.WriteFile(p, []byte("needle uno\nneedle dos"), 0600)
			os.Chtimes(p, fi.ModTime(), fi.ModTime())
		}, "r1"},
		{"match removed", func(t *testing.T, repo string) {
			p := filepath.Join(runsDir(), "r2", "tasks", "t1", "answer.md")
			fi, _ := os.Stat(p)
			os.WriteFile(p, []byte("the hidden answer"), 0600)
			os.Chtimes(p, fi.ModTime(), fi.ModTime())
		}, "r2"},
		{"unrelated run gains a match", func(t *testing.T, repo string) {
			os.WriteFile(filepath.Join(runsDir(), "n05", "results", "w.md"), []byte("late needle"), 0600)
		}, "n05"},
		{"new result file", func(t *testing.T, repo string) {
			os.WriteFile(filepath.Join(runsDir(), "n06", "results", "extra.md"), []byte("needle extra"), 0600)
		}, "n06"},
		{"new task record", func(t *testing.T, repo string) {
			d := filepath.Join(runsDir(), "n07", "tasks", "t2")
			os.MkdirAll(d, 0700)
			b, _ := json.Marshal(Task{ID: "t2", Kind: "do", Cwd: repo})
			os.WriteFile(filepath.Join(d, "task.json"), b, 0600)
			os.WriteFile(filepath.Join(d, "answer.md"), []byte("needle do"), 0600)
		}, "n07"},
		{"task record pruned", func(t *testing.T, repo string) {
			os.Remove(filepath.Join(runsDir(), "r2", "tasks", "t1", "task.json"))
		}, "r2"},
		{"new run", func(t *testing.T, repo string) {
			recallRunFixture(t, "r9", repo, map[string]string{"findings.md": "needle finding"})
		}, "r9"},
		{"run deleted", func(t *testing.T, repo string) {
			os.RemoveAll(filepath.Join(runsDir(), "r1"))
		}, "-"},
		{"file replaced by rename", func(t *testing.T, repo string) {
			p := filepath.Join(runsDir(), "r1", "knowledge.md")
			tmp := p + ".new"
			os.WriteFile(tmp, []byte("needle k"), 0600)
			fi, _ := os.Stat(p)
			os.Chtimes(tmp, fi.ModTime(), fi.ModTime())
			os.Rename(tmp, p)
		}, "r1"},
		{"chmod unreadable", func(t *testing.T, repo string) {
			if os.Getuid() == 0 {
				t.Skip("root reads anything")
			}
			os.Chmod(filepath.Join(runsDir(), "r1", "results", "w.md"), 0)
		}, "r1"},
		{"symlink retarget", func(t *testing.T, repo string) {
			d := filepath.Join(runsDir(), "r3", "results")
			os.WriteFile(filepath.Join(d, "a.txt"), []byte("needle a"), 0600)
			os.WriteFile(filepath.Join(d, "b.txt"), []byte("plain b"), 0600)
			os.Symlink("a.txt", filepath.Join(d, "link.md"))
			recallSearch("needle", repo, true, 10)
			os.Remove(filepath.Join(d, "link.md"))
			os.Symlink("b.txt", filepath.Join(d, "link.md"))
		}, ""},
		{"run metadata moves to other repo", func(t *testing.T, repo string) {
			p := filepath.Join(runsDir(), "r2", "tasks", "t1", "task.json")
			b, _ := json.Marshal(Task{ID: "t1", Kind: "ask", Cwd: t.TempDir()})
			os.WriteFile(p, b, 0600)
		}, "r2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pr := newRecallProbe(t)
			repo, _ := recallFixtures(t)
			recallSearch("needle", repo, false, 10)
			recallSearch("needle", repo, true, 10)
			tc.mutate(t, repo)
			pr.reset()
			got, err := recallSearch("needle", repo, true, 10)
			if err != nil {
				t.Fatal(err)
			}
			reads, _ := pr.reset()
			for _, p := range reads {
				if tc.only != "" && !strings.HasPrefix(p, filepath.Join(runsDir(), tc.only)+string(filepath.Separator)) {
					t.Fatalf("reread unrelated %s (reads %v)", p, reads)
				}
			}
			want := recallOracle(t, "needle", repo, true, 10)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("stale: %+v\nwant %+v", got, want)
			}
			recallCheck(t, "scoped", "needle", repo, false, 10)
		})
	}
}

func TestRecallCacheScopeChanges(t *testing.T) {
	pr := newRecallProbe(t)
	repo, other := recallFixtures(t)
	sub := filepath.Join(repo, "sub")
	os.MkdirAll(sub, 0700)
	recallRunFixture(t, "s1", sub, map[string]string{"results/w.md": "needle sub"})
	recallCheck(t, "repo", "needle", repo, false, 10)
	recallCheck(t, "other cwd", "needle", other, false, 10)
	if hits := recallCheck(t, "sub cwd", "needle", sub, false, 10); len(hits) != 4 {
		t.Fatalf("sub belongs to repo: %+v", hits)
	}
	pr.reset()
	if out, err := exec.Command("git", "init", "-q", sub).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if hits := recallCheck(t, "nested repo", "needle", sub, false, 10); len(hits) != 1 {
		t.Fatalf("nested repo scope: %+v", hits)
	}
	recallCheck(t, "parent after nested", "needle", repo, false, 10)
	os.RemoveAll(filepath.Join(sub, ".git"))
	recallCheck(t, "nested removed", "needle", sub, false, 10)
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(repo))
	recallCheck(t, "git env change", "needle", repo, false, 10)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	pr.reset()
	recallSearch("needle", repo, false, 10)
	if _, gits := pr.reset(); gits == 0 {
		t.Fatal("GIT_DIR must disable persisted scope")
	}
	recallCheck(t, "GIT_DIR", "needle", repo, false, 10)
}

func TestRecallCacheCorruptAndUnsafe(t *testing.T) {
	newRecallProbe(t)
	repo, _ := recallFixtures(t)
	recallSearch("needle", repo, false, 10)
	slot, _ := filepath.Glob(filepath.Join(recallCacheDir(), "q-*.json"))
	os.WriteFile(slot[0], []byte("{not json"), 0600)
	recallCheck(t, "corrupt", "needle", repo, false, 10)
	var f recallCacheFile
	if b, _ := os.ReadFile(slot[0]); json.Unmarshal(b, &f) != nil || f.Version != recallCacheVersion {
		t.Fatal("corrupt slot not replaced")
	}
	// A forged entry whose dependencies point outside its run is refused.
	f.Runs["r3"].Deps = map[string]recallSig{"/nonexistent-recall-forged": {Missing: true}, "../r1/absent": {Missing: true}}
	f.Runs["r3"].Globs = map[string][]string{}
	f.Runs["r3"].Hits = append(f.Runs["r3"].Hits, recallCachedHit{Path: "/forged", Kind: "result", Roots: []string{repo}, MatchingLines: 99})
	b, _ := json.Marshal(f)
	os.WriteFile(slot[0], b, 0600)
	recallCheck(t, "forged", "needle", repo, true, 10)
	// A foreign symlink in place of the cache directory disables caching.
	os.RemoveAll(recallCacheDir())
	target := t.TempDir()
	os.Symlink(target, recallCacheDir())
	recallCheck(t, "symlinked dir", "needle", repo, false, 10)
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatalf("wrote through symlink: %v", entries)
	}
}

func TestRecallCacheSlotsBounded(t *testing.T) {
	newRecallProbe(t)
	repo, _ := recallFixtures(t)
	for i := 0; i < recallCacheSlots+4; i++ {
		recallSearch(fmt.Sprintf("needle q%d", i), repo, false, 10)
		recallSearch(fmt.Sprintf("needle%d", i), repo, true, 10)
	}
	slots, _ := filepath.Glob(filepath.Join(recallCacheDir(), "q-*.json"))
	if len(slots) > recallCacheSlots {
		t.Fatalf("%d slots", len(slots))
	}
}

func TestRecallCacheRacyFilesNotTrusted(t *testing.T) {
	pr := newRecallProbe(t)
	recallRacyWindow = time.Hour
	repo, _ := recallFixtures(t)
	p := filepath.Join(runsDir(), "r1", "results", "w.md")
	os.WriteFile(p, []byte("needle one\nneedle two"), 0600) // fresh ctime
	recallSearch("needle", repo, true, 10)
	pr.reset()
	recallSearch("needle", repo, true, 10)
	reads, _ := pr.reset()
	if len(reads) == 0 {
		t.Fatal("recently changed run was trusted")
	}
}
