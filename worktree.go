package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Unverified marks a pane writer whose pane could not be checked (another backend).
type writerRef struct {
	Run, Head, Name, Kind, Cwd string
	Unverified                 bool
}

// paneAliveFn is the pane lookup used for writer liveness; tests replace it.
var paneAliveFn = writerPaneExists

// writerPaneExists is paneExists with the stricter Herdr.app rule cleanup needs.
func writerPaneExists(id string) (bool, error) {
	if backend() == "app" {
		return appWriterLive(id)
	}
	return paneExists(id)
}

// paneLiveness answers "does this pane still exist" once per id for one scan.
// A failed lookup counts as live: a missed live writer is worse than a needless split.
type paneLiveness struct {
	seen    map[string]bool
	unknown map[string]bool
}

func (p *paneLiveness) alive(backend, id string) bool {
	key := backend + "\x00" + id
	if v, ok := p.seen[key]; ok {
		return v
	}
	exists, err := paneAliveFn(id)
	v := err != nil || exists
	p.seen[key] = v
	if p.unknown == nil {
		p.unknown = map[string]bool{}
	}
	p.unknown[key] = err != nil
	return v
}

// paneWriterLive protects surviving workers regardless of Head liveness.
// A run on another backend or a failed lookup stays live, unverified.
func (p *paneLiveness) paneWriterLive(r *Run, w *Worker) (live, unverified bool) {
	if runBackend(r) != currentBackend() {
		return true, true
	}
	id := w.Pane
	if runBackend(r) == "app" && w.Terminal != "" {
		id = w.Terminal
	}
	if !p.alive(runBackend(r), id) {
		return false, false
	}
	// Head death does not stop a worker or release its checkout.
	return true, p.unknown[runBackend(r)+"\x00"+id]
}

func recordTaskRunner(runID, id string, pid int) error {
	return withRun(runID, func(r *Run) error {
		x, err := readTask(runID, id)
		if err != nil {
			return err
		}
		if x.Status == "running" && x.Pid == 0 {
			x.Pid = pid
			if err := writeTask(x); err != nil {
				return err
			}
		}
		for i, old := range r.Tasks {
			if old.ID == id {
				r.Tasks[i] = x
				return nil
			}
		}
		return fmt.Errorf("task %s missing from run", id)
	})
}

func worktreePrompt(w *Worker) string {
	if w.Branch == "" {
		return ""
	}
	return fmt.Sprintf("\nCheckout isolation: work only in %s (branch %s). Source-checkout paths under %s in the contract refer to corresponding paths in this worktree. Do not edit the source checkout.", w.Worktree, w.Branch, w.WorktreeBase)
}

func workerScopeRepository(w *Worker, body string) (string, error) {
	if w.Branch == "" {
		return scopeRepository(w.Cwd, body)
	}
	root := canonicalRoot(w.Cwd)
	base := contractBase(body)
	if !isGitDir(root) || explicitBase(base) && !hasBaseCommit(root, base) {
		return "", fmt.Errorf("worktree cannot verify contract baseline: %s", root)
	}
	return root, nil
}

// Pane commits are attributable only in an orch-managed, isolated checkout.
// The contract base still governs repository validation; it is not a start time.
func paneCommitBase(w *Worker) string {
	if w.Worktree == "" || w.Branch == "" {
		return "none"
	}
	if w.StartHead != "" {
		return w.StartHead
	}
	if w.StartEmpty {
		return emptyTree
	}
	if w.WorktreeStart != "" {
		return w.WorktreeStart
	}
	return "none"
}

func workerScopeBase(w *Worker, body string) string {
	base := contractBase(body)
	if w.Branch != "" && !explicitBase(base) && w.WorktreeStart != "" {
		return w.WorktreeStart
	}
	if !explicitBase(base) {
		if w.StartHead != "" {
			return w.StartHead
		}
		if w.StartEmpty {
			return emptyTree
		}
	}
	return base
}

func workerOwnedGlobs(w *Worker, body string) []string {
	globs := ownedGlobs(body)
	if w.WorktreeBase == "" || w.Worktree == "" {
		return globs
	}
	for i, g := range globs {
		if filepath.IsAbs(g) {
			// Resolve the existing prefix without trying to stat wildcard segments.
			for prefix := g; ; prefix = filepath.Dir(prefix) {
				if real, err := filepath.EvalSymlinks(prefix); err == nil {
					rel, _ := filepath.Rel(prefix, g)
					g = filepath.Join(real, rel)
					break
				}
				if filepath.Dir(prefix) == prefix {
					break
				}
			}
		}
		if strings.HasPrefix(g, w.WorktreeBase+string(filepath.Separator)) {
			globs[i] = w.Worktree + strings.TrimPrefix(g, w.WorktreeBase)
		}
	}
	return globs
}

func canonicalRoot(cwd string) string {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	root, _ := filepath.Abs(repoRoot(cwd))
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	return root
}

// Heartbeat and child group updates live in task.json, which may be newer than run.json.
func taskWriterLive(runID string, t *Task) (live, unknown bool) {
	if t.Status != "running" && t.Status != "pending" {
		return false, false
	}
	current, err := readTask(runID, t.ID)
	if err != nil {
		return true, true
	}
	return (current.Status == "running" || current.Status == "pending") && taskDead(current) == "", false
}

