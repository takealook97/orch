package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// latestSessionID accepts JSON objects or JSONL events, including nested ids.
func latestSessionID(raw []byte) string {
	var latest string
	var visit func(any)
	visit = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			// Walk nested values in a stable order; outer session fields take priority.
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				visit(x[k])
			}
			for _, k := range []string{"thread_id", "session_id"} {
				if id, ok := x[k].(string); ok && id != "" {
					latest = id
				}
			}
		case []any:
			for _, item := range x {
				visit(item)
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	// A log can mix plain-text errors and JSON events, so decode each line too.
	var v any
	if dec.Decode(&v) == nil {
		visit(v)
	}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if json.Unmarshal(line, &v) == nil {
			visit(v)
		}
	}
	return latest
}

// jsonErrorCapacity reports whether an error-type JSON event carries a capacity marker.
func jsonErrorCapacity(raw []byte) bool { return jsonErrorMarker(raw, capacityMarkers) }

// taskProviderStop reads the final attempt in event order. Only structured error events
// and plain (non-JSON) screen text can stop a task: agent messages and tool events that
// quote a provider error or a denial are ignored, and a later successful completion
// supersedes an older transient error.
func taskProviderStop(raw []byte, note string, clean bool) providerStop {
	var lastError []string
	var plain []string
	denied := false
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var ev struct {
			Type    string
			IsError bool `json:"is_error"`
			Error   json.RawMessage
			Errors  json.RawMessage
			Message json.RawMessage
			Result  json.RawMessage
		}
		if json.Unmarshal(line, &ev) != nil {
			plain = append(plain, string(line))
			continue
		}
		switch ev.Type {
		case "error", "turn.failed":
			lastError = []string{string(ev.Message), string(ev.Error)}
		case "result":
			if ev.IsError {
				lastError = []string{string(ev.Result), string(ev.Errors), string(ev.Error)}
			} else {
				lastError, denied = nil, false
			}
		case "turn.completed":
			lastError, denied = nil, false
		case "":
			if len(ev.Error) > 0 {
				lastError = []string{string(ev.Error)}
			}
		}
		if capacityRecoveryDenied(lastError) {
			denied = true
		}
	}
	plainText := strings.Join(plain, "\n")
	// A genuine denial anywhere in the attempt, structured or on screen, vetoes recovery.
	if denied || strings.HasPrefix(note, "provider denied required actions") || capacityRecoveryDenied(tailLines(plainText)) {
		return providerAvailable
	}
	if lastError != nil {
		return capacityProviderStop(structuredProviderErrors(lastError))
	}
	if clean {
		return providerAvailable
	}
	return capacityProviderStop(screenProviderErrors(plainText))
}

// structuredProviderErrors keeps the parts of an error event that a provider would emit:
// error codes (type/code/status) and messages that start with a known vendor marker.
// Free prose that only mentions a marker, such as a test failure, is dropped.
func structuredProviderErrors(fields []string) []string {
	var out []string
	var visit func(any)
	visit = func(v any) {
		switch x := v.(type) {
		case string:
			var nested any
			if strings.HasPrefix(strings.TrimSpace(x), "{") && json.Unmarshal([]byte(x), &nested) == nil {
				visit(nested)
				return
			}
			for _, line := range strings.Split(x, "\n") {
				if anchoredProviderError(line) {
					out = append(out, line)
				}
			}
		case map[string]any:
			for _, val := range x {
				visit(val)
			}
		case []any:
			for _, item := range x {
				visit(item)
			}
		}
	}
	for _, f := range fields {
		var v any
		if json.Unmarshal([]byte(f), &v) == nil {
			visit(v)
		}
	}
	return out
}

// taskIncident is a recoverable task stop: the capacity or the cyber_policy marker, with
// the task's retry counter for it.
type taskIncident struct {
	name    string
	markers []string
	retries func() int
	delay   func(int) time.Duration
	text    func(int) string
	count   func(*Task) *int
}

var taskIncidents = []taskIncident{
	{blockIncident.name, blockMarkers, blockMaxRetries, blockBackoff,
		func(int) string { return "" }, // terminal: never sent
		func(t *Task) *int { return &t.BlockRetries }},
	{capacityIncident.name, capacityMarkers, capacityMaxRetries, capacityBackoff,
		func(int) string { return capacityContinue },
		func(t *Task) *int { return &t.CapacityRetries }},
}

