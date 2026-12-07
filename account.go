package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Account selection is independent of any particular account manager.
//
//	same (default): pass the Head's own login variables to workers of the same provider.
//	hook:           run $ORCH_ACCOUNT_CMD <kind> <exclude-labels> and use its KEY=VALUE lines.
//	                LABEL=<id> names the account (for rotation and reports).
//
// Workers of another provider than the Head start with that CLI's default login.
type Account struct {
	Label string
	Env   []string
}

var providerVars = map[string][]string{
	"codex":  {"CODEX_HOME", "CR_CODEX_NO_DAEMON"},
	"claude": {"CLAUDE_CONFIG_DIR"},
	"agy":    {},
}

func sameAccount(kind string) Account {
	acc := Account{Label: "same"}
	for _, key := range providerVars[kind] {
		if v := os.Getenv(key); v != "" {
			acc.Env = append(acc.Env, key+"="+v)
		}
	}
	if len(acc.Env) == 0 {
		acc.Label = "default"
	}
	return acc
}

func hookAccount(kind string, exclude []string) (Account, error) {
	return hookAccountWith(envOrch("ACCOUNT_CMD"), kind, exclude)
}

// autoAccountCmd resolves the adapter used by --account auto: ORCH_ACCOUNT_CMD first,
// then the bundled orch-account-cr when a cr registry exists.
func autoAccountCmd() string {
	if c := envOrch("ACCOUNT_CMD"); c != "" {
		return c
	}
	home, _ := os.UserHomeDir()
	crHome := os.Getenv("CR_HOME")
	if crHome == "" {
		crHome = filepath.Join(home, ".local", "share", "cr")
	}
	if _, err := os.Stat(filepath.Join(crHome, "registry.json")); err != nil {
		return ""
	}
	for _, dir := range []string{".claude", ".codex"} {
		path := filepath.Join(home, dir, "skills", "orch", "scripts", "orch-account-cr")
		if st, err := os.Stat(path); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return shellArg(path)
		}
	}
	return ""
}

// autoAccount picks a hook account for codex/claude when an adapter resolves, and
// otherwise falls back to the Head login. The second value explains a fallback.
func autoAccount(kind string, exclude []string) (Account, string) {
	if kind != "codex" && kind != "claude" {
		return sameAccount(kind), ""
	}
	cmd := autoAccountCmd()
	if cmd == "" {
		return sameAccount(kind), "account auto: same fallback: no account adapter"
	}
	acc, err := hookAccountWith(cmd, kind, exclude)
	if err != nil {
		return sameAccount(kind), "account auto: same fallback: " + err.Error()
	}
	return acc, ""
}

// authFailure reports provider output that shows the account's login is unusable.
func authFailure(raw string) bool {
	low := strings.ToLower(raw)
	for _, marker := range []string{
		"401 unauthorized", "token_revoked", "refresh token was revoked",
		"please log out and sign in again", "invalid api key", "please run /login",
		"oauth token has expired", `"status":401`,
	} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return strings.Contains(low, "refresh token") && strings.Contains(low, "revoked")
}

// authFailureLines looks for login rejections only in error signals: error
// events of the JSON stream and plain (non-JSON) log lines. Answer events are
// skipped so a reply that merely mentions "401 Unauthorized" does not count.
func authFailureLines(raw []byte) bool {
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev map[string]any
		if line[0] != '{' || json.Unmarshal(line, &ev) != nil {
			if authFailure(string(line)) {
				return true
			}
			continue
		}
		typ, _ := ev["type"].(string)
		sub, _ := ev["subtype"].(string)
		isErr, _ := ev["is_error"].(bool)
		if typ != "error" && typ != "turn.failed" && !isErr && !strings.HasPrefix(sub, "error") {
			continue
		}
		if st, ok := ev["status"].(float64); ok && st == 401 {
			return true
		}
		for _, k := range []string{"message", "error", "result"} {
			text := ""
			switch v := ev[k].(type) {
			case string:
				text = v
			case map[string]any:
				b, _ := json.Marshal(v)
				text = string(b)
			}
			if text != "" && (authFailure(text) || strings.Contains(strings.ToLower(text), "unauthorized")) {
				return true
			}
		}
	}
	return false
}

// shouldRotateAccount reports whether a finished attempt failed on a rejected
// login and there is still budget left for one attempt on another account.
func shouldRotateAccount(res execResult, raw []byte, mode, label string, elapsed, budget time.Duration) bool {
	if res.Interrupted || res.Timed || res.Code == 0 {
		return false
	}
	if mode != "auto" && mode != "hook" || label == "same" || label == "default" {
		return false
	}
	return authFailureLines(raw) && elapsed < budget
}

func hookAccountWith(cmdline, kind string, exclude []string) (Account, error) {
	if cmdline == "" {
		return Account{}, fmt.Errorf("ORCH_ACCOUNT_CMD is not set")
	}
	args := []string{"-c", cmdline + ` "$@"`, "orch-account", kind, strings.Join(exclude, ",")}
	out, err := boundedControl("sh", args, os.Environ(), controlTimeout)
	if err != nil {
		return Account{}, fmt.Errorf("ORCH_ACCOUNT_CMD failed: %w", err)
	}
	acc := Account{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		key, val, ok := strings.Cut(line, "=")
		if !ok || key == "" {
			continue
		}
		if key == "LABEL" {
			acc.Label = val
			continue
		}
		acc.Env = append(acc.Env, key+"="+val)
	}
	if acc.Label == "" {
		return Account{}, fmt.Errorf("ORCH_ACCOUNT_CMD returned no LABEL (no available account)")
	}
	for _, x := range exclude {
		if x == acc.Label {
			return Account{}, fmt.Errorf("ORCH_ACCOUNT_CMD returned excluded account %s (no other available account)", acc.Label)
		}
	}
	return acc, nil
}

func pickAccount(mode, kind string, exclude []string) (Account, error) {
	switch mode {
	case "", "same":
		return sameAccount(kind), nil
	case "auto":
		acc, _ := autoAccount(kind, exclude)
		return acc, nil
	case "hook", "best":
		return hookAccount(kind, exclude)
	}
	return Account{}, fmt.Errorf("unknown --account %q (auto|same|hook)", mode)
}

func envHas(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}
