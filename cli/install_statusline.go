package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/second-moment-ai/shmem/internal/config"
)

// statusLineOffEnv records `shmem install --no-statusline`, so a later
// install leaves Claude Code's status line alone.
const statusLineOffEnv = "SHMEM_STATUSLINE"

// statusLineCommand is the statusLine command install writes. A custom
// data root is passed as --root, as for the hooks: Claude Code runs the
// status line without the installing shell's SHMEM_ROOT.
func statusLineCommand(shmemCmd string) string {
	cmd := shmemCmd + " statusline"
	if root := customRoot(); root != "" {
		cmd += " --root " + shellQuote(root)
	}
	return cmd
}

// isShmemStatusLine reports whether a settings.json statusLine value is
// one shmem wrote: a command entry running `<…shmem> statusline`, with
// or without a --root.
func isShmemStatusLine(v any) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	cmd, _ := m["command"].(string)
	cmd = strings.TrimSpace(cmd)
	i := strings.LastIndex(cmd, " statusline")
	if i < 0 {
		return false
	}
	bin, rest := cmd[:i], strings.TrimSpace(cmd[i+len(" statusline"):])
	if rest != "" && !strings.HasPrefix(rest, "--root ") && !strings.HasPrefix(rest, "--root=") {
		return false
	}
	base := filepath.Base(strings.Trim(strings.TrimSpace(bin), `"'`))
	return base == "shmem" || base == "shmem.exe"
}

// statusLineOff reports whether the user turned the status line off at
// install, in the environment or in the env file.
func statusLineOff() bool {
	if v, ok := os.LookupEnv(statusLineOffEnv); ok {
		return strings.EqualFold(v, "off")
	}
	f, err := os.Open(config.EnvFilePath())
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimPrefix(strings.TrimSpace(sc.Text()), "export ")
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == statusLineOffEnv {
			return strings.EqualFold(strings.Trim(strings.TrimSpace(v), `"'`), "off")
		}
	}
	return false
}

// installStatusLine sets Claude Code's statusLine to `shmem statusline`
// when the slot is empty or already shmem's, and only suggests it when
// the user has their own. With off (--no-statusline) it removes shmem's
// and records SHMEM_STATUSLINE=off so later installs leave it alone.
func installStatusLine(shmemCmd string, off bool) {
	dir := claudeConfigDir()
	if dir == "" {
		return
	}
	path := filepath.Join(dir, "settings.json")
	settings, err := loadExistingSettings(path)
	if err != nil {
		fmt.Printf("  %s %s status line: %v\n", markFail(), bold("Claude Code"), err)
		return
	}
	if settings == nil {
		settings = map[string]any{}
	}
	cur, has := settings["statusLine"]

	if off {
		if err := config.SetEnvFileValue(statusLineOffEnv, "off"); err != nil {
			fmt.Printf("  %s %s status line: %v\n", markFail(), bold("Claude Code"), err)
			return
		}
		if has && isShmemStatusLine(cur) {
			delete(settings, "statusLine")
			if err := writeClaudeSettings(path, settings); err != nil {
				fmt.Printf("  %s %s status line: %v\n", markFail(), bold("Claude Code"), err)
				return
			}
			fmt.Printf("  %s %s: removed shmem's status line\n", markOK(), bold("Claude Code"))
		}
		return
	}
	if statusLineOff() {
		return
	}
	want := map[string]any{"type": "command", "command": statusLineCommand(shmemCmd)}
	switch {
	case has && !isShmemStatusLine(cur):
		snippet, _ := json.Marshal(map[string]any{"statusLine": want})
		fmt.Printf("  %s %s has its own status line; to show shmem's instead, set in settings.json: %s\n",
			markNote(), bold("Claude Code"), cyan(string(snippet)))
		return
	case has:
		if m, _ := cur.(map[string]any); m["command"] == want["command"] && m["type"] == "command" {
			return // already ours and current
		}
		// Ours with a stale path or extra keys: keep any extra keys.
		m := cur.(map[string]any)
		m["type"], m["command"] = want["type"], want["command"]
		want = m
	}
	settings["statusLine"] = want
	if err := writeClaudeSettings(path, settings); err != nil {
		fmt.Printf("  %s %s status line: %v\n", markFail(), bold("Claude Code"), err)
		return
	}
	if !has {
		fmt.Printf("  %s %s: status line shows this session's memory (%s to remove)\n",
			markOK(), bold("Claude Code"), cyan("shmem install --no-statusline"))
	}
}

func writeClaudeSettings(path string, settings map[string]any) error {
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}

// statusLineStatus is the `shmem admin status` row for Claude Code's
// status line.
func statusLineStatus() string {
	dir := claudeConfigDir()
	off := statusLineOff()
	if dir == "" {
		return "no Claude Code config"
	}
	settings, err := loadExistingSettings(filepath.Join(dir, "settings.json"))
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	cur, has := settings["statusLine"]
	switch {
	case has && isShmemStatusLine(cur):
		return "shmem (Claude Code)"
	case has:
		return "Claude Code shows its own status line, not shmem's"
	case off:
		return "off (" + statusLineOffEnv + "=off)"
	default:
		return "not set; run shmem install to add it"
	}
}
