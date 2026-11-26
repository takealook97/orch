package main

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Everything orch infers from another CLI's screen or timing lives here. These are
// heuristics: when Claude, Codex or agy change their UI text or startup speed, this is the
// one file to update.

// timings holds every wait and poll interval used while driving worker agents.
var timings = struct {
	TrustSettleStart  time.Duration // watch for a folder-trust dialog right after agent start
	TrustSettleReady  time.Duration // watch again once the agent reports ready
	TrustSettlePrompt time.Duration // watch again just before typing the prompt
	TrustAccepted     time.Duration // let the CLI redraw after a trust dialog was answered
	StartRetry        time.Duration // pause before the single agent-start retry
	ReadyTimeout      time.Duration // how long a started agent may take to become ready
	KeyGap            time.Duration // pause between typed text and the Enter key
	Delivery          time.Duration // how long to look for proof that a prompt arrived
	Poll              time.Duration // short poll interval (trust, delivery)
	ReadyPoll         time.Duration // poll interval while waiting for readiness
	WaitPoll          time.Duration // poll interval of orch wait
	ScreenRead        time.Duration // how often orch wait reads screens (quota, stray panes)
	IdleNoResult      time.Duration // idle this long without a result file means stalled
	DagPoll           time.Duration // poll interval of orch dag run
	DagStartWait      time.Duration // wait budget right after orch dag run starts a node
	DagWait           time.Duration // wait budget per loop of orch dag run
	ReapPoll          time.Duration // poll interval of the per-run reaper
	ReapIdle          time.Duration // the reaper exits after this long without live workers
	TaskHeartbeat     time.Duration // how often a running task refreshes its heartbeat
	TaskStale         time.Duration // a running task whose heartbeat is older than this has died
	InterruptGrace    time.Duration // how long an interrupted task child may take to exit
}{
	TrustSettleStart:  8 * time.Second,
	TrustSettleReady:  3 * time.Second,
	TrustSettlePrompt: 3 * time.Second,
	TrustAccepted:     2 * time.Second,
	StartRetry:        2 * time.Second,
	ReadyTimeout:      60 * time.Second,
	KeyGap:            300 * time.Millisecond,
	Delivery:          20 * time.Second,
	Poll:              time.Second,
	ReadyPoll:         2 * time.Second,
	WaitPoll:          3 * time.Second,
	ScreenRead:        15 * time.Second,
	IdleNoResult:      45 * time.Second,
	DagPoll:           5 * time.Second,
	DagStartWait:      time.Second,
	DagWait:           20 * time.Second,
	ReapPoll:          3 * time.Second,
	ReapIdle:          60 * time.Second,
	TaskHeartbeat:     10 * time.Second,
	TaskStale:         60 * time.Second,
	InterruptGrace:    2 * time.Second,
}

// Consecutive polls reporting "working" that count as proof a prompt was received.
const workingPollsForDelivery = 3

// trustDialog matches the folder-trust dialogs of Claude, Codex and agy.
var trustDialog = regexp.MustCompile(`(?i)(do you trust|trust this folder|trust the files|trust this directory)`)

// claudeTrustChoice marks Claude's trust dialog, whose default choice is "No, exit".
const claudeTrustChoice = "Yes, I trust"

// quotaMarkers are lowercase fragments of usage-limit messages across the three CLIs.
var quotaMarkers = []string{
	"you've hit your usage limit", "you have hit your usage limit", "usage limit reached",
	"you've hit your limit", "you are out of usage", "quota exceeded", "rate limit exceeded",
	"rate_limit_error", "resource_exhausted", "resource has been exhausted", "credit balance is too low",
}

// crExhaustedMarkers are the cr wrapper's own lines: every account of that CLI is spent,
// so a fallback has to leave the CLI kind instead of rotating accounts.
var crExhaustedMarkers = []string{"cr: all codex accounts reached capacity", "cr: capacity exhausted"}

// screenTailLines is how many non-empty lines at the bottom of a screen count as current.
const screenTailLines = 12

