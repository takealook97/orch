package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type recallHit struct {
	Path          string    `json:"path"`
	Date          time.Time `json:"date"`
	Kind          string    `json:"kind"`
	Lines         []string  `json:"lines"`
	MatchingLines int       `json:"matching_lines"`
}

func recallRepo(cwd string) string {
	if cwd == "" {
		return ""
	}
	root, err := cacheGit(cwd, "rev-parse", "--show-toplevel")
	if err == nil {
		return root
	}
	p, _ := filepath.Abs(cwd)
	return filepath.Clean(p)
}
func recallSearch(query, cwd string, all bool, limit int) ([]recallHit, error) {
	terms := strings.Fields(strings.ToLower(query))
	hits := []recallHit{}
	entries, err := os.ReadDir(runsDir())
	if os.IsNotExist(err) {
		return hits, nil
	}
	if err != nil {
		return nil, err
	}
	if len(terms) == 0 {
		return hits, nil
	}
	cache := recallLoadCache(terms)
	start := time.Now()
	cached := []recallCachedHit{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(runsDir(), entry.Name())
		if e := cache.run(entry.Name(), dir); e != nil {
			cached = append(cached, e.Hits...)
			continue
		}
		e, ok := recallScanRun(dir, terms, start)
		cache.store(entry.Name(), e, ok)
		cached = append(cached, e.Hits...)
	}
	cache.prune()
	repo, haveRepo := "", false
	memo := map[string]string{}
	resolve := func(p string) string {
		if v, ok := memo[p]; ok {
			return v
		}
		v := cache.resolve(p)
		memo[p] = v
		return v
	}
	for _, h := range cached {
		if !all {
			if !haveRepo {
				repo, haveRepo = resolve(cwd), true
			}
			matched := false
			for _, p := range h.Roots {
				if p != "" && resolve(p) == repo {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		hits = append(hits, recallHit{Path: h.Path, Kind: h.Kind, Date: time.Unix(0, h.Date),
			Lines: append([]string{}, h.Lines...), MatchingLines: h.MatchingLines})
	}
	cache.save()
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].MatchingLines != hits[j].MatchingLines {
			return hits[i].MatchingLines > hits[j].MatchingLines
		}
		if !hits[i].Date.Equal(hits[j].Date) {
			return hits[i].Date.After(hits[j].Date)
		}
		return hits[i].Path < hits[j].Path
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// recallRunCandidates reads one run's metadata and returns its candidate files with their kind and
// the repository roots that own each one. Every file consulted is recorded in rec.
func recallRunCandidates(dir string, rec *recallRecorder) (map[string]string, map[string][]string) {
	var r Run
	b, _ := rec.read(filepath.Join(dir, "run.json"))
	_ = json.Unmarshal(b, &r)
	var meta struct {
		Cwd  string `json:"cwd"`
		Repo string `json:"repo"`
	}
	_ = json.Unmarshal(b, &meta)
	runRepos := []string{}
	seenRepos := map[string]bool{}
	addRepo := func(p string) {
		if p != "" && !seenRepos[p] {
			seenRepos[p] = true
			runRepos = append(runRepos, p)
		}
	}
	addRepo(meta.Cwd)
	addRepo(meta.Repo)
	taskCwds := map[string]string{}
	candidates := map[string]string{}
	addTask := func(t *Task, p string) {
		if t != nil && (t.Kind == "ask" || t.Kind == "do") {
			taskCwds[p] = t.Cwd
			candidates[p] = t.Kind
			addRepo(t.Cwd)
		}
	}
	for _, t := range r.Tasks {
		if t != nil {
			addTask(t, filepath.Join(dir, "tasks", t.ID, "answer.md"))
		}
	}
	for _, p := range rec.glob(filepath.Join(dir, "tasks"), "*", "task.json") {
		var t Task
		b, ok := rec.read(p)
		if ok && json.Unmarshal(b, &t) == nil {
			addTask(&t, filepath.Join(filepath.Dir(p), "answer.md"))
		}
	}
	resultRepos := map[string]string{}
	for _, w := range r.Workers {
		if w == nil {
			continue
		}
		root := w.Cwd
		if w.Worktree != "" {
			root = w.Worktree
		}
		addRepo(root)
		resultRepos[filepath.Join(dir, "results", w.Name+".md")] = root
		if w.Result != "" {
			p := w.Result
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, p)
			}
			resultRepos[filepath.Clean(p)] = root
		}
	}
	for _, p := range rec.glob(filepath.Join(dir, "results"), "*.md", "") {
		candidates[p] = "result"
	}
	candidates[filepath.Join(dir, "knowledge.md")] = "knowledge"
	candidates[filepath.Join(dir, "findings.md")] = "knowledge"
	roots := map[string][]string{}
	for p := range candidates {
		roots[p] = runRepos
		if root, ok := taskCwds[p]; ok {
			roots[p] = []string{root}
		} else if root, ok := resultRepos[p]; ok {
			roots[p] = []string{root}
		}
	}
	return candidates, roots
}

// recallScanRun matches terms against one run. ok reports whether the result may be cached.
func recallScanRun(dir string, terms []string, start time.Time) (*recallRunEntry, bool) {
	rec := newRecallRecorder(start)
	candidates, roots := recallRunCandidates(dir, rec)
	entry := &recallRunEntry{Hits: []recallCachedHit{}}
	for p, kind := range candidates {
		b, ok := rec.read(p)
		if !ok {
			continue
		}
		lower := strings.ToLower(string(b))
		matched := true
		for _, term := range terms {
			if !strings.Contains(lower, term) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		hit := recallCachedHit{Path: p, Kind: kind, Roots: roots[p], Date: rec.modTime(p), Lines: []string{}}
		for _, line := range strings.Split(string(b), "\n") {
			found := false
			for _, term := range terms {
				if strings.Contains(strings.ToLower(line), term) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
			hit.MatchingLines++
			if len(hit.Lines) < 3 {
				runes := []rune(strings.TrimSpace(line))
				if len(runes) > 160 {
					runes = runes[:160]
				}
				hit.Lines = append(hit.Lines, string(runes))
			}
		}
		entry.Hits = append(entry.Hits, hit)
	}
	entry.Deps, entry.Globs = recallRelKeys(dir, rec.deps), recallRelKeys(dir, rec.globs)
	return entry, rec.ok
}
func recallCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("orch recall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	limit := fs.Int("limit", 10, "maximum hits")
	all := fs.Bool("all-repos", false, "search all repositories")
	asJSON := fs.Bool("json", false, "JSON output")
	pos, err := parse(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" || *limit < 1 {
		fmt.Fprintln(stderr, "usage: orch recall query [--limit N] [--all-repos] [--json]")
		return 2
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	hits, err := recallSearch(pos[0], cwd, *all, *limit)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *asJSON {
		json.NewEncoder(stdout).Encode(hits)
	} else {
		for _, h := range hits {
			fmt.Fprintf(stdout, "%s  %s  %s\n", h.Path, h.Date.Format("2006-01-02"), h.Kind)
			for _, line := range h.Lines {
				fmt.Fprintf(stdout, "  %s\n", line)
			}
		}
	}
	return 0
}
