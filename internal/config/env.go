// Package config handles shmem configuration loading.
package config

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/second-moment-ai/shmem/internal/caller"
)

// LoadEnvFile reads a KEY=VALUE file and sets env vars not already set.
// Returns nil if the file does not exist. Lines starting with # are comments.
// Supports optional "export " prefix and quoted values.
func LoadEnvFile(path string) error {
	return loadEnvFile(path, nil)
}

// loadEnvFile is LoadEnvFile with a skip hook: a key/value pair it reports
// true for is left out.
func loadEnvFile(path string, skip func(key, val string) bool) error {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")

		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			return fmt.Errorf("%s:%d: missing '='", path, lineNum)
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])

		// Strip surrounding quotes
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') ||
				(val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}

		if skip != nil && skip(key, val) {
			continue
		}
		// Don't override existing env vars
		if os.Getenv(key) == "" {
			os.Setenv(key, val)
		}
	}
	return scanner.Err()
}

var (
	loadOnce                 sync.Once
	legacyCallerAgentIgnored bool
	setBeforeEnvFile         map[string]bool
)

// SetBeforeEnvFile reports whether name was in the environment when
// LoadShmemEnv read the env file, so its value is the shell's (or whatever
// started this process), not the file's.
func SetBeforeEnvFile(name string) bool { return setBeforeEnvFile[name] }

// LegacyCallerAgentIgnored reports whether the global env file carries the
// caller-agent default that `shmem init` used to write, which loading skips.
func LegacyCallerAgentIgnored() bool { return legacyCallerAgentIgnored }

// skipLegacyCallerAgent drops SHMEM_CALLER_AGENT=claude-code from the global
// file: init wrote it for every install, so it labeled terminal use, other
// agents and unconfigured MCP clients as Claude Code. Any other value is a
// deliberate setting and still applies.
func skipLegacyCallerAgent(key, val string) bool {
	if key == "SHMEM_CALLER_AGENT" && val == caller.LegacyEnvDefault {
		legacyCallerAgentIgnored = true
		return true
	}
	return false
}

// ApplyRootFlag sets SHMEM_ROOT from a --root DIR (or --root=DIR, or the
// single-dash forms Go's flag package also accepts) in args, which install writes into the hook commands and MCP server entries
// it wires when the root is custom. A SHMEM_ROOT already in the
// environment wins: --root is the root install saw, while the variable is
// set on purpose for a session (a dev sandbox, say), and hooks and the MCP
// server must follow the same one, or captures land in one store while
// recall reads another. Callers run it before LoadShmemEnv, which reads
// .env from the root.
func ApplyRootFlag(args []string) {
	if os.Getenv("SHMEM_ROOT") != "" {
		return
	}
	if root, ok := RootFlag(args); ok {
		os.Setenv("SHMEM_ROOT", root)
	}
}

// RootFlag returns the value of the first --root DIR (or --root=DIR, or
// the single-dash forms) in args before any "--", and whether there was
// one.
func RootFlag(args []string) (string, bool) {
	for i, a := range args {
		if a == "--" {
			return "", false
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "root" {
			continue
		}
		if hasValue {
			return value, true
		}
		if i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

// LoadShmemEnv loads ~/.shmem/.env (or $SHMEM_ROOT/.env).
// Safe to call multiple times; only loads once. No-op if file is missing.
func LoadShmemEnv() {
	loadOnce.Do(func() {
		setBeforeEnvFile = map[string]bool{}
		for _, kv := range os.Environ() {
			if name, val, _ := strings.Cut(kv, "="); val != "" && strings.HasPrefix(name, "SHMEM_") {
				setBeforeEnvFile[name] = true
			}
		}
		root := os.Getenv("SHMEM_ROOT")
		if root == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return
			}
			root = filepath.Join(home, ".shmem")
		}
		// Warn if the user created ~/.shmem/env (no dot) — a common typo.
		// The real config file is ~/.shmem/.env.
		if _, err := os.Stat(filepath.Join(root, "env")); err == nil {
			fmt.Fprintf(os.Stderr, "shmem: warning: found %s — did you mean %s? The config file must be named .env (with a leading dot).\n",
				filepath.Join(root, "env"), filepath.Join(root, ".env"))
		}
		path := filepath.Join(root, ".env")
		RecordRead(path)
		if err := loadEnvFile(path, skipLegacyCallerAgent); err != nil {
			fmt.Fprintf(os.Stderr, "shmem: warning: %v\n", err)
		}
	})
}

// RootLabel returns the path of elem under the shmem root as it is shown
// to a person, with the home directory written as ~: "~/.shmem/.env"
// under the default root, and the real path under SHMEM_ROOT. Messages
// that name a file in the root use it, so they point at the file this
// process reads and not at the default root's.
func RootLabel(elem ...string) string {
	root := filepath.Dir(EnvFilePath())
	return TildePath(filepath.Join(append([]string{root}, elem...)...))
}

// EnvFileLabel is RootLabel for the env file.
func EnvFileLabel() string { return RootLabel(".env") }

// TildePath abbreviates the home directory in p to ~ for display.
func TildePath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if strings.HasPrefix(p, home+string(filepath.Separator)) {
		return "~" + p[len(home):]
	}
	return p
}

// EnvFilePath returns the path to the global shmem env file.
func EnvFilePath() string {
	root := os.Getenv("SHMEM_ROOT")
	if root == "" {
		home, _ := os.UserHomeDir()
		root = filepath.Join(home, ".shmem")
	}
	return filepath.Join(root, ".env")
}

// UnsetEnvFileValues removes the named settings from the env file
// (EnvFilePath) and returns the values they had. Comments and every other
// setting stay.
func UnsetEnvFileValues(names ...string) (removed map[string]string, err error) {
	envPath := EnvFilePath()
	data, err := os.ReadFile(envPath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", envPath, err)
	}
	removed = map[string]string{}
	var kept []string
	for _, line := range strings.Split(string(data), "\n") {
		key, val, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "export "), "=")
		if key = strings.TrimSpace(key); ok && slices.Contains(names, key) {
			removed[key] = strings.Trim(strings.TrimSpace(val), `"'`)
			continue
		}
		kept = append(kept, line)
	}
	if len(removed) == 0 {
		return nil, nil
	}
	if err := os.WriteFile(envPath, []byte(strings.Join(kept, "\n")), 0600); err != nil {
		return nil, fmt.Errorf("write %s: %w", envPath, err)
	}
	return removed, nil
}

// SetEnvFileValue saves a KEY=value pair to the env file (EnvFilePath),
// updating an existing key in place and preserving the rest of the file.
func SetEnvFileValue(envVarName, value string) error {
	envPath := EnvFilePath()
	dir := filepath.Dir(envPath)

	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}

	// Read existing file (if any) and update in place
	var lines []string
	found := false

	if data, err := os.ReadFile(envPath); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			raw := strings.TrimPrefix(trimmed, "export ")
			if eq := strings.IndexByte(raw, '='); eq >= 0 {
				key := strings.TrimSpace(raw[:eq])
				if key == envVarName {
					lines = append(lines, envVarName+"="+value)
					found = true
					continue
				}
			}
			lines = append(lines, line)
		}
	}

	// Drop trailing empty lines produced by a final newline in the source,
	// so appending a new key doesn't introduce a spurious blank line.
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}

	if !found {
		lines = append(lines, envVarName+"="+value)
	}

	content := strings.Join(lines, "\n")
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}

	if err := os.WriteFile(envPath, []byte(content), 0600); err != nil {
		return fmt.Errorf("write %s: %w", envPath, err)
	}
	return nil
}