// Deliberately scan every Head/backend: checkout ownership crosses UI boundaries.
func liveWritersIn(root string, except func(writerRef) bool) []writerRef {
	runs, _ := allRuns()
	root = canonicalRoot(root)
	var out []writerRef
	liveness := &paneLiveness{seen: map[string]bool{}}
	add := func(ref writerRef) {
		if canonicalRoot(ref.Cwd) == root && (except == nil || !except(ref)) {
			out = append(out, ref)
		}
	}
	inRoot := func(cwd string) bool { return canonicalRoot(cwd) == root }
	for _, r := range runs {
		for _, w := range r.Workers {
			if (w.Role == "produce" || w.Role == "integrate") && w.Pane != "" && w.Status != "closed" && w.Status != "lost" {
				if !inRoot(w.Cwd) {
					continue
				}
				if live, unverified := liveness.paneWriterLive(r, w); live {
					add(writerRef{r.ID, r.HeadPane, w.Name, "spawn", w.Cwd, unverified})
				}
			}
		}
		for _, t := range r.Tasks {
			if t.Kind == "do" {
				if live, unknown := taskWriterLive(r.ID, t); live {
					add(writerRef{r.ID, r.HeadPane, t.ID, "do", t.Cwd, unknown})
				}
			}
		}
	}
	return out
}

func unverifiedMark(ref writerRef) string {
	if ref.Unverified {
		return " (unverified)"
	}
	return ""
}

func warnOtherHeads(r *Run, cwd string, out io.Writer) {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if !isGitDir(cwd) {
		return
	}
	root := canonicalRoot(cwd)
	groups := map[string][]string{}
	unverified := map[string]bool{}
	for _, ref := range liveWritersIn(root, nil) {
		if ref.Head == r.HeadPane {
			continue
		}
		other, err := loadRun(ref.Run)
		if err == nil && other.Status == "active" {
			key := ref.Head + " run " + ref.Run
			groups[key] = append(groups[key], ref.Name)
			unverified[key] = unverified[key] || ref.Unverified
		}
	}
	var keys []string
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		note := ""
		if unverified[key] {
			note = " [unverified: writer liveness could not be confirmed]"
		}
		fmt.Fprintf(out, "orch: warning: Head %s is also writing in %s (%s)%s; writers here will use worktrees\n", key, root, strings.Join(groups[key], ","), note)
	}
}

func warnFirstWriter(r *Run, cwd string, out io.Writer) {
	for _, w := range r.Workers {
		if w.Role == "produce" || w.Role == "integrate" {
			return
		}
	}
	// A newly allocated do task already appears in the run.
	n := 0
	for _, t := range r.Tasks {
		if t.Kind == "do" {
			n++
		}
	}
	if n <= 1 {
		warnOtherHeads(r, cwd, out)
	}
}

func gitOutput(dir string, args ...string) (string, error) {
	argv := append([]string{"-C", dir}, args...)
	b, err := exec.Command("git", argv...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(b)))
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}

type worktreeState struct {
	Dir, Branch, Base, Cwd, Start string
	Auto                          bool
	// DiscardDir, DiscardBranch and DiscardBase are the directory, branch and base of
	// this call's own successful git worktree add. prepareWorktree sets them there and
	// nothing else writes them, so reusing an earlier record's Branch or Base for the
	// same path never changes what a discard removes.
	DiscardDir, DiscardBranch, DiscardBase string
}

// discardWorktree removes the worktree and branch this call's own add created,
// without force. It does nothing unless the add succeeded. An error names what
// of this call's own remains.
func discardWorktree(state worktreeState) error {
	if state.DiscardDir == "" {
		return nil
	}
	// The branch came from this call's own git branch, and the add made the checkout.
	return discardOwn(state.DiscardBase, state.DiscardDir, state.DiscardBranch, false)
}

// ownCheckout proves dir is a checkout of branch: HEAD at dir is the symbolic ref
// refs/heads/<branch>, compared in full so a same-name tag cannot alter it.
func ownCheckout(dir, branch string) bool {
	head, err := gitOutput(dir, "symbolic-ref", "HEAD")
	return err == nil && head == "refs/heads/"+branch
}

// discardOwn removes what this call created, never forced. The branch is this
// call's own (its git branch succeeded). The checkout is removed only when
// ownCheckout proves it is that branch's; otherwise the directory is not touched.
// pathBefore says the path existed before the add, so it is not this call's to
// name. The error names everything of this call's that may remain.
func discardOwn(base, dir, branch string, pathBefore bool) error {
	var errs []error
	proof := ownCheckout(dir, branch)
	dirLeft := false
	if proof {
		if _, err := gitOutput(base, "worktree", "remove", dir); err != nil {
			errs = append(errs, err)
			dirLeft = true
		}
	}
	if branchExists(base, branch) && !dirLeft {
		// Git refuses to delete a branch that is still checked out.
		if _, err := gitOutput(base, "branch", "-d", branch); err != nil {
			errs = append(errs, err)
		}
	}
	branchLeft := branchExists(base, branch)
	_, statErr := os.Lstat(dir)
	pathNow := statErr == nil && !pathBefore
	var notes []string
	switch {
	case pathNow && proof && branchLeft:
		notes = append(notes, fmt.Sprintf("worktree left at %s (branch %s)", dir, branch))
	case pathNow && proof:
		notes = append(notes, fmt.Sprintf("worktree left at %s", dir))
	case pathNow:
		notes = append(notes, fmt.Sprintf("path %s left in place (not a checkout of %s)", dir, branch))
		if branchLeft {
			notes = append(notes, fmt.Sprintf("branch %s left", branch))
		}
	case branchLeft:
		notes = append(notes, fmt.Sprintf("branch %s left", branch))
	}
	if len(notes) == 0 && len(errs) == 0 {
		return nil
	}
	note := strings.Join(notes, "; ")
	if len(errs) == 0 {
		return errors.New(note)
	}
	return fmt.Errorf("%s: %w", note, errors.Join(errs...))
}

