package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The recall cache keeps, per normalised query, each run's matching summaries together with the
// file signatures they were derived from. A later call reuses a run only when every signature
// still matches, so stale data is never returned; any doubt falls back to a fresh scan.

const (
	recallCacheVersion = 1
	recallCacheSlots   = 8
	recallCacheMaxSize = 64 << 20
	recallMaxRoots     = 256
)

// recallRacyWindow: files changed this recently are not trusted, because a same-size rewrite in
// the same timestamp tick would keep an identical signature.
var recallRacyWindow = time.Second

var (
	recallReadFile  = os.ReadFile
	recallCacheOff  bool           // tests compute uncached oracles with it
	recallNativeSig = recallSysSig // tests replace it to exercise the portable path
)

// recallPortableSig describes a file from os.FileInfo alone (type, size, mtime). It cannot prove a
// file unchanged, so it is used only when the cache is off and plain scans need file type and time.
func recallPortableSig(fi os.FileInfo) recallSig {
	m := fi.Mode()
	mode := uint32(m.Perm())
	switch {
	case m.IsRegular():
		mode |= recallIFREG
	case m.IsDir():
		mode |= recallIFDIR
	case m&os.ModeSymlink != 0:
		mode |= recallIFLNK
	default:
		mode |= recallIFOTH
	}
	return recallSig{Mode: mode, Size: fi.Size(), Mtime: fi.ModTime().UnixNano()}
}

// recallFileSig prefers the native signature; without it a plain scan falls back to the portable one.
func recallFileSig(fi os.FileInfo) (recallSig, bool) {
	if s, ok := recallNativeSig(fi); ok {
		return s, true
	}
	if !recallCacheSupported || recallCacheOff {
		return recallPortableSig(fi), true
	}
	return recallSig{}, false
}

type recallSig struct {
	Missing bool       `json:"m,omitempty"`
	Dev     uint64     `json:"d,omitempty"`
	Ino     uint64     `json:"i,omitempty"`
	Mode    uint32     `json:"o,omitempty"`
	Uid     uint32     `json:"u,omitempty"`
	Gid     uint32     `json:"g,omitempty"`
	Size    int64      `json:"s,omitempty"`
	Mtime   int64      `json:"t,omitempty"`
	Ctime   int64      `json:"c,omitempty"`
	Target  *recallSig `json:"l,omitempty"`
	ModNs   int64      `json:"n,omitempty"`
}

func (a recallSig) equal(b recallSig) bool {
	ta, tb := a.Target, b.Target
	a.Target, b.Target = nil, nil
	if a != b || (ta == nil) != (tb == nil) {
		return false
	}
	return ta == nil || ta.equal(*tb)
}

func (s recallSig) final() recallSig {
	if s.Target != nil {
		return *s.Target
	}
	return s
}

func (s recallSig) racy(start time.Time) bool {
	limit := start.Add(-recallRacyWindow).UnixNano()
	f := s.final()
	return !s.Missing && (s.Mtime >= limit || s.Ctime >= limit || (!f.Missing && (f.Mtime >= limit || f.Ctime >= limit)))
}

// recallStat returns the lstat signature of p and, for a symlink, the signature of its target.
func recallStat(p string) (recallSig, error) {
	fi, err := os.Lstat(p)
	if os.IsNotExist(err) {
		return recallSig{Missing: true}, nil
	}
	if err != nil {
		return recallSig{}, err
	}
	s, ok := recallFileSig(fi)
	if !ok {
		return recallSig{}, os.ErrInvalid
	}
	s.ModNs = fi.ModTime().UnixNano()
	if fi.Mode()&os.ModeSymlink != 0 {
		ti, err := os.Stat(p)
		t := recallSig{Missing: true}
		if err == nil {
			if t, ok = recallFileSig(ti); !ok {
				return recallSig{}, os.ErrInvalid
			}
			t.ModNs = ti.ModTime().UnixNano()
		} else if !os.IsNotExist(err) {
			return recallSig{}, err
		}
		s.Target = &t
	}
	return s, nil
}

type recallRecorder struct {
	start time.Time
	ok    bool
	deps  map[string]recallSig
	globs map[string][]string
}

func newRecallRecorder(start time.Time) *recallRecorder {
	return &recallRecorder{start: start, ok: true, deps: map[string]recallSig{}, globs: map[string][]string{}}
}

func (r *recallRecorder) dep(p string) (recallSig, bool) {
	s, err := recallStat(p)
	if err != nil {
		r.ok = false
		return s, false
	}
	if s.racy(r.start) {
		r.ok = false
	}
	r.deps[p] = s
	return s, true
}

