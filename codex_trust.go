package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var codexTrustTimeout = 15 * time.Second

var lookupCodexForTrust = func() (string, error) { return exec.LookPath("codex") }

type codexHook struct {
	Key         string
	Command     string
	SourcePath  string
	CurrentHash string
	TrustStatus string
}

type codexConfigEdit struct {
	KeyPath       string `json:"keyPath"`
	Value         any    `json:"value"`
	MergeStrategy string `json:"mergeStrategy"`
}

var codexHookKeySuffix = regexp.MustCompile(`^:[a-z_]+:[0-9]+:[0-9]+$`)
var codexHookHash = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// trustCodexHooks asks Codex to compute its trust hashes and edit only the state
// keys for the exact installed commands from this Codex home's hooks.json.
func trustCodexHooks(dir, bin string, timeout time.Duration, save func(string) error) ([]string, error) {
	codex, err := lookupCodexForTrust()
	if err != nil {
		return nil, err
	}
	dir, err = realPath(dir)
	if err != nil {
		return nil, err
	}
	config := filepath.Join(dir, "config.toml")
	checkConfig := func() error {
		info, err := os.Lstat(config)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil
		case err != nil:
			return err
		case !info.Mode().IsRegular():
			return fmt.Errorf("non-regular config preserved: %s", config)
		}
		return nil
	}
	if err := checkConfig(); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, codex, "app-server", "--stdio")
	cmd.Dir = dir
	// Override any account home inherited from the installer.
	cmd.Env = append(cmd.Environ(), "CODEX_HOME="+dir)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()

	send := json.NewEncoder(in).Encode
	recv := json.NewDecoder(out).Decode
	rpc := func(id int, method string, params, result any) error {
		err := send(map[string]any{"id": id, "method": method, "params": params})
		for err == nil {
			var response struct {
				ID     int
				Result json.RawMessage
				Error  *struct{ Code int }
			}
			if err = recv(&response); err != nil {
				break
			}
			if response.ID != id {
				continue
			}
			if response.Error != nil {
				return fmt.Errorf("%s: Codex RPC error %d", method, response.Error.Code)
			}
			err = json.Unmarshal(response.Result, result)
			break
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		return nil
	}

	var init struct{ CodexHome string }
	if err := rpc(1, "initialize", map[string]any{
		"clientInfo":   map[string]string{"name": "orch", "version": "1"},
		"capabilities": map[string]bool{"experimentalApi": true},
	}, &init); err != nil {
		return nil, err
	}
	if init.CodexHome != dir {
		return nil, fmt.Errorf("Codex did not acknowledge the requested home")
	}
	if err := send(map[string]string{"method": "initialized"}); err != nil {
		return nil, fmt.Errorf("initialized: %w", err)
	}
	var listed struct {
		Data []struct {
			Hooks  []codexHook
			Errors []json.RawMessage
		}
	}
	if err := rpc(2, "hooks/list", map[string][]string{"cwds": {dir}}, &listed); err != nil {
		return nil, err
	}

	hooksPath := filepath.Join(dir, "hooks.json")
	commands := []string{hookCommand(bin, "codex"), hookCommand(bin, "codex-prompt"), hookCommand(bin, "codex-stop")}
	owned := make(map[string]codexHook)
	for _, entry := range listed.Data {
		if len(entry.Errors) != 0 {
			return nil, fmt.Errorf("hooks/list reported hook discovery errors")
		}
		for _, hook := range entry.Hooks {
			if hook.SourcePath != hooksPath || !slices.Contains(commands, hook.Command) {
				continue
			}
			suffix, ok := strings.CutPrefix(hook.Key, hooksPath)
			if !ok || !codexHookKeySuffix.MatchString(suffix) || !codexHookHash.MatchString(hook.CurrentHash) {
				return nil, fmt.Errorf("hooks/list returned an invalid orch hook key or hash")
			}
			if prev, ok := owned[hook.Key]; ok && prev != hook {
				return nil, fmt.Errorf("hooks/list returned conflicting orch hook data")
			}
			owned[hook.Key] = hook
		}
	}
	if len(owned) == 0 {
		return nil, fmt.Errorf("hooks/list found no installed orch hooks")
	}
	var keys []string
	for key, hook := range owned {
		switch hook.TrustStatus {
		case "trusted":
		case "untrusted", "modified":
			keys = append(keys, key)
		default:
			return nil, fmt.Errorf("hooks/list returned an unknown orch hook trust status %q", hook.TrustStatus)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	slices.Sort(keys)
	edits := make([]codexConfigEdit, 0, 2*len(keys))
	for _, key := range keys {
		path := "hooks.state." + tomlString(key)
		edits = append(edits,
			codexConfigEdit{KeyPath: path + ".trusted_hash", Value: owned[key].CurrentHash, MergeStrategy: "replace"},
			codexConfigEdit{KeyPath: path + ".enabled", Value: true, MergeStrategy: "replace"},
		)
	}
	if err := checkConfig(); err != nil {
		return nil, err
	}
	if err := save(config); err != nil {
		return nil, err
	}
	if err := checkConfig(); err != nil {
		return nil, err
	}
	var written struct{ Status string }
	if err := rpc(3, "config/batchWrite", map[string]any{"filePath": config, "edits": edits}, &written); err != nil {
		return nil, err
	}
	if written.Status != "ok" {
		return nil, fmt.Errorf("config/batchWrite returned status %q", written.Status)
	}
	return keys, nil
}

func reportCodexHookTrust(rep *installReport, dir, bin string, save func(string) error) {
	keys, err := trustCodexHooks(dir, bin, codexTrustTimeout, save)
	switch {
	case err != nil:
		rep.add("Codex hook trust: %v", err)
		rep.add("Codex: trust new or changed orch hooks (including codex-stop) once on /hooks")
	case len(keys) == 0:
		rep.add("Codex hook trust: up to date")
	default:
		rep.add("Codex hook trust: trusted %d orch hook(s) (%s)", len(keys), strings.Join(keys, ", "))
	}
}