// resolveTarget makes path absolute and resolves symlinks in its deepest existing
// ancestor, so git and a later discard name the same directory however a parent
// link is retargeted in between.
func resolveTarget(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	rest, cur := "", abs
	for {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(real, rest), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func branchExists(base, branch string) bool {
	_, err := gitOutput(base, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// discardOnError discards a worktree created for a spawn that then failed, and
// names what was left behind when the removal fails.
func discardOnError(state worktreeState, err error) error {
	if derr := discardWorktree(state); derr != nil {
		return fmt.Errorf("%w; %v", err, derr)
	}
	return err
}

func spawnWorktree(r *Run, o spawnOpts, out io.Writer) (worktreeState, error) {
	// A replacement continues the old worker's partial edits, so it keeps the old placement.
	// An old worker that shared the checkout must not trigger a fresh auto worktree.
	if o.Fallback != "" && o.Worktree == "" {
		return worktreeState{}, nil
	}
	warnFirstWriter(r, o.Cwd, out)
	state, err := prepareWorktree(r.ID, o.Name, o.Cwd, o.Worktree, o.NoWorktree, out)
	if err != nil {
		return state, err
	}
	oldName := o.Name
	if o.Fallback != "" {
		oldName = o.Fallback
	}
	if old := r.worker(oldName); old != nil && old.Worktree == state.Dir && state.Dir != "" {
		state.Branch, state.Base, state.Auto, state.Start = old.Branch, old.WorktreeBase, old.WorktreeAuto, old.WorktreeStart
		if o.Fallback != "" {
			state.Cwd = old.Cwd
		}
	}
	return state, nil
}

func nodeWorktree(s string) string {
	if s == "none" {
		return ""
	}
	return s
}

// worktreeRootAllowed is swappable in tests: test processes may add worktrees only to
// throwaway repositories, never to the checkout the tests run from.
var worktreeRootAllowed = func(root string) bool { return true }

func prepareWorktree(runID, name, cwd, explicit string, disabled bool, out io.Writer) (worktreeState, error) {
	var state worktreeState
	if explicit != "" && disabled {
		return state, fmt.Errorf("--worktree and --no-worktree are mutually exclusive")
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	root := canonicalRoot(cwd)
	if explicit != "" {
		path, err := filepath.Abs(explicit)
		if err != nil {
			return state, err
		}
		state = worktreeState{Dir: path, Base: root}
		if _, err := os.Stat(path); err == nil {
			if !isGitDir(path) {
				return state, fmt.Errorf("worktree path is not a git checkout: %s", path)
			}
			// An existing directory is the user's own checkout: a plain cwd, as before worktrees
			// existed. Without a Branch orch never commits, merges or removes it.
			return state, nil
		} else if !os.IsNotExist(err) {
			return state, err
		}
	} else {
		if disabled || !isGitDir(cwd) || !worktreeRootAllowed(root) {
			return state, nil
		}
		writers := liveWritersIn(root, func(ref writerRef) bool { return ref.Run == runID && ref.Name == name })
		if len(writers) == 0 {
			return state, nil
		}
		suffix := runID
		if len(suffix) > 6 {
			suffix = suffix[len(suffix)-6:]
		}
		path := filepath.Join(filepath.Dir(root), filepath.Base(root)+"-wt-"+suffix+"-"+name)
		candidate := path
		for i := 2; ; i++ {
			if _, err := os.Lstat(candidate); os.IsNotExist(err) {
				break
			} else if err != nil {
				return state, err
			}
			candidate = fmt.Sprintf("%s-%d", path, i)
		}
		state = worktreeState{Dir: candidate, Base: root, Auto: true}
		var names []string
		for _, ref := range writers {
			names = append(names, ref.Run+"/"+ref.Name+unverifiedMark(ref))
		}
		state.Branch = "orch/" + runID + "/" + name
		fmt.Fprintf(out, "orch: %s: checkout %s already has live writer(s) %s; using worktree %s (branch %s)\n", name, root, strings.Join(names, ","), state.Dir, state.Branch)
		if dirty, err := gitOutput(root, "status", "--porcelain"); err != nil {
			return state, err
		} else if dirty != "" {
			fmt.Fprintf(out, "orch: worktree starts from HEAD; uncommitted changes in %s are not included\n", root)
		}
	}
	if state.Branch == "" {
		state.Branch = "orch/" + runID + "-" + name
	}
	if !worktreeRootAllowed(root) {
		return state, fmt.Errorf("refusing to add a worktree to %s", root)
	}
	target, err := resolveTarget(state.Dir)
	if err != nil {
		return state, err
	}
	// A branch created by its own command is certainly this call's: Git makes a ref
	// only when none exists, and a failure here has created nothing.
	branchBefore := branchExists(root, state.Branch)
	if _, err := gitOutput(root, "branch", state.Branch, "HEAD"); err != nil {
		// Git can write the ref and still fail (a config write). Deleting it could remove
		// a branch a competing client created in that moment, so it is named, not deleted.
		if !branchBefore && branchExists(root, state.Branch) {
			err = fmt.Errorf("%w; branch %s may have been created and was left", err, state.Branch)
		}
		return state, err
	}
	_, lstatErr := os.Lstat(target)
	pathBefore := lstatErr == nil
	if _, err := gitOutput(root, "worktree", "add", target, state.Branch); err != nil {
		// The add can fail after it registered a worktree (a post-checkout hook).
		// Remove only what this call's own branch and checkout provably are.
		if derr := discardOwn(root, target, state.Branch, pathBefore); derr != nil {
			err = fmt.Errorf("%w; %v", err, derr)
		}
		return state, err
	}
	state.DiscardDir, state.DiscardBranch, state.DiscardBase = target, state.Branch, root
	if err == nil && state.Auto {
		realCwd, _ := filepath.Abs(cwd)
		if real, e := filepath.EvalSymlinks(realCwd); e == nil {
			realCwd = real
		}
		if rel, e := filepath.Rel(root, realCwd); e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			state.Cwd = filepath.Join(state.Dir, rel)
		}
	}
	if err == nil {
		state.Start, err = gitOutput(state.Dir, "rev-parse", "HEAD")
	}
	return state, err
}

func applyTaskWorktree(t *Task, state worktreeState) {
	if state.Dir == "" {
		return
	}
	t.Worktree, t.Branch, t.WorktreeBase, t.WorktreeAuto = state.Dir, state.Branch, state.Base, state.Auto
	t.WorktreeStart = state.Start
	t.Cwd = state.Dir
	if state.Cwd != "" {
		t.Cwd = state.Cwd
	}
}

func commitWorktree(dir, runID, name, summary string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("missing worktree directory")
	}
	if dirty, err := gitOutput(dir, "status", "--porcelain"); err != nil {
		return "", err
	} else if dirty != "" {
		if _, err := gitOutput(dir, "add", "-A"); err != nil {
			return "", err
		}
		if _, err := gitOutput(dir, "commit", "-m", commitSubject(summary), "-m", commitBody(runID, name)); err != nil {
			return "", err
		}
	}
	return gitOutput(dir, "rev-parse", "HEAD")
}

// entries adapts worker and task state without separate lifecycle implementations.
type worktreeEntry struct {
	Name, Cwd                 string
	Dir, Branch, Base, Commit *string
	Auto, Committed, Merged   *bool
	Worker                    *Worker
	Task                      *Task
	Busy                      bool
}

// Branch is set only for worktrees orch created with `git worktree add`, so it doubles
// as the ownership mark: entries without one are plain cwds that orch must never manage.
func worktreeEntries(r *Run) []worktreeEntry {
	var out []worktreeEntry
	for _, w := range r.Workers {
		if w != nil && w.Branch != "" {
			out = append(out, worktreeEntry{w.Name, w.Cwd, &w.Worktree, &w.Branch, &w.WorktreeBase, &w.Commit, &w.WorktreeAuto, &w.Committed, &w.Merged, w, nil, worktreeWorkerMayWrite(w)})
		}
	}
	for _, t := range r.Tasks {
		if t != nil && t.Branch != "" {
			out = append(out, worktreeEntry{t.ID, t.Cwd, &t.Worktree, &t.Branch, &t.WorktreeBase, &t.Commit, &t.WorktreeAuto, &t.Committed, &t.Merged, nil, t, func() bool { live, _ := taskWriterLive(r.ID, t); return live }()})
		}
	}
	return out
}

// finalWorkerStatus lists terminal worker outcomes.
var finalWorkerStatus = map[string]bool{"done": true, "failed": true, "partial": true, "blocked": true, "timeout": true, "lost": true, "closed": true}

// finishedWithoutPane reports a final worker with a recorded pane closure.
// Worktree removal still checks any retained terminal.
func finishedWithoutPane(w *Worker) bool {
	return w != nil && w.Pane == "" && !w.Closed.IsZero() && finalWorkerStatus[w.Status]
}

func worktreeWorkerMayWrite(w *Worker) bool {
	return (w.Pane != "" || w.Terminal != "") && w.Status != "closed" && w.Status != "lost"
}

// closeWorker can retain a terminal ID and the final outcome after clearing the pane.
func closedWorkerWorktreeMissing(w *Worker, dir string) bool {
	if w == nil || dir == "" || dir != w.Worktree || w.Pane != "" || w.Closed.IsZero() {
		return false
	}
	_, err := os.Lstat(dir)
	return errors.Is(err, os.ErrNotExist)
}

var (
	errWorktreeRetained = errors.New("worktree retained")
	errWorktreeWriter   = errors.New("writer live or unverified")
)

func verifyCheckoutRoot(dir string) error {
	for _, key := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_NAMESPACE", "GIT_GRAFT_FILE"} {
		if _, set := os.LookupEnv(key); set {
			return fmt.Errorf("%w: %s overrides Git checkout state", errWorktreeRetained, key)
		}
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil || !filepath.IsAbs(dir) || dir != real {
		return fmt.Errorf("%w: checkout path is missing, invalid or symlinked: %q", errWorktreeRetained, dir)
	}
	root, err := gitOutput(dir, "rev-parse", "--show-toplevel")
	if err != nil || root != dir {
		return fmt.Errorf("%w: path is not the Git checkout root: %q", errWorktreeRetained, dir)
	}
	return nil
}

func worktreeRegistration(base, dir string) (string, error) {
	return findWorktreeRegistration(base, "worktree "+dir)
}

func findWorktreeRegistration(base, field string) (string, error) {
	list, err := gitOutput(base, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", err
	}
	var found string
	for _, entry := range strings.Split(list, "\x00\x00") {
		if contains1(strings.Split(entry, "\x00"), field) {
			if found != "" {
				return "", fmt.Errorf("%w: ambiguous worktree registration for %q", errWorktreeRetained, field)
			}
			found = entry
		}
	}
	return found, nil
}

func verifyWorktreeCheckout(e worktreeEntry, registration string) error {
	dir, branch := *e.Dir, "refs/heads/"+*e.Branch
	if dir == *e.Base || registration == "" {
		return fmt.Errorf("%w: path is not a linked worktree of the source checkout", errWorktreeRetained)
	}
	if err := verifyCheckoutRoot(dir); err != nil {
		return err
	}
	gitFile := filepath.Join(dir, ".git")
	info, err := os.Lstat(gitFile)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: missing or replaced linked worktree .git file", errWorktreeRetained)
	}
	common, err := gitOutput(*e.Base, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	actualCommon, err := gitOutput(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || actualCommon != common {
		return fmt.Errorf("%w: linked worktree belongs to a different repository", errWorktreeRetained)
	}
	gitDir, err := gitOutput(dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	realGitDir, err := filepath.EvalSymlinks(gitDir)
	if err != nil || realGitDir != gitDir || filepath.Dir(gitDir) != filepath.Join(common, "worktrees") {
		return fmt.Errorf("%w: invalid or symlinked linked worktree Git directory", errWorktreeRetained)
	}
	link, err := os.ReadFile(filepath.Join(gitDir, "gitdir"))
	if err != nil {
		return fmt.Errorf("%w: cannot verify linked worktree registration: %v", errWorktreeRetained, err)
	}
	target := strings.TrimSuffix(string(link), "\n")
	if !filepath.IsAbs(target) {
		target = filepath.Join(gitDir, target)
	}
	if target != gitFile {
		return fmt.Errorf("%w: linked worktree registration points to another checkout", errWorktreeRetained)
	}
	actual, err := gitOutput(dir, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || actual != branch || !contains1(strings.Split(registration, "\x00"), "branch "+branch) {
		return fmt.Errorf("%w: branch mismatch (expected %q, found %q)", errWorktreeRetained, branch, actual)
	}
	return nil
}

func requireWorktreeAncestor(base, rev, sourceBranch string) error {
	_, err := gitOutput(base, "--no-replace-objects", "merge-base", "--is-ancestor", rev, sourceBranch)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return fmt.Errorf("%w: HEAD is not merged into the source checkout", errWorktreeRetained)
	}
	return err
}

func verifyWorktreeContents(dir string) error {
	// Status can hide tracked changes on these index entries.
	index, err := gitOutput(dir, "ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(index, "\x00") {
		if entry != "" && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') {
			return fmt.Errorf("%w: index flags can hide tracked changes", errWorktreeRetained)
		}
	}
	status, err := gitOutput(dir, "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false",
		"status", "--porcelain=v1", "-z", "--ignore-submodules=none", "--untracked-files=all", "--ignored=matching")
	if err != nil {
		return err
	}
	allowed := []string{"node_modules", ".next", ".nuxt", ".svelte-kit", ".turbo", ".cache", ".build", "build", "dist", "target", "__pycache__"}
	for _, entry := range strings.Split(strings.TrimSuffix(status, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		if !strings.HasPrefix(entry, "!! ") {
			return fmt.Errorf("%w: tracked or untracked changes", errWorktreeRetained)
		}
		path := strings.TrimPrefix(entry, "!! ")
		name, directory := strings.CutSuffix(path, "/")
		if directory && contains1(allowed, name) {
			root := filepath.Join(dir, name)
			info, err := os.Lstat(root)
			if err == nil && info.IsDir() {
				err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
					if err != nil {
						return err
					}
					name := entry.Name()
					if name == ".git" || name == ".env" || strings.HasPrefix(name, ".env.") {
						rel, _ := filepath.Rel(dir, path)
						return fmt.Errorf("protected content %q", rel)
					}
					return nil
				})
				if err != nil {
					return fmt.Errorf("%w: cannot discard ignored directory %q: %v", errWorktreeRetained, name, err)
				}
				continue
			}
		}
		return fmt.Errorf("%w: ignored content %q", errWorktreeRetained, path)
	}
	return nil
}

func recordedBranchExists(base, ref string) (bool, error) {
	refs, err := gitOutput(base, "for-each-ref", "--format=%(refname)", ref)
	return err == nil && contains1(strings.Split(refs, "\n"), ref), err
}

func removeWorktree(runID string, e worktreeEntry, out io.Writer, writerCheck func(string) error) error {
	// A closed, finished worker may keep its terminal ID; writerCheck probes it below.
	probed := e.Busy && finishedWithoutPane(e.Worker)
	if e.Busy && !probed && !closedWorkerWorktreeMissing(e.Worker, *e.Dir) {
		return errWorktreeWriter
	}
	if probed && *e.Dir == "" {
		// A branch-only entry has no checkout to probe; ask about the worker's terminal.
		if err := writerCheck(workerProbeKey(runID, e.Worker.Name)); err != nil {
			return err
		}
	}
	if e.Task != nil && cleanupTaskWriterLive(runID, e.Task) {
		return fmt.Errorf("%w (%s/%s)", errWorktreeWriter, runID, e.Task.ID)
	}
	base, dir, branch := *e.Base, *e.Dir, *e.Branch
	if err := verifyCheckoutRoot(base); err != nil {
		return err
	}
	if !worktreeRootAllowed(base) {
		return fmt.Errorf("%w: source checkout is outside the allowed root", errWorktreeRetained)
	}
	ref := "refs/heads/" + branch
	branchExists, err := recordedBranchExists(base, ref)
	if err != nil {
		return err
	}
	if dir == "" && !branchExists {
		return nil
	}
	// A branch-only record has no checkout to corroborate ownership.
	if dir == "" && !strings.HasPrefix(branch, "orch/") {
		return fmt.Errorf("%w: cannot verify ownership of the recorded branch", errWorktreeRetained)
	}
	sourceBranch, err := gitOutput(base, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || !strings.HasPrefix(sourceBranch, "refs/heads/") {
		return fmt.Errorf("%w: source HEAD is detached or its branch cannot be verified", errWorktreeRetained)
	}
	if branchExists {
		if err := requireWorktreeAncestor(base, ref, sourceBranch); err != nil {
			return err
		}
	}
	var registration string
	recovered := dir == ""
	if recovered {
		// Legacy records can lack a path.
		registration, err = findWorktreeRegistration(base, "branch "+ref)
		if registration != "" {
			path, _, _ := strings.Cut(registration, "\x00")
			dir = strings.TrimPrefix(path, "worktree ")
			rel, relErr := filepath.Rel(dir, e.Cwd)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("%w: branch is registered outside the recorded checkout", errWorktreeRetained)
			}
		}
	} else {
		registration, err = worktreeRegistration(base, dir)
	}
	if err != nil {
		return err
	}
	if err := writerCheck(dir); err != nil {
		return err
	}
	if dir != "" {
		_, statErr := os.Lstat(dir)
		if errors.Is(statErr, os.ErrNotExist) {
			if registration == "" && branchExists && !strings.HasPrefix(branch, "orch/") {
				// An absent, unregistered legacy path needs only bookkeeping.
				*e.Dir, *e.Merged = "", false
				return nil
			}
			if err := verifyMissingWorktreePath(dir); err != nil {
				return err
			}
			if registration != "" && !contains1(strings.Split(registration, "\x00"), "branch "+ref) {
				return fmt.Errorf("%w: missing checkout registration has a branch mismatch", errWorktreeRetained)
			}
		} else {
			if e.Busy && !probed {
				return errWorktreeWriter
			}
			if probed {
				// The first probe may have skipped a then-missing checkout.
				if err := writerCheck(dir); err != nil {
					return err
				}
			}
			if recovered {
				return fmt.Errorf("%w: branch is still registered to a checkout at %q", errWorktreeRetained, dir)
			}
			if err := verifyWorktreeCheckout(e, registration); err != nil {
				return err
			}
			head, err := gitOutput(dir, "rev-parse", "--verify", "HEAD")
			if err != nil {
				return err
			}
			if err := requireWorktreeAncestor(base, head, sourceBranch); err != nil {
				return err
			}
			if err := verifyWorktreeContents(dir); err != nil {
				return err
			}
		}
		if registration != "" {
			if _, err := gitOutput(base, "worktree", "remove", "--", dir); err != nil {
				return err
			}
			fmt.Fprintf(out, "removed: %s\n", dir)
		}
		*e.Dir, *e.Merged = "", true
	}
	if branchExists {
		if _, err := gitOutput(base, "branch", "-d", "--", branch); err != nil {
			return err
		}
		*e.Merged = true
	}
	return nil
}

// Check the nearest existing parent too: a missing path can sit under a symlink.
func verifyMissingWorktreePath(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return fmt.Errorf("%w: invalid checkout path %q", errWorktreeRetained, dir)
	}
	for parent := filepath.Dir(dir); ; parent = filepath.Dir(parent) {
		if _, err := os.Lstat(parent); errors.Is(err, os.ErrNotExist) {
			continue
		}
		real, err := filepath.EvalSymlinks(parent)
		if err != nil || real != parent {
			return fmt.Errorf("%w: missing checkout has an invalid or symlinked parent %q", errWorktreeRetained, parent)
		}
		return nil
	}
}

func cleanupWriterRuns() ([]*Run, error) {
	entries, err := os.ReadDir(runsDir())
	if err != nil {
		return nil, err
	}
	var runs []*Run
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id := entry.Name()
		r, err := loadRun(id)
		if err != nil || r.ID != id {
			return nil, fmt.Errorf("cannot verify writer state for run %q", id)
		}
		runs = append(runs, r)
	}
	return runs, nil
}

// Disk GC has no pane access. A recorded pane with no confirmed close stays busy.
func cleanupWriterCheck(runs []*Run, checkPanes bool) func(string) error {
	liveness := &paneLiveness{seen: map[string]bool{}}
	inside := func(dir, cwd string) bool {
		if cwd == "" {
			return false
		}
		rel, err := filepath.Rel(dir, cwd)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) || within(dir, cwd)
	}
	return func(dir string) error {
		if dir == "" {
			return nil
		}
		if runID, name, ok := parseWorkerProbeKey(dir); ok {
			return probeClosedWorker(runs, runID, name, checkPanes, liveness)
		}
		for _, r := range runs {
			for _, w := range r.Workers {
				if w == nil || !worktreeWorkerMayWrite(w) ||
					!inside(dir, w.Cwd) && !inside(dir, w.Worktree) || closedWorkerWorktreeMissing(w, dir) {
					continue
				}
				if !checkPanes || w.Pane == "" && runBackend(r) != "app" {
					return fmt.Errorf("%w (%s/%s)", errWorktreeWriter, r.ID, w.Name)
				}
				if live, _ := liveness.paneWriterLive(r, w); live {
					return fmt.Errorf("%w (%s/%s)", errWorktreeWriter, r.ID, w.Name)
				}
			}
			for _, t := range r.Tasks {
				if t != nil && (inside(dir, t.Cwd) || inside(dir, t.Worktree)) {
					if cleanupTaskWriterLive(r.ID, t) {
						return fmt.Errorf("%w (%s/%s)", errWorktreeWriter, r.ID, t.ID)
					}
				}
			}
		}
		return nil
	}
}

