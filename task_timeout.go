package main

import (
	"fmt"
	"strconv"
	"time"
)

// minBareTimeoutMS is the smallest bare --timeout value accepted for ask, do and test.
// A smaller bare number is almost always seconds written without a unit.
const minBareTimeoutMS = 5000

// timeoutFlag is the --timeout of ask, do and test: a bare integer of milliseconds, or a
// Go duration with a unit. 0 means the default limit.
type timeoutFlag int

func (f *timeoutFlag) String() string { return strconv.Itoa(int(*f)) }

func (f *timeoutFlag) Set(s string) error {
	ms, err := parseTaskTimeout(s)
	if err != nil {
		return err
	}
	*f = timeoutFlag(ms)
	return nil
}

func parseTaskTimeout(s string) (int, error) {
	if n, err := strconv.Atoi(s); err == nil {
		switch {
		case n < 0:
			return 0, fmt.Errorf("--timeout %s: the value must not be negative", s)
		case n > 0 && n < minBareTimeoutMS:
			return 0, fmt.Errorf("--timeout %d would stop after %d ms: the value is in milliseconds; write %ds, %dms or a duration such as 5m", n, n, n, n)
		}
		return n, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("--timeout %s: use milliseconds, or a duration such as 90s or 5m", s)
	}
	if d < 0 {
		return 0, fmt.Errorf("--timeout %s: the value must not be negative", s)
	}
	if d%time.Millisecond != 0 {
		return 0, fmt.Errorf("--timeout %s: the value must be a whole number of milliseconds", s)
	}
	return int(d / time.Millisecond), nil
}
