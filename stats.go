package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

type statsRow struct {
	Kind            string         `json:"kind"`
	Key             string         `json:"key"`
	Purpose         string         `json:"purpose"`
	N               int            `json:"n"`
	Done            int            `json:"done"`
	Failed          int            `json:"failed"`
	Statuses        map[string]int `json:"statuses"`
	FailCauses      map[string]int `json:"fail_causes,omitempty"`
	StopCauses      map[string]int `json:"stop_causes,omitempty"`
	TestFailures    *int           `json:"test_failures"`
	ScopeViolations *int           `json:"scope_violations"`
	Retries         *int           `json:"retries"`
	Fallbacks       *int           `json:"fallbacks"`
	MeanSeconds     *float64       `json:"mean_seconds"`
	seconds         float64
	durations       int
}
type headFamilyRow struct {
	Head   string `json:"head"`
	Family string `json:"family"`
	Key    string `json:"key"`
	N      int    `json:"n"`
}

type statsReport struct {
	ByHead    []headFamilyRow `json:"by_head"`
	Head      headStats       `json:"head"`
	HeadError string          `json:"head_error,omitempty"`
	Rows      []*statsRow     `json:"rows"`
	Skipped   int             `json:"skipped"`
}

// statsCommand only reads records. Older task schemas have no start timestamp: use
// run creation time, or task file mtime when run metadata is unavailable.
func statsCommand(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	fs.SetOutput(out)
	since := fs.Duration("since", 168*time.Hour, "look back from now")
	asJSON := fs.Bool("json", false, "JSON report")
	pos, err := parse(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 0 || *since < 0 {
		fmt.Fprintln(out, "stats: expected --since nonnegative-duration and/or --json")
		return 2
	}
	report, err := collectStats(time.Now().Add(-*since))
	if err != nil {
		fmt.Fprintln(out, "stats:", err)
		return 1
	}
	if *asJSON {
		if err = json.NewEncoder(out).Encode(report); err != nil {
			return 1
		}
		return 0
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "kind\tkey\tpurpose\tn\tdone\tfailed\tblocked\tpartial\tquota\tother\ttest_failures\tscope_violations\tretries\tfallbacks\tmean_seconds\tstop")
	number := func(n *int) string {
		if n == nil {
			return "-"
		}
		return strconv.Itoa(*n)
	}
	label := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	for _, r := range report.Rows {
		mean := "-"
		if r.MeanSeconds != nil {
			mean = fmt.Sprintf("%.1f", *r.MeanSeconds)
		}
		s := r.Statuses
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Kind, label(r.Key), label(r.Purpose), r.N, r.Done,
			s["failed"]+s["timeout"]+s["lost"], s["blocked"], s["partial"], s["quota"]+s["capacity"], s["content-blocked"], number(r.TestFailures), number(r.ScopeViolations), number(r.Retries), number(r.Fallbacks), mean, stopCausesText(r.StopCauses))
	}
	if err = tw.Flush(); err != nil {
		return 1
	}
	fmt.Fprintf(out, "skipped=%d\n\nby Head family\n", report.Skipped)
	fmt.Fprintln(tw, "head\tfamily\tkey\tn")
	for _, r := range report.ByHead {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\n", r.Head, label(r.Family), label(r.Key), r.N)
	}
	if err := tw.Flush(); err != nil {
		return 1
	}
	fmt.Fprintln(out, "\nHead")
	if report.HeadError != "" {
		fmt.Fprintf(out, "head: unavailable (%s)\n", report.HeadError)
		return 0
	}
	fmt.Fprintln(tw, "sessions\trequests\tmedian_max_context\tmax_context\tdelegations\tinspect_bash\trequests_per_delegation\tskipped")
	decimal := func(n *float64) string {
		if n == nil {
			return "-"
		}
		return strconv.FormatFloat(*n, 'f', -1, 64)
	}
	maxContext := "-"
	if report.Head.MaxContext != nil {
		maxContext = strconv.FormatInt(*report.Head.MaxContext, 10)
	}
	h := report.Head
	fmt.Fprintf(tw, "%d\t%d\t%s\t%s\t%d\t%d\t%s\t%d\n", h.Sessions, h.Requests, decimal(h.MedianMaxContext), maxContext, h.Delegations, h.InspectBash, decimal(h.RequestsPerDelegation), h.Skipped)
	if err = tw.Flush(); err != nil {
		return 1
	}
	fmt.Fprintf(out, "non_orch_sessions=%d\n%s\n", h.NonOrchSessions, headContextShare(h.ResultChars))
	return 0
}