const workerProbePrefix = "\x00worker\x00"

// workerProbeKey asks a writer check about a worker's retained terminal
// instead of a checkout path. A check that cannot probe must refuse it.
func workerProbeKey(runID, name string) string {
	return workerProbePrefix + runID + "\x00" + name
}

func parseWorkerProbeKey(key string) (runID, name string, ok bool) {
	rest, ok := strings.CutPrefix(key, workerProbePrefix)
	if !ok {
		return "", "", false
	}
	runID, name, ok = strings.Cut(rest, "\x00")
	return runID, name, ok
}

// probeClosedWorker fails closed unless a finished worker's terminal is
// confirmed gone. Disk GC has no pane access.
func probeClosedWorker(runs []*Run, runID, name string, checkPanes bool, liveness *paneLiveness) error {
	refused := fmt.Errorf("%w (%s/%s)", errWorktreeWriter, runID, name)
	if !checkPanes {
		return refused
	}
	for _, r := range runs {
		if r.ID != runID {
			continue
		}
		for _, w := range r.Workers {
			if w == nil || w.Name != name {
				continue
			}
			if !finishedWithoutPane(w) {
				return refused
			}
			if runBackend(r) != "app" && w.Terminal == "" {
				return nil
			}
			if live, _ := liveness.paneWriterLive(r, w); live {
				return refused
			}
			return nil
		}
	}
	return refused
}

