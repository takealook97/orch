package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const maxMeasureLogBytes = 1 << 20

var spawnHeadMeasure = func(exe string, args []string, log *os.File) error {
	input, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer input.Close()
	cmd := exec.Command(exe, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func stopHook(data []byte) int { return providerStopHook(data, "claude") }

// providerStopHook spawns the detached collector; Claude keeps its original
// argument list and Codex adds --provider codex.
func providerStopHook(data []byte, provider string) int {
	if envOrch("ROLE") == "worker" || envOrch("AUTO_MEASURE") == "0" {
		return 0
	}
	var in struct {
		Session    string `json:"session_id"`
		Transcript string `json:"transcript_path"`
	}
	if json.Unmarshal(data, &in) != nil || in.Session == "" || !filepath.IsAbs(in.Transcript) {
		return 0
	}
	if os.MkdirAll(orchHome(), 0700) != nil {
		return 0
	}
	home, err := resolvedOrchHome()
	if err != nil {
		return 0
	}
	logPath := filepath.Join(home, "measure.log")
	flags := os.O_APPEND | os.O_CREATE | os.O_WRONLY | syscall.O_NOFOLLOW
	if info, err := os.Lstat(logPath); err == nil && info.Mode().IsRegular() && info.Size() > maxMeasureLogBytes {
		flags = os.O_TRUNC | os.O_CREATE | os.O_WRONLY | syscall.O_NOFOLLOW
	}
	log, err := os.OpenFile(logPath, flags, 0600)
	if err != nil {
		return 0
	}
	defer log.Close()
	exe, err := os.Executable()
	if err != nil {
		return 0
	}
	args := []string{"__measure-head", "--session", in.Session, "--session-file", in.Transcript}
	if provider == "codex" {
		args = append(args, "--provider", "codex")
	}
	_ = spawnHeadMeasure(exe, args, log)
	return 0
}

func measureHeadCommand(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("__measure-head", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	session := fs.String("session", "", "")
	file := fs.String("session-file", "", "")
	provider := fs.String("provider", "claude", "")
	err := fs.Parse(args)
	if err != nil || fs.NArg() != 0 || *session == "" || !filepath.IsAbs(*file) || *provider != "claude" && *provider != "codex" {
		err = fmt.Errorf("requires --session, absolute --session-file and --provider claude|codex")
	} else {
		// Reuse the public collector's validation, parsing, locking and dedupe path.
		err = collectUsageCommand([]string{"--provider", *provider, "--session", *session, "--session-file", *file, "--subject", "head", "--entity", "head", "--period", *session, "--phase", "session"}, io.Discard)
		// Both stores are attempted even when parsing or persistence in one fails.
		summaryErr := collectProviderHeadSessionFile(*session, *file, *provider)
		if summaryErr != nil {
			summaryErr = fmt.Errorf("head summary: %w", summaryErr)
		}
		err = errors.Join(err, summaryErr)
	}
	if err != nil {
		// Session comes from hook input; keep even invalid identities on one log line.
		safeSession := strings.Map(func(r rune) rune {
			if r <= ' ' || r == 127 {
				return '_'
			}
			return r
		}, *session)
		fmt.Fprintf(stderr, "%s measure-head session=%s error=%s\n", time.Now().Format(time.RFC3339), safeSession, strings.Join(strings.Fields(err.Error()), " "))
		return 1
	}
	return 0
}

// collectProviderHeadSessionFile routes Codex rollouts to the Codex collector
// and everything else to the Claude collector, sharing persistence.
func collectProviderHeadSessionFile(session, file, provider string) error {
	if provider != "codex" {
		return collectHeadSessionFile(session, file)
	}
	f, err := os.Open(file)
	if err != nil {
		return fmt.Errorf("cannot open head transcript file")
	}
	defer f.Close()
	h, err := collectCodexHeadSession(session, f)
	if err != nil {
		return err
	}
	return recordHeadSession(h)
}