func collectStats(cutoff time.Time) (statsReport, error) {
	// The Head section never blocks task and pane rows.
	head, headErr := collectHeadStats(cutoff)
	report := statsReport{Rows: []*statsRow{}, Head: head, ByHead: []headFamilyRow{}}
	if headErr != nil {
		report.HeadError = headErr.Error()
	}
	entries, err := os.ReadDir(runsDir())
	if os.IsNotExist(err) {
		return report, nil
	}
	if err != nil {
		return report, err
	}
	groups := map[[3]string]*statsRow{}
	byHead := map[[3]string]int{}
	row := func(kind, key, purpose, status string) *statsRow {
		id := [3]string{kind, key, purpose}
		r := groups[id]
		if r == nil {
			r = &statsRow{Kind: kind, Key: key, Purpose: purpose, Statuses: map[string]int{}}
			groups[id] = r
		}
		r.N++
		r.Statuses[status]++
		switch status {
		case "done":
			r.Done++
		case "failed", "timeout", "blocked", "partial", "quota", "capacity", "content-blocked", "lost":
			r.Failed++
		}
		return r
	}
	add := func(target **int, n int) {
		if *target == nil {
			*target = new(int)
		}
		**target += n
	}
	duration := func(r *statsRow, seconds float64) { r.seconds += seconds; r.durations++ }
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(runsDir(), entry.Name())
		var run Run
		data, e := os.ReadFile(filepath.Join(dir, "run.json"))
		if e != nil || json.Unmarshal(data, &run) != nil {
			report.Skipped++
			run = Run{} // Do not count fields partially decoded from a corrupt record.
		}
		headFamily := run.HeadFamily
		if headFamily == "" {
			headFamily = "unknown"
		}
		for _, w := range run.Workers {
			if w == nil {
				report.Skipped++
				continue
			}
			at := w.Started
			if at.IsZero() {
				at = run.Created
			}
			if at.IsZero() {
				report.Skipped++
				continue
			}
			if at.Before(cutoff) {
				continue
			}
			byHead[[3]string{headFamily, w.Family, w.Key}]++
			purpose := w.Purpose
			if purpose == "" && w.Role != "" {
				purpose = "(" + w.Role + ")"
			}
			r := row("pane", w.Key, purpose, w.Status)
			scope := 0
			if cause := statsFailCause(w); cause != "" {
				if r.FailCauses == nil {
					r.FailCauses = map[string]int{}
				}
				r.FailCauses[cause]++
				if w.FailCause == FailScopeViolation {
					scope = 1
				}
			}
			add(&r.ScopeViolations, scope)
			if cause := resultStopCause(w.Result); cause != "" {
				if r.StopCauses == nil {
					r.StopCauses = map[string]int{}
				}
				r.StopCauses[cause]++
			}
			add(&r.Retries, w.CapacityRetries+w.BlockRetries)
			fallback := 0
			if w.FallbackOf != "" {
				fallback = 1
			}
			add(&r.Fallbacks, fallback)
			if !w.Closed.IsZero() && !w.Started.IsZero() && !w.Closed.Before(w.Started) {
				duration(r, w.Closed.Sub(w.Started).Seconds())
			}
		}
		taskDirs, e := os.ReadDir(filepath.Join(dir, "tasks"))
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return report, e
		}
		for _, td := range taskDirs {
			if !td.IsDir() {
				continue
			}
			taskPath := filepath.Join(dir, "tasks", td.Name(), "task.json")
			b, e := os.ReadFile(taskPath)
			if os.IsNotExist(e) {
				continue
			}
			if e != nil {
				report.Skipped++
				continue
			}
			var rec struct {
				Task
				Started  time.Time `json:"started"`
				Purpose  string    `json:"purpose"`
				Duration *int64    `json:"duration_ms"`
			}
			if json.Unmarshal(b, &rec) != nil || (rec.Kind != "ask" && rec.Kind != "do" && rec.Kind != "test") {
				report.Skipped++
				continue
			}
			at := rec.Started
			if at.IsZero() {
				at = run.Created
			}
			if at.IsZero() {
				info, err := os.Stat(taskPath)
				if err != nil {
					report.Skipped++
					continue
				}
				at = info.ModTime()
			}
			if at.Before(cutoff) {
				continue
			}
			r := row(rec.Kind, rec.Key, rec.Purpose, rec.Status)
			testFailed := 0
			if rec.Kind == "test" && rec.ExitCode != 0 || rec.Test != nil && rec.Test.ExitCode != 0 {
				testFailed = 1
			}
			add(&r.TestFailures, testFailed)
			scope := 0
			if len(rec.ScopeViolations) > 0 {
				scope = 1
			}
			add(&r.ScopeViolations, scope)
			add(&r.Retries, rec.CapacityRetries+rec.BlockRetries)
			// One-off tasks do not record fallback transitions.
			if rec.Duration != nil && *rec.Duration >= 0 && rec.Status != "running" {
				duration(r, float64(*rec.Duration)/1000)
			}
		}
	}
	for _, r := range groups {
		if r.durations > 0 {
			mean := r.seconds / float64(r.durations)
			r.MeanSeconds = &mean
		}
		report.Rows = append(report.Rows, r)
	}
	sort.Slice(report.Rows, func(i, j int) bool {
		a, b := report.Rows[i], report.Rows[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.N != b.N {
			return a.N > b.N
		}
		if a.Key != b.Key {
			return a.Key < b.Key
		}
		return a.Purpose < b.Purpose
	})
	for k, n := range byHead {
		report.ByHead = append(report.ByHead, headFamilyRow{Head: k[0], Family: k[1], Key: k[2], N: n})
	}
	sort.Slice(report.ByHead, func(i, j int) bool {
		a, b := report.ByHead[i], report.ByHead[j]
		if a.Head != b.Head {
			return a.Head < b.Head
		}
		if a.N != b.N {
			return a.N > b.N
		}
		if a.Family != b.Family {
			return a.Family < b.Family
		}
		return a.Key < b.Key
	})
	return report, nil
}