func cleanupTaskWriterLive(runID string, t *Task) bool {
	current, err := readCleanupTask(runID, t)
	// A terminal task may still have child processes. Its runner PID alone
	// can belong to the finishing orch process or have been recycled.
	return err != nil || current.Pgid > 0 && groupAlive(current.Pgid) ||
		!finishedCleanupTask(current) && taskDead(current) == ""
}

func finishedCleanupTask(t *Task) bool {
	return contains1([]string{"done", "failed", "timeout"}, t.Status)
}

func readCleanupTask(runID string, recorded *Task) (*Task, error) {
	dir := taskPath(runID, recorded.ID)
	home, err := resolvedOrchHome()
	if err != nil {
		return nil, err
	}
	path, err := prunePath(home, filepath.Join(dir, "task.json"))
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("invalid task.json: %q", path)
	}
	current, err := readTask(runID, recorded.ID)
	if err != nil {
		return nil, err
	}
	if current.ID != recorded.ID || current.Run != runID || current.Dir != dir ||
		recorded.Run != runID || recorded.Dir != dir || current.Branch != recorded.Branch ||
		current.WorktreeBase != recorded.WorktreeBase || current.WorktreeAuto != recorded.WorktreeAuto ||
		current.Cwd != recorded.Cwd || current.Status == "" || current.Pid < 0 || current.Pgid < 0 {
		return nil, fmt.Errorf("inconsistent task.json for %s/%s", runID, recorded.ID)
	}
	if current.Worktree != recorded.Worktree {
		// A prior cleanup may have saved task.json before saving run.json.
		_, err := os.Lstat(recorded.Worktree)
		if current.Worktree != "" || recorded.Worktree == "" || !os.IsNotExist(err) {
			return nil, fmt.Errorf("inconsistent task.json worktree for %s/%s", runID, recorded.ID)
		}
	}
	return current, nil
}

