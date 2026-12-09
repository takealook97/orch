package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func closeEvents(t *testing.T, runID string) []string {
	t.Helper()
	r, err := loadRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range r.Events {
		out = append(out, e.What)
	}
	return out
}

func eventsWith(events []string, prefix string) []string {
	var out []string
	for _, e := range events {
		if strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}

func legacyCloseFixture(t *testing.T, live bool) (*Run, *fakeHerd) {
	t.Helper()
	t.Setenv("ORCH_HOME", t.TempDir())
	t.Setenv("ORCH_RUN", "")
	t.Setenv("ORCH_MUX", "herdr")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	r, err := createRun("actor", "light", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := withRun(r.ID, func(x *Run) error {
		x.Workers = append(x.Workers, &Worker{Name: "a", Pane: "w1:p2", Status: "prompted", Result: x.resultPath("a")})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fake := &fakeHerd{panes: []string{"w1:p1"}, agents: map[string]string{}}
	if live {
		fake.panes = append(fake.panes, "w1:p2")
	}
	previous := herdrRun
	t.Cleanup(func() { herdrRun = previous })
	herdrRun = fake.run
	return r, fake
}

type countingHerd struct {
	*fakeHerd
	mu     sync.Mutex
	closes int
}

func (c *countingHerd) run(args ...string) ([]byte, error) {
	if len(args) >= 2 && args[0] == "pane" && args[1] == "close" {
		c.mu.Lock()
		c.closes++
		c.mu.Unlock()
	}
	return c.fakeHerd.run(args...)
}

func TestCloseEventRecordsActor(t *testing.T) {
	pid := os.Getpid()
	t.Run("collect", func(t *testing.T) {
		r, fake := legacyCloseFixture(t, true)
		if err := closeWorker(r.ID, "a", "collect"); err != nil {
			t.Fatal(err)
		}
		got := eventsWith(closeEvents(t, r.ID), "close ")
		want := fmt.Sprintf("close a pane=w1:p2 by=collect pid=%d", pid)
		if len(got) != 1 || got[0] != want || fake.live("w1:p2") {
			t.Fatalf("events %q, want one %q", got, want)
		}
	})
	t.Run("actors", func(t *testing.T) {
		for _, actor := range []string{"fallback", "run-end", "close", "abort", "dag", "reap", "wait"} {
			t.Run(actor, func(t *testing.T) {
				r, _ := legacyCloseFixture(t, true)
				if err := closeWorkerAs(r.ID, "a", "", actor); err != nil {
					t.Fatal(err)
				}
				events := closeEvents(t, r.ID)
				want := fmt.Sprintf("close a pane=w1:p2 by=%s pid=%d", actor, pid)
				if got := eventsWith(events, "close "); len(got) != 1 || got[0] != want {
					t.Fatalf("events %q, want %q", got, want)
				}
				saved, _ := loadRun(r.ID)
				reaped := len(eventsWith(events, "reap a")) == 1
				if (actor == "reap") != saved.worker("a").Reaped || (actor == "reap") != reaped {
					t.Fatalf("reap marking for %s: reaped=%v events=%q", actor, saved.worker("a").Reaped, events)
				}
			})
		}
	})
	t.Run("app already gone", func(t *testing.T) {
		appTest(t)
		t.Setenv("ORCH_ROLE", "")
		t.Setenv("ORCH_RUN", "")
		appRun = func(args ...string) ([]byte, error) { return appLS(`{"terminal":"th","pane":"ph"}`), nil }
		var calls []string
		hcRun = func(args ...string) ([]byte, error) {
			calls = append(calls, args[0])
			return nil, errHCNotFound
		}
		hcRPC = func(method string, params any) (json.RawMessage, error) {
			return json.RawMessage(`{"value":{"spaces":[{"id":"s","tabs":[{"id":"tab","root":{"type":"row","id":"tab","children":[` + appHeadBlock + `]}}]}]}}`), nil
		}
		r, err := createRun("test", "light", "", "")
		if err != nil {
			t.Fatal(err)
		}
		r.Workers = []*Worker{{Name: "w", Pane: "pw", Terminal: "tw", Tab: "tab", Status: "running"}}
		if err = saveRun(r); err != nil {
			t.Fatal(err)
		}
		if err = closeWorker(r.ID, "w", "collect"); err != nil {
			t.Fatal(err)
		}
		for _, c := range calls {
			if c == "kill" || c == "rm" {
				t.Fatalf("hc %s called for an absent terminal: %v", c, calls)
			}
		}
		saved, _ := loadRun(r.ID)
		w := saved.worker("w")
		got := eventsWith(closeEvents(t, r.ID), "close ")
		if w.Pane != "" || w.Closed.IsZero() || len(got) != 1 || !strings.HasSuffix(got[0], " already-gone") {
			t.Fatalf("worker %+v events %q", w, got)
		}
	})
	t.Run("legacy already gone", func(t *testing.T) {
		r, fake := legacyCloseFixture(t, false)
		counter := &countingHerd{fakeHerd: fake}
		herdrRun = counter.run
		if err := closeWorker(r.ID, "a", "close"); err != nil {
			t.Fatal(err)
		}
		got := eventsWith(closeEvents(t, r.ID), "close ")
		want := fmt.Sprintf("close a pane=w1:p2 by=close pid=%d already-gone", pid)
		if len(got) != 1 || got[0] != want || counter.closes != 0 {
			t.Fatalf("events %q closes=%d, want %q", got, counter.closes, want)
		}
	})
	t.Run("abort with pane", func(t *testing.T) {
		r, _ := legacyCloseFixture(t, true)
		abortWorker(r.ID, "a", errors.New("boom"))
		got := eventsWith(closeEvents(t, r.ID), "start failed ")
		if len(got) != 1 || got[0] != "start failed a: boom (pane cleaned: <nil>)" {
			t.Fatalf("events %q", got)
		}
	})
	t.Run("abort without pane", func(t *testing.T) {
		r, _ := legacyCloseFixture(t, false)
		_ = withRun(r.ID, func(x *Run) error { x.worker("a").Pane = ""; return nil })
		abortWorker(r.ID, "a", errors.New("boom"))
		got := eventsWith(closeEvents(t, r.ID), "start failed ")
		saved, _ := loadRun(r.ID)
		if len(got) != 1 || got[0] != "start failed a: boom (pane already closed by another process)" || saved.worker("a").FailCause != FailStartFailed {
			t.Fatalf("events %q worker %+v", got, saved.worker("a"))
		}
	})
}

func TestAppWaitReadyFailsFastWhenTerminalGone(t *testing.T) {
	setup := func(t *testing.T, timeout time.Duration, replies func(n int) ([]byte, error)) {
		appTest(t)
		timings.ReadyTimeout = timeout
		timings.ReadyPoll = 2 * time.Millisecond
		n := 0
		hcRun = func(args ...string) ([]byte, error) {
			if args[0] == "get" {
				n++
				return replies(n)
			}
			return []byte(`{}`), nil
		}
		appRun = func(args ...string) ([]byte, error) { return appLS(`{"terminal":"th","pane":"ph"}`), nil }
	}
	timed := func(t *testing.T) error {
		start := time.Now()
		err := appWaitReady("tw", "/cwd")
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("took %s", d)
		}
		return err
	}
	t.Run("seen then gone", func(t *testing.T) {
		setup(t, 30*time.Second, func(n int) ([]byte, error) {
			if n <= 2 {
				return []byte(`{"address":"tw","state":"live"}`), nil
			}
			return nil, errHCNotFound
		})
		if err := timed(t); err == nil || !strings.Contains(err.Error(), "disappeared during startup") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("never seen", func(t *testing.T) {
		setup(t, 30*time.Second, func(int) ([]byte, error) { return nil, errHCNotFound })
		if err := timed(t); err == nil || !strings.Contains(err.Error(), "disappeared during startup") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("late appearance", func(t *testing.T) {
		setup(t, 30*time.Second, func(n int) ([]byte, error) {
			if n <= 2 {
				return nil, errHCNotFound
			}
			return []byte(`{"address":"tw","state":"live","status":{"state":"idle"}}`), nil
		})
		if err := timed(t); err != nil {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("other lookup error", func(t *testing.T) {
		setup(t, 30*time.Millisecond, func(int) ([]byte, error) { return nil, errors.New("socket down") })
		if err := timed(t); err == nil || !strings.Contains(err.Error(), "not ready (login or folder trust") || strings.Contains(err.Error(), "disappeared") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("finished", func(t *testing.T) {
		setup(t, 30*time.Second, func(int) ([]byte, error) {
			return []byte(`{"address":"tw","state":"finished","exit_code":1}`), nil
		})
		if err := timed(t); err == nil || !strings.Contains(err.Error(), "exited before the agent registered") {
			t.Fatalf("err %v", err)
		}
	})
}
