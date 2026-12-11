package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const fakeTrustHash = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

const foreignTrustConfig = `# user config
model = "gpt-5"

[hooks.state."/foreign/hooks.json:stop:0:0"]
trusted_hash = "old" # user comment
enabled = false
`

func TestCodexInstallTrust(t *testing.T) {
	for _, mode := range []string{"untrusted", "modified", "trusted", "no binary", "exit", "timeout", "symlink"} {
		t.Run(mode, func(t *testing.T) {
			homeDir, err := realPath(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", homeDir)
			t.Setenv("ORCH_HOME", filepath.Join(homeDir, ".orch"))
			accountDir := t.TempDir()
			t.Setenv("CODEX_HOME", accountDir)
			dir := filepath.Join(homeDir, ".codex")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			repo := t.TempDir()
			if err := os.Mkdir(filepath.Join(repo, "skill"), 0700); err != nil {
				t.Fatal(err)
			}
			writeTrustFixture(t, filepath.Join(repo, "skill", "SKILL.md"), "test")
			config := filepath.Join(dir, "config.toml")
			key := filepath.Join(dir, "hooks.json") + ":stop:1:0"
			original := foreignTrustConfig
			switch mode {
			case "trusted":
				original += fakeTrustTable(key)
			case "modified":
				original += strings.Replace(fakeTrustTable(key), fakeTrustHash, "sha256:"+strings.Repeat("a", 64), 1)
			}
			target := config
			if mode == "symlink" {
				target = filepath.Join(t.TempDir(), "other.toml")
				if err := os.Symlink(target, config); err != nil {
					t.Fatal(err)
				}
			}
			writeTrustFixture(t, target, original)
			fakeDir := t.TempDir()
			t.Setenv("ORCH_TEST_CODEX_TRUST", mode)
			t.Setenv("ORCH_TEST_CODEX_TRUST_BINARY", os.Args[0])
			if mode != "no binary" {
				fake := filepath.Join(fakeDir, "codex")
				writeTrustFixture(t, fake, "#!/bin/sh\nexec \"$ORCH_TEST_CODEX_TRUST_BINARY\" -test.run='^TestFakeCodexTrustServer$'\n")
				if err := os.Chmod(fake, 0700); err != nil {
					t.Fatal(err)
				}
				old := lookupCodexForTrust
				lookupCodexForTrust = func() (string, error) { return fake, nil }
				t.Cleanup(func() { lookupCodexForTrust = old })
			}
			if mode == "timeout" {
				old := codexTrustTimeout
				codexTrustTimeout = 100 * time.Millisecond
				t.Cleanup(func() { codexTrustTimeout = old })
			}
			wantReport := map[string]string{
				"untrusted": "Codex hook trust: trusted 1 orch hook(s) (" + key + ")",
				"modified":  "Codex hook trust: trusted 1 orch hook(s) (" + key + ")",
				"trusted":   "Codex hook trust: up to date",
				"no binary": "executable file not found",
				"exit":      "initialize:",
				"timeout":   "context deadline exceeded",
				"symlink":   "non-regular config preserved",
			}[mode]
			rep, err := install(repo, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, "hooks.json")); err != nil {
				t.Fatalf("user home hooks: %v", err)
			}
			if entries, err := os.ReadDir(accountDir); err != nil || len(entries) != 0 {
				t.Fatalf("account home entries = %v, err = %v", entries, err)
			}
			log := strings.Join(rep.lines, "\n")
			if !strings.Contains(log, wantReport) {
				t.Fatalf("expected %q in\n%s", wantReport, log)
			}
			fallback := mode != "untrusted" && mode != "modified" && mode != "trusted"
			if strings.Contains(log, "once on /hooks") != fallback {
				t.Fatalf("fallback = %t, report:\n%s", fallback, log)
			}
			want := original
			wantBackups := 0
			if mode == "untrusted" || mode == "modified" {
				want = foreignTrustConfig + fakeTrustTable(key)
				wantBackups = 1
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != want {
				t.Fatalf("config = %q, err = %v, want %q", got, err, want)
			}
			if mode == "symlink" {
				if got, err := os.Readlink(config); err != nil || got != target {
					t.Fatalf("symlink = %q, err = %v", got, err)
				}
			}
			var backups []string
			err = filepath.WalkDir(filepath.Join(orchHome(), "backups"), func(path string, entry os.DirEntry, err error) error {
				if err == nil && entry.Name() == "config.toml" {
					backups = append(backups, path)
				}
				return err
			})
			if (err != nil && !os.IsNotExist(err)) || len(backups) != wantBackups {
				t.Fatalf("config backups = %v, err = %v, want %d", backups, err, wantBackups)
			}
			if len(backups) > 0 {
				if got, err := os.ReadFile(backups[0]); err != nil || string(got) != original {
					t.Fatalf("backup config = %q, err = %v", got, err)
				}
			}
		})
	}
}

func writeTrustFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func fakeTrustTable(key string) string {
	return fmt.Sprintf("\n[hooks.state.%s]\ntrusted_hash = %q\nenabled = true\n", tomlString(key), fakeTrustHash)
}

// This test is re-executed by the fake codex binary with its stdio attached.
func TestFakeCodexTrustServer(t *testing.T) {
	mode := os.Getenv("ORCH_TEST_CODEX_TRUST")
	switch mode {
	case "":
		return
	case "exit":
		os.Exit(1)
	case "timeout":
		time.Sleep(30 * time.Second)
		os.Exit(1)
	}
	dir := os.Getenv("CODEX_HOME")
	hooksPath := filepath.Join(dir, "hooks.json")
	config := filepath.Join(dir, "config.toml")
	key := hooksPath + ":stop:1:0"
	var configJSON struct {
		Hooks map[string][]struct {
			Hooks []codexHook
		}
	}
	data, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &configJSON); err != nil {
		t.Fatal(err)
	}
	own := configJSON.Hooks["Stop"][0].Hooks[0]
	own.Key, own.SourcePath, own.CurrentHash, own.TrustStatus = key, hooksPath, fakeTrustHash, mode
	foreign := own
	foreign.Key = hooksPath + ":stop:0:0"
	foreign.Command = "'/foreign/orch' hook codex-stop"
	foreign.TrustStatus = "untrusted"
	project := own
	project.SourcePath = filepath.Join(dir, "project", "hooks.json")
	project.Key = project.SourcePath + ":stop:0:0"
	project.TrustStatus = "untrusted"

	decoder := json.NewDecoder(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for {
		var req struct {
			ID     int
			Method string
			Params json.RawMessage
		}
		if err := decoder.Decode(&req); err == io.EOF {
			os.Exit(0)
		} else if err != nil {
			t.Fatal(err)
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]string{"codexHome": dir}
		case "initialized":
			continue
		case "hooks/list":
			result = map[string]any{"data": []any{map[string]any{"hooks": []codexHook{foreign, own, project}}}}
		case "config/batchWrite":
			var params struct {
				FilePath string
				Edits    []codexConfigEdit
			}
			err := json.Unmarshal(req.Params, &params)
			path := "hooks.state." + tomlString(key)
			want := []codexConfigEdit{
				{path + ".trusted_hash", fakeTrustHash, "replace"},
				{path + ".enabled", true, "replace"},
			}
			if err != nil || (mode != "untrusted" && mode != "modified") || params.FilePath != config || !reflect.DeepEqual(params.Edits, want) {
				t.Fatalf("unexpected edit: %s (%v)", req.Params, err)
			}
			writeTrustFixture(t, config, foreignTrustConfig+fakeTrustTable(key))
			result = map[string]string{"status": "ok"}
		default:
			t.Fatalf("unexpected request %s", req.Method)
		}
		if err := encoder.Encode(map[string]any{"id": req.ID, "result": result}); err != nil {
			t.Fatal(err)
		}
	}
}