// taskStop classifies a stopped attempt. Structured error events decide first, so answer
// text that mentions one marker cannot hide another incident's real error; after a clean
// exit only an error event counts, otherwise the output tail does too.
func taskStop(raw []byte, clean bool) (taskIncident, bool) {
	s := string(raw)
	// A structured denial is terminal: no same-session resume, even beside a capacity error.
	if quotaText(s) || terminalSuccess(raw) || structuredDenied(raw) {
		return taskIncident{}, false
	}
	// Capacity uses the same ordered reading as the provider-stop gate, so a retry never
	// acts on an error that a later completion or a genuine denial already settled.
	capacity := taskProviderStop(raw, "", clean) == providerCapacity
	for _, inc := range taskIncidents {
		if inc.name == capacityIncident.name {
			if capacity {
				return inc, true
			}
			continue
		}
		if jsonErrorMarker(raw, inc.markers) || !clean && containsMarker(tailLines(s), inc.markers) {
			return inc, true
		}
	}
	return taskIncident{}, false
}

// terminalSuccess reports whether the last terminal event of the attempt is a completion.
func terminalSuccess(raw []byte) bool {
	ok := false
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var ev struct {
			Type    string
			IsError bool `json:"is_error"`
		}
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "turn.completed":
			ok = true
		case "result":
			ok = !ev.IsError
		case "error", "turn.failed":
			ok = false
		}
	}
	return ok
}

func jsonErrorMarker(raw []byte, markers []string) bool {
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var ev map[string]any
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		if typ, _ := ev["type"].(string); typ == "error" || typ == "turn.failed" || hasErrorField(ev) {
			if containsMarker([]string{string(line)}, markers) {
				return true
			}
		}
	}
	return false
}

// hasErrorField finds a non-null "error" at any depth; Codex nests the turn error in payload.
func hasErrorField(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if k == "error" && val != nil {
				return true
			}
			if hasErrorField(val) {
				return true
			}
		}
	case []any:
		for _, item := range x {
			if hasErrorField(item) {
				return true
			}
		}
	}
	return false
}

// capacityPause remains signal-aware during long backoffs.
func capacityPause(d time.Duration) bool {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-sigs:
		return false
	}
}

func runTaskAttempts(t *Task, m Model, args, env []string, budget time.Duration, start time.Time, answerPath string) (res execResult, raw []byte, err error) {
	logPath := filepath.Join(t.Dir, "output.log")
	var sessionID string
	for {
		resumed := t.CapacityRetries > 0 || t.BlockRetries > 0
		left := budget - time.Since(start)
		if left <= 0 && resumed {
			res = execResult{Code: 124, Timed: true}
			return
		}
		left = max(left, 0)
		offset := int64(0)
		if resumed {
			if st, e := os.Stat(logPath); e == nil {
				offset = st.Size()
			}
		}
		var publishErr error
		res, err = execLoggedMode(t.Cwd, m.Kind, args, env, left, logPath, func(pgid int) {
			t.Pgid = pgid
			publishErr = editTask(t, func(x *Task) { x.Pgid = pgid })
			if publishErr != nil {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		}, resumed)
		if publishErr != nil {
			err = errors.Join(err, publishErr)
			return
		}
		all, _ := os.ReadFile(logPath)
		if offset <= int64(len(all)) {
			raw = all[offset:]
		}
		if id := latestSessionID(raw); id != "" {
			sessionID = id
		}
		if err != nil || res.Timed || res.Interrupted {
			return
		}
		// A clean exit with answer text that merely mentions a marker is a success.
		inc, stopped := taskStop(raw, res.Code == 0)
		if !stopped {
			return
		}
		count := inc.count(t)
		if m.Kind == "agy" || sessionID == "" || *count >= inc.retries() {
			if res.Code == 0 {
				res.Code = 1
			}
			return
		}
		a, e := adapterFor(m.Kind)
		if e != nil {
			err = e
			return
		}
		args, err = a.resume(m, t.Kind, t.Cwd, answerPath, sessionID, inc.text(*count))
		if err != nil {
			return
		}
		delay := inc.delay(*count)
		left = budget - time.Since(start)
		if delay >= left {
			if !capacityPause(left) {
				res = execResult{Code: 130, Interrupted: true}
			} else {
				res = execResult{Code: 124, Timed: true}
			}
			return
		}
		if !capacityPause(delay) {
			res = execResult{Code: 130, Interrupted: true}
			return
		}
		*count++
		n := *count
		if err = editTask(t, func(x *Task) {
			x.CapacityRetries, x.BlockRetries, x.Pgid = t.CapacityRetries, t.BlockRetries, 0
		}); err != nil {
			return
		}
		err = withRun(t.Run, func(r *Run) error {
			r.event("%s %s: resume %d/%d after %s", t.ID, inc.name, n, inc.retries(), delay)
			return nil
		})
		if err != nil {
			return
		}
		// A stale last-message file must not mask the resumed attempt's outcome.
		_ = os.Remove(answerPath)
	}
}