// FailDowngradedUnrecorded is a read-time class for failed workers whose result says done
// but whose record predates stored fail causes. Stats never writes it back.
const FailDowngradedUnrecorded = "downgraded-unrecorded"

func statsFailCause(w *Worker) string {
	if w.FailCause != "" || w.Status != "failed" || w.Result == "" {
		return w.FailCause
	}
	if resultStatus(w.Result) == "done" {
		return FailDowngradedUnrecorded
	}
	return ""
}

// headContextShare prints each tool_result category as a percent of the total,
// or "-" when the total is zero or unknown.
func headContextShare(chars map[string]int64) string {
	var total int64
	for _, n := range chars {
		total += n
	}
	line := "context share:"
	for _, key := range []string{"read", "inspect", "orch", "other"} {
		value := "-"
		if total > 0 {
			value = fmt.Sprintf("%.1f%%", float64(chars[key])*100/float64(total))
		}
		line += " " + key + "=" + value
	}
	return line
}

var stopCauseLine = regexp.MustCompile(`(?m)^\s*-?\s*stop_cause:(.*)$`)

var stopCauses = map[string]bool{"gate": true, "decision": true, "env": true, "ci": true, "tool": true}

// resultStopCause reads the first stop_cause line of a result file; only the five known values count.
func resultStopCause(file string) string {
	if file == "" {
		return ""
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	m := stopCauseLine.FindSubmatch(data)
	if m == nil {
		return ""
	}
	v := strings.ToLower(strings.TrimSpace(string(m[1])))
	if !stopCauses[v] {
		return ""
	}
	return v
}

func stopCausesText(m map[string]int) string {
	if len(m) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s:%d", k, m[k])
	}
	return strings.Join(parts, ",")
}