// Preserve the live task record when persisting bookkeeping from a run snapshot.
func patchTaskWorktree(runID string, recorded *Task, dir string, merged bool) error {
	taskEdit.Lock()
	defer taskEdit.Unlock()
	current, err := readCleanupTask(runID, recorded)
	if err != nil {
		return err
	}
	current.Worktree, current.Merged = dir, merged
	if err := writeTask(current); err != nil {
		return err
	}
	*recorded = *current
	return nil
}

func mergeOne(base, branch string) (string, error) {
	if _, err := gitOutput(base, "symbolic-ref", "--quiet", "HEAD"); err != nil {
		return "", fmt.Errorf("source checkout must have a current branch: %w", err)
	}
	if _, err := gitOutput(base, "rev-parse", "--verify", "MERGE_HEAD"); err == nil {
		return "", fmt.Errorf("merge already in progress in %s", base)
	}
	touched, err := gitOutput(base, "diff", "--name-only", "-z", "HEAD..."+branch)
	if err != nil {
		return "", err
	}
	dirty, err := gitOutput(base, "status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	set := map[string]bool{}
	for _, p := range strings.Split(touched, "\x00") {
		if p != "" {
			set[p] = true
		}
	}
	var overlap []string
	parts := strings.Split(dirty, "\x00")
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		if len(p) < 4 {
			continue
		}
		if set[p[3:]] {
			overlap = append(overlap, p[3:])
		}
		if p[0] == 'R' || p[0] == 'C' || p[1] == 'R' || p[1] == 'C' {
			i++
			if i < len(parts) && set[parts[i]] {
				overlap = append(overlap, parts[i])
			}
		}
	}
	if len(overlap) > 0 {
		return "", fmt.Errorf("dirty files overlap branch %s: %s", branch, strings.Join(overlap, ", "))
	}
	if _, err := gitOutput(base, "merge", "--no-ff", "-m", "chore: merge "+branch, branch); err != nil {
		if _, active := gitOutput(base, "rev-parse", "--verify", "MERGE_HEAD"); active == nil {
			if _, abortErr := gitOutput(base, "merge", "--abort"); abortErr != nil {
				return "", fmt.Errorf("branch %s conflicted: %v; abort failed: %w", branch, err, abortErr)
			}
		}
		return "", fmt.Errorf("branch %s merge failed (worktree kept): %w", branch, err)
	}
	return gitOutput(base, "rev-parse", "HEAD")
}