// read returns the contents of a regular file, recording its signature. A change observed during
// the read keeps the content for this call but marks the run uncacheable.
func (r *recallRecorder) read(p string) ([]byte, bool) {
	s1, ok := r.dep(p)
	if !ok || s1.final().Missing || !s1.final().isType(recallIFREG) {
		return nil, false
	}
	b, err := recallReadFile(p)
	s2, ok := r.dep(p)
	if err != nil {
		if !os.IsNotExist(err) {
			r.ok = false
		}
		return nil, false
	}
	if !ok || s2.final().Missing {
		return nil, false
	}
	if !s1.equal(s2) {
		r.ok = false
	}
	return b, true
}

const (
	recallIFMT  = 0o170000
	recallIFREG = 0o100000
	recallIFDIR = 0o040000
	recallIFLNK = 0o120000
	recallIFOTH = 0o010000 // any other non-regular type
)

func (s recallSig) isType(t uint32) bool { return !s.Missing && s.Mode&recallIFMT == t }

func (r *recallRecorder) modTime(p string) int64 { return r.deps[p].final().ModNs }

func (r *recallRecorder) glob(base, pattern, child string) []string {
	r.dep(base)
	full := filepath.Join(base, pattern, child)
	m, _ := filepath.Glob(full)
	sort.Strings(m)
	r.globs[full] = m
	return m
}

// recallRelKeys stores run-local paths relative to the run directory to keep the cache small.
// Paths outside the run keep their absolute form, which recallInside rejects on reuse.
func recallRelKeys[V any](dir string, m map[string]V) map[string]V {
	out := make(map[string]V, len(m))
	for p, v := range m {
		if rel, err := filepath.Rel(dir, p); err == nil && recallInside(rel) {
			p = rel
		}
		out[p] = v
	}
	return out
}

func recallInside(rel string) bool {
	return rel != "" && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

type recallCachedHit struct {
	Path          string   `json:"path"`
	Kind          string   `json:"kind"`
	Roots         []string `json:"roots"`
	Date          int64    `json:"date"`
	MatchingLines int      `json:"matching_lines"`
	Lines         []string `json:"lines"`
}

type recallRunEntry struct {
	Deps  map[string]recallSig `json:"deps"`
	Globs map[string][]string  `json:"globs"`
	Hits  []recallCachedHit    `json:"hits"`
}

// recallRootEntry: Deps must match exactly, Ident only by identity (these entries change during
// ordinary Git use), Kind only by file type.
type recallRootEntry struct {
	Root  string               `json:"root"`
	Real  string               `json:"real"`
	Deps  map[string]recallSig `json:"deps"`
	Ident map[string]recallSig `json:"ident,omitempty"`
	Kind  map[string]recallSig `json:"kind,omitempty"`
}

type recallCacheFile struct {
	Version int                         `json:"version"`
	Query   string                      `json:"query"`
	Env     string                      `json:"env"`
	Runs    map[string]*recallRunEntry  `json:"runs"`
	Roots   map[string]*recallRootEntry `json:"roots"`
}

// recallCache is nil when caching is disabled; every method then degrades to a plain scan.
type recallCache struct {
	dir, path string
	start     time.Time
	data      recallCacheFile
	seen      map[string]bool
	dirty     bool
	scopeOK   bool
}

func recallCacheDir() string { return filepath.Join(orchHome(), "cache", "recall") }

// recallSafeDir reports whether p is absent or a real directory owned by us and not writable by others.
func recallSafeDir(p string) bool {
	fi, err := os.Lstat(p)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil || !fi.IsDir() {
		return false
	}
	s, ok := recallSysSig(fi)
	return ok && int(s.Uid) == os.Getuid() && fi.Mode().Perm()&0022 == 0
}

func recallEnvKey() (string, bool) {
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR"} {
		if os.Getenv(k) != "" {
			return "", false
		}
	}
	h := sha256.New()
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") || strings.HasPrefix(kv, "PATH=") || strings.HasPrefix(kv, "HOME=") ||
			strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			h.Write([]byte(kv + "\x00"))
		}
	}
	home, _ := os.UserHomeDir()
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		xdg = filepath.Join(home, ".config")
	}
	for _, p := range []string{filepath.Join(home, ".gitconfig"), filepath.Join(xdg, "git", "config"), "/etc/gitconfig"} {
		s, err := recallStat(p)
		if err != nil {
			return "", false
		}
		b, _ := json.Marshal(s)
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

func recallLoadCache(terms []string) *recallCache {
	if !recallCacheSupported || recallCacheOff {
		return nil
	}
	dir := recallCacheDir()
	if !recallSafeDir(filepath.Dir(dir)) || !recallSafeDir(dir) {
		return nil
	}
	query := strings.Join(terms, "\x00")
	sum := sha256.Sum256([]byte(query))
	c := &recallCache{dir: dir, path: filepath.Join(dir, "q-"+hex.EncodeToString(sum[:16])+".json"),
		start: time.Now(), seen: map[string]bool{}}
	env, scopeOK := recallEnvKey()
	c.scopeOK = scopeOK
	var data recallCacheFile
	if b, ok := recallReadCacheFile(c.path); ok && json.Unmarshal(b, &data) == nil &&
		data.Version == recallCacheVersion && data.Query == query {
		c.data = data
	} else {
		c.dirty = true
	}
	c.data.Version, c.data.Query = recallCacheVersion, query
	if c.data.Runs == nil {
		c.data.Runs = map[string]*recallRunEntry{}
	}
	if c.data.Roots == nil || c.data.Env != env || !scopeOK {
		if len(c.data.Roots) > 0 {
			c.dirty = true
		}
		c.data.Roots = map[string]*recallRootEntry{}
	}
	if c.data.Env != env {
		c.dirty = true
	}
	c.data.Env = env
	return c
}

func recallReadCacheFile(p string) ([]byte, bool) {
	f, err := os.OpenFile(p, os.O_RDONLY|recallReadFlags, 0)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > recallCacheMaxSize {
		return nil, false
	}
	if s, ok := recallSysSig(fi); !ok || int(s.Uid) != os.Getuid() {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, recallCacheMaxSize+1))
	return b, err == nil && len(b) <= recallCacheMaxSize
}

