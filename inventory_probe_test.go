package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func fakeInventory(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "herdr-app"), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// The fake inventory command starts a long-lived child and then blocks without
// answering. Both are scripts inside the attempt's own directory, so pgrep -f on that
// directory lists every process the attempt left behind, whatever its pid.
func TestInventoryProbeStopsAtDeadline(t *testing.T) {
	appTest(t)
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep is not on PATH; survivors cannot be found by marker")
	}
	appRun = defaultAppRun
	var lastOut []byte
	var lastErr error
	appRunBounded = func(deadline time.Time, args ...string) ([]byte, error) {
		lastOut, lastErr = defaultAppRunBounded(deadline, args...)
		return lastOut, lastErr
	}
	for _, limit := range []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second} {
		dir := t.TempDir()
		ready := filepath.Join(dir, "ready")
		child := filepath.Join(dir, "child.sh")
		if err := os.WriteFile(child, []byte("#!/bin/sh\n: > \""+ready+"\"\nwhile :; do sleep 1; done\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "herdr-app"), []byte("#!/bin/sh\n\""+child+"\" &\nwhile :; do sleep 1; done\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		start := time.Now()
		deadline := start.Add(limit)
		if inventoryMissesBy("tw", deadline) {
			t.Fatal("a probe that never answered must not count as missing")
		}
		if took := time.Since(start); took > limit+probeReturnSlack {
			t.Fatalf("probe ran %s past a %s deadline", took, limit)
		}
		if listing := survivors(t, dir); listing != "" {
			t.Fatalf("processes of the attempt outlived the probe:\n%s", listing)
		}
		if readyBefore(ready, deadline) {
			return
		}
		t.Logf("deadline %s inconclusive: the child did not start before the deadline; probe error %v, output %q", limit, lastErr, lastOut)
	}
	t.Fatal("no attempt started its child before the deadline; the scenario proved nothing")
}

// readyBefore reports whether the ready file exists and was written before the deadline.
func readyBefore(ready string, deadline time.Time) bool {
	info, err := os.Stat(ready)
	return err == nil && info.ModTime().Before(deadline)
}

// probeReturnSlack is how long after its deadline the probe may still take to return.
const probeReturnSlack = 1500 * time.Millisecond

// survivors polls for up to one second and returns what pgrep still lists for dir.
func survivors(t *testing.T, dir string) string {
	t.Helper()
	end := time.Now().Add(time.Second)
	for {
		out, err := exec.Command("pgrep", "-fl", regexp.QuoteMeta(dir)).CombinedOutput()
		listing := strings.TrimSpace(string(out))
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("pgrep failed: %v\n%s", err, out)
			}
			listing = ""
		}
		if listing == "" || !time.Now().Before(end) {
			return listing
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestInventoryProbeAnswers(t *testing.T) {
	appTest(t)
	appRun, appRunBounded = defaultAppRun, defaultAppRunBounded
	fakeInventory(t, `echo '{"spaces":[{"id":"s","tabs":[{"id":"t","terminals":[{"terminal":"here","pane":"p"}]}]}]}'`)
	deadline := time.Now().Add(10 * time.Second)
	if !inventoryMissesBy("gone", deadline) {
		t.Fatal("an answered inventory without the terminal must count as missing")
	}
	if inventoryMissesBy("here", deadline) {
		t.Fatal("a listed terminal is not missing")
	}
}
