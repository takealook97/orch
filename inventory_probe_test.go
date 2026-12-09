package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

func readPids(t *testing.T, path string) []int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("pid file missing: %v", err)
	}
	var pids []int
	for _, f := range strings.Fields(string(b)) {
		n, err := strconv.Atoi(f)
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, n)
	}
	return pids
}

func processGone(pid int) bool {
	if !pidAlive(pid) {
		return true
	}
	state, _ := psState(pid)
	return strings.Contains(state, "Z")
}

// A fake command that never published its pid file proves nothing about killing its
// descendants, so the scenario repeats: an attempt without a pid file is inconclusive.
func TestInventoryProbeStopsAtDeadline(t *testing.T) {
	appTest(t)
	appRun, appRunBounded = defaultAppRun, defaultAppRunBounded
	const attempts = 3
	for attempt := 1; attempt <= attempts; attempt++ {
		pids := filepath.Join(t.TempDir(), "pids")
		fakeInventory(t, `echo $$ > "`+pids+`"
sleep 30 &
echo $! >> "`+pids+`"
wait`)
		start := time.Now()
		missed := inventoryMissesBy("tw", time.Now().Add(5*time.Second))
		if missed {
			t.Fatal("a probe that never answered must not count as missing")
		}
		if took := time.Since(start); took > 12*time.Second {
			t.Fatalf("probe ran %s past a 5s deadline", took)
		}
		b, err := os.ReadFile(pids)
		if err != nil {
			t.Logf("attempt %d inconclusive: pid file missing after the probe: %v", attempt, err)
			continue
		}
		recorded := readPids(t, pids)
		if len(recorded) != 2 {
			t.Logf("attempt %d inconclusive: pid file holds %q", attempt, b)
			continue
		}
		limit := time.Now().Add(5 * time.Second)
		for _, pid := range recorded {
			for !processGone(pid) && time.Now().Before(limit) {
				time.Sleep(20 * time.Millisecond)
			}
			if !processGone(pid) {
				t.Fatalf("pid %d outlived the probe", pid)
			}
		}
		return
	}
	t.Fatalf("no attempt published its pid file in %d tries; the scenario proved nothing", attempts)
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

func psState(pid int) (string, error) {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return string(out), err
}