// run returns the cached entry for a run when all of its recorded dependencies are unchanged.
func (c *recallCache) run(name, dir string) *recallRunEntry {
	if c == nil {
		return nil
	}
	e := c.data.Runs[name]
	if e == nil {
		return nil
	}
	c.seen[name] = true
	for pattern, want := range e.Globs {
		if !recallInside(pattern) {
			return nil
		}
		got, _ := filepath.Glob(filepath.Join(dir, pattern))
		sort.Strings(got)
		if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			return nil
		}
	}
	for rel, want := range e.Deps {
		if !recallInside(rel) {
			return nil
		}
		got, err := recallStat(filepath.Join(dir, rel))
		if err != nil || !got.equal(want) || got.racy(c.start) {
			return nil
		}
	}
	return e
}

func (c *recallCache) store(name string, e *recallRunEntry, ok bool) {
	if c == nil {
		return
	}
	if _, had := c.data.Runs[name]; had || ok {
		c.dirty = true
	}
	delete(c.data.Runs, name)
	if ok {
		c.data.Runs[name] = e
		c.seen[name] = true
	}
}

// prune drops runs that no longer exist.
func (c *recallCache) prune() {
	if c == nil {
		return
	}
	for name := range c.data.Runs {
		if !c.seen[name] {
			delete(c.data.Runs, name)
			c.dirty = true
		}
	}
}

// resolve maps p to its repository root like recallRepo, reusing a persisted answer only while the
// directory chain and .git entries it depends on are unchanged.
func (c *recallCache) resolve(p string) string {
	if c == nil || !c.scopeOK {
		return recallRepo(p)
	}
	if e := c.data.Roots[p]; e != nil {
		if real, err := recallRealDir(p); err == nil && real == e.Real && recallRootValid(e) {
			return e.Root
		}
		delete(c.data.Roots, p)
		c.dirty = true
	}
	root, err := cacheGit(p, "rev-parse", "--show-toplevel")
	if err != nil {
		a, _ := filepath.Abs(p)
		return filepath.Clean(a)
	}
	if e := recallRootDeps(p, root); e != nil && len(c.data.Roots) < recallMaxRoots {
		c.data.Roots[p] = e
		c.dirty = true
	}
	return root
}

func recallRealDir(p string) (string, error) {
	a, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(a)
}

// recallIdentity keeps only fields that change when an entry is replaced or re-owned; the
// repository root and its .git directory are modified by ordinary Git use.
func recallIdentity(s recallSig) recallSig {
	return recallSig{Missing: s.Missing, Dev: s.Dev, Ino: s.Ino, Mode: s.Mode, Uid: s.Uid, Gid: s.Gid}
}

func recallKind(s recallSig) recallSig {
	return recallSig{Missing: s.Missing, Mode: s.Mode & recallIFMT}
}

// recallGitConfigPlain reports whether a repository config is free of settings that move or
// redirect the work tree (core.worktree, extensions.worktreeConfig, includes, core.bare=true).
func recallGitConfigPlain(b []byte) bool {
	for _, line := range strings.Split(strings.ToLower(string(b)), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[include") {
			return false
		}
		key, val, _ := strings.Cut(line, "=")
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		if key == "worktree" || key == "worktreeconfig" || (key == "bare" && val != "false") {
			return false
		}
	}
	return true
}

