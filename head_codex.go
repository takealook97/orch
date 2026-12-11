package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// codexHeadRecord is a transient view of one Codex rollout line. Tool inputs,
// outputs and message text are measured or classified and then dropped.
type codexHeadRecord struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Payload   struct {
		ID        string          `json:"id"`
		Type      string          `json:"type"`
		Model     string          `json:"model"`
		Role      string          `json:"role"`
		Name      string          `json:"name"`
		CallID    string          `json:"call_id"`
		Input     string          `json:"input"`
		Arguments string          `json:"arguments"`
		Output    json.RawMessage `json:"output"`
		Content   json.RawMessage `json:"content"`
		Info      *struct {
			Total *providerTokens `json:"total_token_usage"`
			Last  *providerTokens `json:"last_token_usage"`
		} `json:"info"`
	} `json:"payload"`
}

// Code-mode exec cells call tools as tools.exec_command({cmd: "..."}); only a
// plain string literal is decoded. Calls without inline argument objects are
// not counted.
var (
	codexExecCommand = regexp.MustCompile(`tools\.exec_command\(\s*\{`)
	codexCmdLiteral  = regexp.MustCompile("^\\s*\\{[^}]*?\\bcmd\\s*:\\s*(\"(?:[^\"\\\\\\n]|\\\\.)*\"|'(?:[^'\\\\\\n]|\\\\.)*'|`[^`$\\\\]*`)")
	codexApplyPatch  = regexp.MustCompile(`tools\.apply_patch\(`)
	codexReadTool    = regexp.MustCompile(`tools\.(?:view_image|read_file|list_dir|grep_files)\(`)
)

func codexStringLiteral(lit string) (string, bool) {
	if len(lit) < 2 {
		return "", false
	}
	switch lit[0] {
	case '`':
		return lit[1 : len(lit)-1], true
	case '\'':
		lit = `"` + strings.ReplaceAll(strings.ReplaceAll(lit[1:len(lit)-1], `\'`, `'`), `"`, `\"`) + `"`
	}
	s, err := strconv.Unquote(lit)
	if err != nil {
		var j string
		if json.Unmarshal([]byte(lit), &j) != nil {
			return "", false
		}
		s = j
	}
	return s, true
}

// stripCodexCellComments removes comments while preserving quoted arguments.
func stripCodexCellComments(cell string) string {
	var stripped strings.Builder
	var quote byte
	start := 0
	for i := 0; i < len(cell); {
		ch := cell[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else if ch == '\\' && i+1 < len(cell) {
				i++
			}
			i++
			continue
		}
		switch ch {
		case '"', '\'', '`':
			quote = ch
		case '/':
			if i+1 >= len(cell) {
				break
			}
			var end int
			switch cell[i+1] {
			case '/':
				end = strings.IndexAny(cell[i+2:], "\r\n")
				if end >= 0 {
					end += i + 2
				}
			case '*':
				end = strings.Index(cell[i+2:], "*/")
				if end >= 0 {
					end += i + 4
				}
			default:
				i++
				continue
			}
			stripped.WriteString(cell[start:i])
			stripped.WriteByte(' ')
			if end < 0 {
				return stripped.String()
			}
			start, i = end, end
			continue
		}
		i++
	}
	if start == 0 {
		return cell
	}
	stripped.WriteString(cell[start:])
	return stripped.String()
}

// codexCellCategories returns one Bash-style category per exec_command call in
// a code-mode cell, plus counts of patch and read-type tool calls.
func codexCellCategories(cell string) (categories []string, edits, reads int) {
	cell = stripCodexCellComments(cell)
	for _, loc := range codexExecCommand.FindAllStringIndex(cell, -1) {
		category := "bash_other"
		if m := codexCmdLiteral.FindStringSubmatch(cell[loc[1]-1:]); m != nil {
			if command, ok := codexStringLiteral(m[1]); ok {
				category = headBashCategory(command)
			}
		}
		categories = append(categories, category)
	}
	return categories, len(codexApplyPatch.FindAllStringIndex(cell, -1)), len(codexReadTool.FindAllStringIndex(cell, -1))
}

// codexFunctionCommand extracts the command of a legacy function_call shell
// ({"command": [...]}) or exec_command ({"cmd": "..."}) call.
func codexFunctionCommand(arguments string) (string, bool) {
	var fields struct {
		Command json.RawMessage `json:"command"`
		Cmd     json.RawMessage `json:"cmd"`
	}
	if json.Unmarshal([]byte(arguments), &fields) != nil {
		return "", false
	}
	var s string
	if json.Unmarshal(fields.Cmd, &s) == nil {
		return s, true
	}
	if json.Unmarshal(fields.Command, &s) == nil {
		return s, true
	}
	var argv []string
	if json.Unmarshal(fields.Command, &argv) != nil || len(argv) == 0 {
		return "", false
	}
	if len(argv) == 3 && (argv[1] == "-lc" || argv[1] == "-c") {
		return argv[2], true
	}
	return strings.Join(argv, " "), true
}

// codexOutputChars counts runes of a tool output: a string, or the text of
// text blocks.
func codexOutputChars(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return int64(utf8.RuneCountInString(text))
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return 0
	}
	var n int64
	for _, b := range blocks {
		if b.Type == "input_text" || b.Type == "output_text" || b.Type == "text" {
			n += int64(utf8.RuneCountInString(b.Text))
		}
	}
	return n
}

func codexResultCategory(categories []string, reads int) string {
	if len(categories) == 0 {
		if reads > 0 {
			return "read"
		}
		return "other"
	}
	switch categories[0] {
	case "inspect_bash":
		return "inspect"
	case "delegations", "waits", "orch_other":
		return "orch"
	}
	return "other"
}