// tailLines returns the last screenTailLines non-empty lines that are not tool output or
// quotation. Tool output is a line starting with │ or └, plus the indented lines that follow
// one or follow a "• Ran" header, until a line starts at column zero again. A Markdown code
// fence hides everything up to its closing fence, even when it opened above the window.
func tailLines(s string) []string {
	var window []string
	var fenced []bool
	inFence := false
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimRight(raw, " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		fence := strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")
		window = append(window, line)
		fenced = append(fenced, inFence || fence)
		if fence {
			inFence = !inFence
		}
	}
	if len(window) > screenTailLines {
		window = window[len(window)-screenTailLines:]
		fenced = fenced[len(fenced)-screenTailLines:]
	}
	var kept []string
	// The tool block may have started above the window: leading indented lines belong to it.
	inTool := len(window) > 0 && (window[0][0] == ' ' || window[0][0] == '\t')
	for i, line := range window {
		if fenced[i] {
			continue
		}
		trimmed := strings.TrimSpace(line)
		indented := line[0] == ' ' || line[0] == '\t'
		switch {
		case strings.HasPrefix(trimmed, "│") || strings.HasPrefix(trimmed, "└"):
			inTool = true
			continue
		case strings.HasPrefix(trimmed, "• Ran"):
			inTool = true
		case !indented:
			inTool = false
		case inTool:
			continue
		}
		kept = append(kept, trimmed)
	}
	return kept
}

func containsMarker(lines []string, markers []string) bool {
	for _, line := range lines {
		low := strings.ToLower(line)
		for _, m := range markers {
			if strings.Contains(low, m) {
				return true
			}
		}
	}
	return false
}

func quotaText(s string) bool {
	lines := tailLines(s)
	return containsMarker(lines, quotaMarkers) || containsMarker(lines, crExhaustedMarkers) || anyGeminiQuota(lines)
}

// geminiQuotaBanner matches Gemini's own banner ("⚠ Individual quota reached. Please
// upgrade ...") only at the start of a line, so quoted or tool prose cannot trigger it.
func geminiQuotaBanner(line string) bool {
	line = strings.ToLower(strings.TrimLeft(line, " \t⚠\uFE0F■●✕⏺"))
	return strings.HasPrefix(line, "individual quota reached")
}

func anyGeminiQuota(lines []string) bool {
	for _, l := range lines {
		if geminiQuotaBanner(l) {
			return true
		}
	}
	return false
}

// crExhausted reports the cr wrapper's all-accounts-spent lines in the current tail.
func crExhausted(s string) bool { return containsMarker(tailLines(s), crExhaustedMarkers) }

// promptMarker prefixes every worker prompt so delivery can be confirmed in the transcript.
func promptMarker(name string) string { return "[orch worker " + name + "]" }

// capacityText deliberately ignores old errors above the visible tail.
var capacityMarkers = []string{
	"selected model is at capacity", "model is at capacity",
	"overloaded_error", "server is overloaded", "model is currently overloaded",
}

func capacityText(s string) bool { return containsMarker(tailLines(s), capacityMarkers) }

type providerStop uint8

const (
	providerAvailable providerStop = iota
	providerCapacity
	providerQuota
	providerSpent
)

var denialMarkers = []string{
	"permission denied", "permission_denied", "denied required actions", "access denied",
	"unauthorized", "authentication failed", "approval required", "policy violation",
	"policy_violation", "safety policy", "content policy", "safety block", "content blocked",
	"content_filter", "responsible_ai_policy_violation", "refusal",
}

func capacityRecoveryDenied(lines []string) bool {
	return containsMarker(lines, blockMarkers) || containsMarker(lines, denialMarkers)
}

// screenDenial reports a provider permission or policy error the pane shows as an error
// line (a line that starts with a denial marker, or an "Error:"/"API Error:" line naming
// one), so answer prose or a prompt quoting the words does not stop the worker.
func screenDenial(text string) bool {
	for _, line := range tailLines(text) {
		low := strings.ToLower(strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "■●✕⏺")))
		errorLine := false
		for _, prefix := range []string{"api error:", "error:"} {
			if strings.HasPrefix(low, prefix) {
				low, errorLine = strings.TrimSpace(strings.TrimPrefix(low, prefix)), true
			}
		}
		for _, marker := range denialMarkers {
			if strings.HasPrefix(low, marker) || errorLine && strings.Contains(low, marker) {
				return true
			}
		}
	}
	return false
}

const screenDenialAlert = "the provider denied a required permission or policy; resolve it before resuming"

func capacityProviderStop(lines []string) providerStop {
	switch {
	case capacityRecoveryDenied(lines):
		return providerAvailable
	case containsMarker(lines, crExhaustedMarkers):
		return providerSpent
	case containsMarker(lines, quotaMarkers), anyGeminiQuota(lines):
		return providerQuota
	case containsMarker(lines, capacityMarkers):
		return providerCapacity
	}
	return providerAvailable
}

