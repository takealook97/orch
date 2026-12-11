package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// headDirectEditAllowed implements the opt-in ORCH_HEAD_DIRECT_MAX_LINES switch:
// one small edit of one existing regular file inside the cwd's git work tree.
// Unset, zero or invalid values keep the switch off.
func headDirectEditAllowed(in hookInput) bool {
	limit, err := strconv.Atoi(strings.TrimSpace(envOrch("HEAD_DIRECT_MAX_LINES")))
	if err != nil || limit <= 0 {
		return false
	}
	var path string
	var changed int
	var ok bool
	switch tool := in.tool(); {
	case tool == "Edit" || tool == "MultiEdit":
		path, changed, ok = directClaudeEdit(in, tool == "MultiEdit")
	case goalPatchTool.MatchString(tool) || directShellPatchOnly(in.commandText()):
		path, changed, ok = directPatchEdit(in.commandText())
	}
	if !ok || changed > limit {
		return false
	}
	return directEditTarget(in.Cwd, path)
}

type directEdit struct {
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

func directClaudeEdit(in hookInput, multi bool) (string, int, bool) {
	raw := in.ToolInput
	if len(raw) == 0 && in.ToolCall != nil {
		raw = in.ToolCall.Args
	}
	var fields struct {
		FilePath string `json:"file_path"`
		directEdit
		Edits []directEdit `json:"edits"`
	}
	if json.Unmarshal(raw, &fields) != nil || fields.FilePath == "" {
		return "", 0, false
	}
	edits := []directEdit{fields.directEdit}
	if multi {
		edits = fields.Edits
	}
	if len(edits) == 0 {
		return "", 0, false
	}
	changed := 0
	for _, e := range edits {
		if e.ReplaceAll {
			return "", 0, false
		}
		changed += lineCount(e.OldString) + lineCount(e.NewString)
	}
	return fields.FilePath, changed, true
}

func lineCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(strings.TrimSuffix(s, "\n"), "\n") + 1
}

var directPatchOther = regexp.MustCompile(`(?m)^\*\*\* (?:Add File|Delete File|Move to):`)
var directPatchUpdate = regexp.MustCompile(`(?m)^\*\*\* Update File:[ \t]*(.+)$`)

func directPatchEdit(text string) (string, int, bool) {
	updates := directPatchUpdate.FindAllStringSubmatch(text, -1)
	if len(updates) != 1 || directPatchOther.MatchString(text) {
		return "", 0, false
	}
	changed := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			changed++
		}
	}
	return strings.TrimSpace(updates[0][1]), changed, true
}

// directShellPatchOnly accepts a shell command only when it is a single
// apply_patch heredoc invocation and nothing else.
func directShellPatchOnly(cmd string) bool {
	if !goalShellPatch.MatchString(cmd) {
		return false
	}
	cmd = strings.TrimSpace(cmd)
	return stripPatchHeredocs(cmd+"\n") != cmd+"\n" && strings.TrimSpace(stripPatchHeredocs(cmd+"\n")) == "apply_patch"
}

// directEditTarget requires an existing regular file (not a symlink) inside the
// git work tree that contains cwd. The path is resolved without lexical cleaning,
// so a symlinked parent followed by ".." cannot hide an escape.
func directEditTarget(cwd, path string) bool {
	if cwd == "" || path == "" {
		return false
	}
	if !filepath.IsAbs(path) {
		path = cwd + "/" + path
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	if rinfo, err := os.Lstat(resolved); err != nil || !rinfo.Mode().IsRegular() {
		return false
	}
	top := gitWorkTree(cwd)
	if top == "" {
		return false
	}
	rel, err := filepath.Rel(top, resolved)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func gitWorkTree(cwd string) string {
	dir, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return ""
	}
	for {
		if validGitMarker(filepath.Join(dir, ".git")) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// validGitMarker accepts a .git directory holding HEAD, or a .git file whose
// first line is "gitdir: <existing directory>".
func validGitMarker(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	if info.IsDir() {
		_, err := os.Stat(filepath.Join(path, "HEAD"))
		return err == nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	first, _, _ := strings.Cut(string(data), "\n")
	target, ok := strings.CutPrefix(strings.TrimRight(first, "\r"), "gitdir: ")
	if !ok || strings.TrimSpace(target) == "" {
		return false
	}
	target = strings.TrimSpace(target)
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}
	gi, err := os.Stat(target)
	return err == nil && gi.IsDir()
}