// codexHumanText reports whether a user message is typed input rather than
// an injected environment or instruction block.
func codexHumanText(content json.RawMessage) bool {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return false
	}
	text := ""
	for _, b := range blocks {
		if b.Type == "input_text" || b.Type == "text" {
			text += b.Text + "\n"
		}
	}
	text = strings.TrimSpace(text)
	return text != "" && !strings.HasPrefix(text, "<") && !strings.HasPrefix(text, "# AGENTS.md instructions")
}

// collectCodexHeadSession reads a Codex rollout into the shared HeadSession
// schema. Per-request usage comes from token_count last_token_usage; Codex
// input_tokens already include cached input.
func collectCodexHeadSession(session string, r io.Reader) (HeadSession, error) {
	h := HeadSession{Version: 1, Session: session}
	if !evidenceID.MatchString(session) {
		return h, fmt.Errorf("invalid head session identity")
	}
	add := func(dst **int64, n int64) error {
		if *dst == nil {
			*dst = new(int64)
		}
		if **dst > math.MaxInt64-n {
			return fmt.Errorf("head usage sum overflow")
		}
		**dst += n
		return nil
	}
	reader := bufio.NewReader(r)
	models := map[string]int{}
	model := ""
	var previous *providerTokens
	callCategory := map[string]string{}
	resultChars := map[string]int64{}
	sawToolUse := false
	seenSession := false
	for {
		line, err := readUsageLine(reader)
		if err == io.EOF {
			break
		}
		if err != nil {
			return h, err
		}
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var rec codexHeadRecord
		if json.Unmarshal(line, &rec) != nil {
			continue // Malformed or unknown-shaped lines are not evidence.
		}
		if rec.Type == "session_meta" {
			if rec.Payload.ID != session {
				return h, fmt.Errorf("provider session binding mismatch")
			}
			seenSession = true
		}
		if !seenSession {
			continue
		}
		if !rec.Timestamp.IsZero() {
			if h.FirstTS.IsZero() || rec.Timestamp.Before(h.FirstTS) {
				h.FirstTS = rec.Timestamp
			}
			if rec.Timestamp.After(h.LastTS) {
				h.LastTS = rec.Timestamp
			}
		}
		p := rec.Payload
		switch rec.Type {
		case "turn_context":
			if p.Model != "" && !evidenceID.MatchString(p.Model) {
				return h, fmt.Errorf("invalid head model identity")
			}
			model = p.Model
		case "event_msg":
			if p.Type != "token_count" || p.Info == nil || p.Info.Last == nil {
				continue
			}
			// Codex repeats token_count without a new request; the cumulative total
			// only moves when one completes.
			if p.Info.Total != nil && previous != nil && sameCounter(previous.Input, p.Info.Total.Input) && sameCounter(previous.Output, p.Info.Total.Output) {
				continue
			}
			previous = p.Info.Total
			in, out, err := normalizeProviderTokens(p.Info.Last, false)
			if err != nil {
				return h, err
			}
			h.Requests++
			if model != "" {
				models[model]++
			}
			h.LastContext = in
			if in != nil {
				if err = add(&h.InputSum, *in); err != nil {
					return h, err
				}
				if h.MaxContext == nil || *in > *h.MaxContext {
					h.MaxContext = in
				}
			}
			if out != nil {
				if err = add(&h.OutputSum, *out); err != nil {
					return h, err
				}
			}
		case "response_item":
			switch p.Type {
			case "message":
				if p.Role == "user" && codexHumanText(p.Content) {
					h.HumanTurns++
				}
			case "custom_tool_call", "function_call", "local_shell_call":
				sawToolUse = true
				var categories []string
				edits, reads := 0, 0
				switch {
				case p.Name == "exec" && p.Type == "custom_tool_call":
					categories, edits, reads = codexCellCategories(p.Input)
				case p.Name == "apply_patch":
					edits = 1
				case p.Name == "shell" || p.Name == "exec_command" || p.Type == "local_shell_call":
					category := "bash_other"
					if command, ok := codexFunctionCommand(p.Arguments); ok {
						category = headBashCategory(command)
					}
					categories = []string{category}
				case p.Name == "read_file" || p.Name == "list_dir" || p.Name == "grep_files" || p.Name == "view_image":
					reads = 1
				}
				for _, c := range categories {
					switch c {
					case "delegations":
						h.Delegations++
					case "waits":
						h.Waits++
					case "orch_other":
						h.OrchOther++
					case "inspect_bash":
						h.InspectBash++
					default:
						h.BashOther++
					}
				}
				h.Edits += edits
				h.Reads += reads
				if p.CallID != "" {
					callCategory[p.CallID] = codexResultCategory(categories, reads)
				}
			case "custom_tool_call_output", "function_call_output":
				n := codexOutputChars(p.Output)
				if resultChars[p.CallID] > math.MaxInt64-n {
					return h, fmt.Errorf("head result size overflow")
				}
				resultChars[p.CallID] += n
			}
		}
	}
	if !seenSession {
		return h, fmt.Errorf("missing provider session binding")
	}
	if sawToolUse || len(resultChars) > 0 {
		sums := map[string]*int64{"read": new(int64), "inspect": new(int64), "orch": new(int64), "other": new(int64)}
		for id, n := range resultChars {
			category, ok := callCategory[id]
			if !ok || id == "" {
				category = "other"
			}
			dst := sums[category]
			if err := add(&dst, n); err != nil {
				return h, err
			}
		}
		h.ResultCharsRead, h.ResultCharsInspect, h.ResultCharsOrch, h.ResultCharsOther = sums["read"], sums["inspect"], sums["orch"], sums["other"]
	}
	for m, count := range models {
		if h.Model == "" || count > models[h.Model] || count == models[h.Model] && m < h.Model {
			h.Model = m
		}
	}
	return h, nil
}