// screenProviderErrors excludes ordinary answer prose and quoted diagnostics.
func screenProviderErrors(text string) []string {
	var errors []string
	for _, line := range tailLines(text) {
		if anchoredProviderError(line) {
			errors = append(errors, strings.TrimSpace(strings.TrimLeft(line, "■●✕⏺")))
		}
	}
	return errors
}

// anchoredProviderError accepts a vendor message only when it starts with a known marker
// (or is an "API Error:"/cr line or the Gemini banner), so prose that mentions one does not.
func anchoredProviderError(line string) bool {
	line = strings.TrimSpace(strings.TrimLeft(line, "■●✕⏺"))
	low := strings.ToLower(line)
	if geminiQuotaBanner(line) || strings.HasPrefix(low, "api error:") || strings.HasPrefix(low, "cr:") {
		return true
	}
	low = strings.TrimSpace(strings.TrimPrefix(low, "error:"))
	for _, markers := range [][]string{quotaMarkers, capacityMarkers} {
		for _, marker := range markers {
			if low == marker || strings.HasPrefix(low, marker+".") || strings.HasPrefix(low, marker+":") ||
				strings.HasPrefix(low, marker+" · ") {
				return true
			}
		}
	}
	return false
}

// capacityDelay is swappable by tests without shortening production backoffs.
var capacityDelay = func(n int) time.Duration {
	if n < 0 {
		n = 0
	}
	if n >= 4 {
		return 300 * time.Second
	}
	return (20 * time.Second) << n
}

func capacityBackoff(n int) time.Duration { return capacityDelay(n) }
func capacityMaxRetries() int {
	if n, err := strconv.Atoi(envOrch("CAPACITY_RETRIES")); err == nil && n >= 0 {
		return n
	}
	return 8
}

const capacityContinue = "The last turn stopped because the model was at capacity. Continue the contract from where you stopped; do not redo finished steps."

func capacityResumeText(name string) string { return promptMarker(name) + " " + capacityContinue }

// blockMarkers are Codex's cyber_policy interruptions. The classifier also fires on ordinary
// work (refactors, tests, git push) and ends the turn, so the pane sits idle without a result.
// Both apostrophe forms appear because the TUI prints a typographic one.
var blockMarkers = []string{
	"this content can't be shown", "this content can’t be shown",
	"we take extra care with some cybersecurity requests",
	"we take extra caution with cybersecurity requests",
	"some cybersecurity requests are still limited",
	"flagged for possible cybersecurity risk", "cyber_policy",
}

func blockText(s string) bool { return containsMarker(tailLines(s), blockMarkers) }

// blockDelay is swappable by tests. A policy stop is not load, so the backoff stays short.
var blockDelay = func(n int) time.Duration {
	if n < 0 {
		n = 0
	}
	if n >= 3 {
		return 120 * time.Second
	}
	return (15 * time.Second) << n
}

func blockBackoff(n int) time.Duration { return blockDelay(n) }

// A cyber_policy stop is a provider safety decision, not a capacity incident: orch
// never resumes, rephrases or forwards it on its own. The Head or user decides.
func blockMaxRetries() int { return 0 }

// idleNudges caps how often a worker that stopped without a result is told to go on.
func idleNudges() int {
	if n, err := strconv.Atoi(envOrch("IDLE_NUDGES")); err == nil && n >= 0 {
		return n
	}
	return 2
}

func idleNudgeText(name, result string) string {
	return promptMarker(name) + " You stopped before writing the result file " + result +
		". If the contract is finished, write the result with its status line now. If you are blocked, write it with status: blocked and the reason. Otherwise continue from the next unfinished step."
}

// Self-update timings. The automatic trigger launches a detached `orch update` when the
// stamp is older than autoUpdateInterval (ORCH_AUTO_UPDATE_INTERVAL overrides, Go duration).
const (
	autoUpdateInterval   = 6 * time.Hour
	updateGitTimeout     = 2 * time.Minute  // one git fetch/merge/status call
	updateInstallTimeout = 15 * time.Minute // one repository install command
)

func autoUpdateEvery() time.Duration {
	if d, err := time.ParseDuration(envOrch("AUTO_UPDATE_INTERVAL")); err == nil && d > 0 {
		return d
	}
	return autoUpdateInterval
}
