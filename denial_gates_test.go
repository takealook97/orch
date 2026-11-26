package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const deniedScreen = "■ Permission denied: write to /etc/hosts is not allowed\n› "

func TestScreenDenialIgnoresQuotedProse(t *testing.T) {
	for _, s := range []string{
		"The doc says to report Permission denied errors to the Head.\n› ",
		"[orch worker b] if you see permission denied, stop\n› ",
		"• Selected model is at capacity. Please try a different model.\n› ",
	} {
		if screenDenial(s) {
			t.Fatalf("prose read as denial: %q", s)
		}
	}
	for _, s := range []string{deniedScreen, "Error: request failed: permission_denied\n› ", "API Error: 403 access denied\n"} {
		if !screenDenial(s) {
			t.Fatalf("denial missed: %q", s)
		}
	}
}

func TestWaitRolloutCapacityWithScreenDenialNeverResumes(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprint(fallback), func(t *testing.T) {
			r, w, texts := rolloutFixture(t, deniedScreen, rolloutStarted, rolloutError("Selected model is at capacity."))
			old := capacityDelay
			capacityDelay = func(int) time.Duration { return time.Millisecond }
			t.Cleanup(func() { capacityDelay = old })
			out, err := waitWorkers(r.ID, []string{w.Name}, 2*time.Second, fallback)
			if err != nil || len(out) != 1 || out[0].Status != "blocked" || out[0].Detail != screenDenialAlert {
				t.Fatalf("%+v %v", out, err)
			}
			got, _ := loadRun(r.ID)
			if len(*texts) != 0 || got.worker(w.Name).CapacityRetries != 0 || len(got.Workers) != 1 {
				t.Fatalf("texts %q workers %+v", *texts, got.Workers)
			}
		})
	}
}

func TestReaperRolloutCapacityWithScreenDenialNeverResumes(t *testing.T) {
	r, w, texts := rolloutFixture(t, deniedScreen, rolloutStarted, rolloutError("Selected model is at capacity."))
	old := capacityDelay
	capacityDelay = func(int) time.Duration { return 0 }
	t.Cleanup(func() { capacityDelay = old })
	rp := newReaper(r.ID)
	var log strings.Builder
	for i := 0; i < 3; i++ {
		if _, err := rp.once(&log); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := loadRun(r.ID)
	if b := got.worker(w.Name); len(*texts) != 0 || b.CapacityRetries != 0 || b.Alert != screenDenialAlert {
		t.Fatalf("worker %+v texts %q log %s", b, *texts, log.String())
	}
}

func TestReaperIdleScreenDenialNeverNudges(t *testing.T) {
	for _, tc := range []struct {
		screen    string
		wantSends int32
	}{
		{deniedScreen + "\n• Selected model is at capacity. Please try a different model.\n› ", 0},
		{"Note: Permission denied errors go in the report.\n› ", 1}, // quoted prose still nudged
	} {
		r, w, sends, _ := blockFixture(t, tc.screen)
		t.Setenv("ORCH_IDLE_NUDGES", "1")
		_ = withRun(r.ID, func(x *Run) error { x.worker(w.Name).Prompted = time.Now(); return nil })
		rp := newReaper(r.ID)
		var log strings.Builder
		for i := 0; i < 3; i++ {
			if _, err := rp.once(&log); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Millisecond)
		}
		if sends.Load() != tc.wantSends {
			t.Fatalf("screen %q sends %d log %s", tc.screen, sends.Load(), log.String())
		}
	}
}

func TestWaitIdleScreenDenialNeverNudges(t *testing.T) {
	r, w, sends, _ := blockFixture(t, deniedScreen)
	_ = withRun(r.ID, func(x *Run) error { x.worker(w.Name).Prompted = time.Now(); return nil })
	out, err := waitWorkers(r.ID, []string{w.Name}, time.Second, true)
	if err != nil || len(out) != 1 || out[0].Status != "blocked" || sends.Load() != 0 {
		t.Fatalf("%+v %v sends %d", out, err, sends.Load())
	}
}

func TestTaskStructuredDenialBeatsCapacityResume(t *testing.T) {
	for _, mode := range []string{"denied", "capacity"} {
		t.Run(mode, func(t *testing.T) {
			taskEnv(t)
			t.Setenv("ORCH_CAPACITY_RETRIES", "2")
			old := capacityDelay
			capacityDelay = func(int) time.Duration { return time.Millisecond }
			t.Cleanup(func() { capacityDelay = old })
			dir := t.TempDir()
			argsLog := filepath.Join(dir, "args")
			script := fmt.Sprintf("echo call >> %q\necho '{\"thread_id\":\"session-one\"}'\n", argsLog)
			if mode == "denied" {
				script += "echo '{\"type\":\"tool\",\"denied_actions\":[\"write /etc/hosts\"]}'\n"
			}
			script += "echo '" + capacityScreen + "'\nexit 1\n"
			fakeCLI(t, "codex", script)
			task, err := newTask("ask", "codex-low-h", "do it", dir)
			if err != nil {
				t.Fatal(err)
			}
			task.TimeoutMS = 30000
			if err = runTask(task); err != nil {
				t.Fatal(err)
			}
			calls, _ := os.ReadFile(argsLog)
			want := map[string]int{"denied": 1, "capacity": 3}[mode]
			if n := strings.Count(string(calls), "call"); n != want || task.Status != "failed" {
				t.Fatalf("calls %d task %+v", n, task)
			}
		})
	}
}