func mergeWorktrees(runID string, names []string, test string, keep, force bool, out, stderr io.Writer) error {
	// Serialize integrations with spawn/do admission across Heads.
	unlock, err := lockHead("writers")
	if err != nil {
		return err
	}
	defer unlock()
	r, err := loadRun(runID)
	if err != nil {
		return err
	}
	if err := ownRun(r); err != nil {
		return err
	}
	wanted := map[string]bool{}
	for _, name := range names {
		wanted[name] = true
	}
	var selected []worktreeEntry
	for _, e := range worktreeEntries(r) {
		if *e.Branch != "" && *e.Committed && (len(names) == 0 || wanted[e.Name]) {
			w := e.Worker
			if w != nil && w.Pane == "" && finalWorkerStatus[w.Status] && w.Closed.IsZero() {
				return fmt.Errorf("%s: worker has no recorded closure; run orch close %s before merging", e.Name, e.Name)
			}
			if (e.Busy || w != nil && w.Pane != "") && !finishedWithoutPane(w) {
				return fmt.Errorf("%s: writer is still live; collect it before merging", e.Name)
			}
			if *e.Base == "" {
				return fmt.Errorf("%s: missing source checkout", e.Name)
			}
			selected = append(selected, e)
			delete(wanted, e.Name)
		}
	}
	if len(wanted) > 0 {
		return fmt.Errorf("no committed worktree for: %s", strings.Join(names, ", "))
	}
	if len(selected) == 0 {
		return fmt.Errorf("no committed worktrees to merge")
	}
	if !force {
		if err := refuseLiveWriters(runID, selected); err != nil {
			return err
		}
	}
	for _, e := range selected {
		// A retained branch may need integrating again after the source switches branches.
		_, ancestorErr := gitOutput(*e.Base, "merge-base", "--is-ancestor", *e.Branch, "HEAD")
		if !*e.Merged || *e.Dir != "" && ancestorErr != nil {
			hash, err := mergeOne(*e.Base, *e.Branch)
			if err != nil {
				return err
			}
			baseBranch, err := gitOutput(*e.Base, "symbolic-ref", "--short", "HEAD")
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "merged: %s -> %s (%s)\n", *e.Branch, baseBranch, hash)
			if err := withRun(runID, func(current *Run) error {
				current.event("merged %s into %s (%s)", *e.Branch, *e.Base, hash)
				return nil
			}); err != nil {
				return err
			}
		}
	}
	if test != "" {
		seen := map[string]bool{}
		for _, e := range selected {
			if seen[*e.Base] {
				continue
			}
			seen[*e.Base] = true
			if testCommandForRun(runID, test, *e.Base, 40, 1800000, false, out, stderr) != 0 {
				return fmt.Errorf("integration test failed; all worktrees kept")
			}
		}
	}
	for _, e := range selected {
		*e.Merged = true
		if err := updateWorktreeEntry(runID, e); err != nil {
			return err
		}
	}
	if !keep {
		runs, err := cleanupWriterRuns()
		if err != nil {
			return err
		}
		checkWriter := cleanupWriterCheck(runs, true)
		for _, e := range selected {
			err := removeWorktree(runID, e, out, checkWriter)
			if saveErr := updateWorktreeEntry(runID, e); saveErr != nil {
				return saveErr
			}
			if err != nil {
				return fmt.Errorf("cleanup kept %s: %w", e.Name, err)
			}
		}
	}
	return nil
}

