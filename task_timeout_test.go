package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTaskTimeoutFlagUnits(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
		err  string
	}{
		{"0", 0, ""}, {"5000", 5000, ""}, {"570000", 570000, ""}, {"90s", 90000, ""},
		{"5m", 300000, ""}, {"1500ms", 1500, ""}, {"240ms", 240, ""}, {"0s", 0, ""},
		{"240", 0, "--timeout 240 would stop after 240 ms"}, {"4999", 0, "would stop after 4999 ms"},
		{"1", 0, "would stop after 1 ms"}, {"-5", 0, "negative"}, {"abc", 0, "--timeout abc"},
		{"1.5", 0, "--timeout 1.5"}, {"10x", 0, "--timeout 10x"},
		{"9223372036854", 9223372036854, ""}, {"9223372036855", 0, "the value is too large"},
		{"999999999999999999999999", 0, "the value is too large"},
		{"9223372036854775807ns", 0, "whole number of milliseconds"},
		{"2562047h", 2562047 * 3600000, ""}, {"2562048h", 0, "--timeout 2562048h"},
		{"2562047h47m16s854ms", 9223372036854, ""},
	} {
		var f timeoutFlag
		err := f.Set(tc.in)
		if tc.err == "" && (err != nil || int(f) != tc.want) {
			t.Errorf("%s: got %d %v, want %d", tc.in, f, err, tc.want)
		}
		if tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err=%v, want %q", tc.in, err, tc.err)
		}
	}
	// The commands refuse a sub-5 s bare value before doing anything.
	for _, kind := range []string{"ask", "do", "test"} {
		taskEnv(t)
		var out, errout bytes.Buffer
		args := []string{kind, "--timeout", "240", "--model", "claude-low-h", "x"}
		if kind == "test" {
			args = []string{kind, "--timeout", "240", "true"}
		}
		code := run(args, strings.NewReader(""), &out, &errout)
		if code != 2 || !strings.Contains(errout.String(), "--timeout 240 would stop after 240 ms") {
			t.Errorf("%s: code=%d stderr=%s", kind, code, errout.String())
		}
	}
}

func TestTestTaskStoresItsLimit(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"--timeout", "1500ms"}, 1500},
		{[]string{}, int(defaultTaskLimit("test") / time.Millisecond)}, // the default limit, as ask and do store it
	} {
		taskEnv(t)
		dir := taskRepo(t)
		r, err := newRun("test limit", "direct", "", "", true)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("ORCH_RUN", r.ID)
		args := append([]string{"test", "--cwd", dir, "--fresh", "--json"}, tc.args...)
		args = append(args, "true")
		var out, stderr bytes.Buffer
		if code := run(args, strings.NewReader(""), &out, &stderr); code != 0 {
			t.Fatalf("%v: code=%d stderr=%s", tc.args, code, stderr.String())
		}
		var reported Task
		if err := json.Unmarshal(out.Bytes(), &reported); err != nil {
			t.Fatalf("%v: %v output=%s", tc.args, err, out.String())
		}
		stored, err := readTask(r.ID, reported.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.TimeoutMS != tc.want {
			t.Errorf("%v: stored TimeoutMS=%d, want %d", tc.args, stored.TimeoutMS, tc.want)
		}
	}
}
