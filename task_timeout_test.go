package main

import (
	"bytes"
	"strings"
	"testing"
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