// refuseLiveWriters stops a merge from moving HEAD under a writer still working in the
// source checkout: that writer's scope check would see the merged files as its own changes.
func refuseLiveWriters(runID string, selected []worktreeEntry) error {
	mine := map[string]bool{}
	for _, e := range selected {
		mine[e.Name] = true
	}
	for _, e := range selected {
		writers := liveWritersIn(*e.Base, func(ref writerRef) bool { return ref.Run == runID && mine[ref.Name] })
		if len(writers) == 0 {
			continue
		}
		var names []string
		for _, ref := range writers {
			names = append(names, ref.Run+"/"+ref.Name+unverifiedMark(ref))
		}
		return fmt.Errorf("%s: source checkout %s has live writer(s) %s; collect them first or pass --force", e.Name, *e.Base, strings.Join(names, ","))
	}
	return nil
}

// Persist only the integration fields: orch test may have appended another task meanwhile.
func updateWorktreeEntry(runID string, source worktreeEntry) error {
	return withRun(runID, func(r *Run) error {
		for _, e := range worktreeEntries(r) {
			if e.Name == source.Name && (e.Task == nil) == (source.Task == nil) {
				if e.Task != nil {
					if *e.Branch != *source.Branch || *e.Base != *source.Base || *e.Auto != *source.Auto || e.Cwd != source.Cwd {
						return fmt.Errorf("worktree entry %s changed ownership", source.Name)
					}
					if err := patchTaskWorktree(runID, e.Task, *source.Dir, *source.Merged); err != nil {
						return err
					}
				} else {
					*e.Dir, *e.Merged = *source.Dir, *source.Merged
				}
				r.event("worktree %s merged=%t path=%s", e.Name, *e.Merged, *e.Dir)
				return nil
			}
		}
		return fmt.Errorf("worktree entry %s disappeared", source.Name)
	})
}

func cleanupRunWorktrees(r *Run, gcMode bool) []string {
	notes, _ := cleanupRunWorktreesChecked(r, gcMode)
	return notes
}
func cleanupRunWorktreesChecked(r *Run, gcMode bool) ([]string, error) {
	unlock, err := lockHead("writers")
	if err != nil {
		return []string{err.Error()}, err
	}
	defer unlock()
	fresh, err := loadRun(r.ID)
	if err != nil {
		return []string{err.Error()}, err
	}
	var checkWriter func(string) error
	check := func(dir string) error {
		if checkWriter == nil {
			runs, err := cleanupWriterRuns()
			if err != nil {
				return err
			}
			checkWriter = cleanupWriterCheck(runs, true)
		}
		return checkWriter(dir)
	}
	return cleanupWorktreeEntries(fresh, gcMode, check, func(e worktreeEntry, _ *Task) error {
		return updateWorktreeEntry(r.ID, e)
	})
}

func cleanupWorktreeEntries(r *Run, autoOnly bool, checkWriter func(string) error, persist func(worktreeEntry, *Task) error) ([]string, error) {
	var report []string
	var cleanupErr error
	if autoOnly && r.Status != "closed" {
		return nil, nil
	}
	for _, e := range worktreeEntries(r) {
		dir, merged := *e.Dir, *e.Merged
		if autoOnly && !*e.Auto {
			continue
		}
		var originalTask Task
		if e.Task != nil {
			originalTask = *e.Task
		}
		var out strings.Builder
		err := removeWorktree(r.ID, e, &out, checkWriter)
		if out.Len() > 0 {
			report = append(report, strings.TrimSpace(out.String()))
		}
		if err != nil {
			if *e.Dir == "" {
				report = append(report, fmt.Sprintf("branch remains: %s (%v)", *e.Branch, err))
			} else {
				report = append(report, fmt.Sprintf("worktree remains: %s (branch %s, %v)", dir, *e.Branch, err))
			}
			switch {
			case errors.Is(err, errWorktreeWriter):
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("worktree cleanup deferred: %s; inspect runs/%s task.json and process/pane liveness, restore missing/corrupt task state from backup: %w", dir, r.ID, err))
			case !errors.Is(err, errWorktreeRetained):
				cleanupErr = errors.Join(cleanupErr, err)
			}
		}
		if dir != *e.Dir || merged != *e.Merged {
			if err := persist(e, &originalTask); err != nil {
				*e.Dir, *e.Merged = dir, merged
				cleanupErr = errors.Join(cleanupErr, err)
				report = append(report, err.Error())
			}
		}
	}
	return report, cleanupErr
}