// recallGitDirDeps records what makes root/.git a plain, self-contained repository. It returns false
// for gitfiles, linked worktrees, redirected or invalid layouts: those are always resolved by Git.
func recallGitDirDeps(e *recallRootEntry, gitDir string, start time.Time) bool {
	cfg := filepath.Join(gitDir, "config")
	cs, err := recallStat(cfg)
	if err != nil || !cs.isType(recallIFREG) || cs.racy(start) {
		return false
	}
	b, err := os.ReadFile(cfg)
	if err != nil || !recallGitConfigPlain(b) {
		return false
	}
	if cs2, err := recallStat(cfg); err != nil || !cs2.equal(cs) {
		return false
	}
	e.Deps[cfg] = cs
	for _, n := range []string{"commondir", "config.worktree"} {
		m, err := recallStat(filepath.Join(gitDir, n))
		if err != nil || !m.Missing {
			return false
		}
		e.Deps[filepath.Join(gitDir, n)] = m
	}
	head := filepath.Join(gitDir, "HEAD")
	hs, err := recallStat(head)
	if err != nil || !hs.isType(recallIFREG) || hs.racy(start) {
		return false
	}
	e.Deps[head] = hs
	for _, n := range []string{"objects", "refs"} {
		m, err := recallStat(filepath.Join(gitDir, n))
		if err != nil || !m.isType(recallIFDIR) {
			return false
		}
		e.Kind[filepath.Join(gitDir, n)] = recallKind(m)
	}
	return true
}

func recallRootDeps(p, root string) *recallRootEntry {
	real, err := recallRealDir(p)
	if err != nil || (real != root && !strings.HasPrefix(real, root+string(filepath.Separator))) {
		return nil
	}
	e := &recallRootEntry{Root: root, Real: real, Deps: map[string]recallSig{}, Ident: map[string]recallSig{},
		Kind: map[string]recallSig{}}
	for d := real; ; d = filepath.Dir(d) {
		s, err := recallStat(d)
		if err != nil || !s.isType(recallIFDIR) {
			return nil
		}
		g, err := recallStat(filepath.Join(d, ".git"))
		if err != nil {
			return nil
		}
		if d == root {
			if !g.isType(recallIFDIR) || !recallGitDirDeps(e, filepath.Join(d, ".git"), time.Now()) {
				return nil
			}
			e.Ident[d] = recallIdentity(s)
			e.Ident[filepath.Join(d, ".git")] = recallIdentity(g)
			return e
		}
		if !g.Missing {
			return nil
		}
		e.Deps[d], e.Deps[filepath.Join(d, ".git")] = s, g
		if filepath.Dir(d) == d {
			return nil
		}
	}
}

func recallRootValid(e *recallRootEntry) bool {
	for p, want := range e.Deps {
		if got, err := recallStat(p); err != nil || !got.equal(want) {
			return false
		}
	}
	for p, want := range e.Ident {
		if got, err := recallStat(p); err != nil || !recallIdentity(got).equal(want) {
			return false
		}
	}
	for p, want := range e.Kind {
		if got, err := recallStat(p); err != nil || !recallKind(got).equal(want) {
			return false
		}
	}
	return true
}

// save atomically replaces the slot when something changed. Failures are ignored: the cache is
// only an accelerator.
func (c *recallCache) save() {
	if c == nil || !c.dirty {
		return
	}
	if err := os.MkdirAll(c.dir, 0700); err != nil || !recallSafeDir(filepath.Dir(c.dir)) || !recallSafeDir(c.dir) {
		return
	}
	b, err := json.Marshal(c.data)
	if err != nil || len(b) > recallCacheMaxSize {
		return
	}
	f, err := os.CreateTemp(c.dir, ".tmp-*")
	if err != nil {
		return
	}
	tmp := f.Name()
	_, werr := f.Write(b)
	if cerr := f.Close(); werr != nil || cerr != nil || os.Chmod(tmp, 0600) != nil || os.Rename(tmp, c.path) != nil {
		os.Remove(tmp)
		return
	}
	recallEvict(c.dir)
}

// recallSlotName reports whether name is exactly a slot file written by recallLoadCache.
func recallSlotName(name string) bool {
	hexPart, ok := strings.CutSuffix(strings.TrimPrefix(name, "q-"), ".json")
	if !ok || !strings.HasPrefix(name, "q-") || len(hexPart) != 32 {
		return false
	}
	_, err := hex.DecodeString(hexPart)
	return err == nil && hexPart == strings.ToLower(hexPart)
}

func recallEvict(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type slot struct {
		path string
		mod  time.Time
	}
	slots := []slot{}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if s, ok := recallSysSig(info); !ok || int(s.Uid) != os.Getuid() {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if strings.HasPrefix(e.Name(), ".tmp-") && time.Since(info.ModTime()) > time.Hour {
			os.Remove(p)
		} else if recallSlotName(e.Name()) {
			slots = append(slots, slot{p, info.ModTime()})
		}
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].mod.After(slots[j].mod) })
	for _, s := range slots[min(len(slots), recallCacheSlots):] {
		os.Remove(s.path)
	}
}
