package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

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

// installStatusLine applies `shmem statusline on` or install --statusline
// (on), or `shmem statusline off` (off), to Claude Code's statusLine. The status line is opt-in: on sets it to
// `shmem statusline` when the slot is empty or already shmem's, and only
// suggests it when the user has their own; off removes shmem's. With
// neither (""), install refreshes a status line shmem set earlier, so a
// moved binary or data root keeps it working, and otherwise leaves the
// slot alone.
func installStatusLine(shmemCmd, mode string) {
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
	ours := has && isShmemStatusLine(cur)

	switch mode {
	case "off":
		if ours {
			delete(settings, "statusLine")
			if err := writeClaudeSettings(path, settings); err != nil {
				fmt.Printf("  %s %s status line: %v\n", markFail(), bold("Claude Code"), err)
				return
			}
			fmt.Printf("  %s %s: removed shmem's status line\n", markOK(), bold("Claude Code"))
		} else {
			fmt.Printf("  %s %s: no shmem status line to remove\n", markNote(), bold("Claude Code"))
		}
		return
	case "":
		if !ours {
			return
		}
	}
	want := map[string]any{"type": "command", "command": statusLineCommand(shmemCmd)}
	switch {
	case has && !ours:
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
			markOK(), bold("Claude Code"), cyan("shmem statusline off"))
	}
}

func writeClaudeSettings(path string, settings map[string]any) error {
	// Claude Code may not have run yet; its config dir is then missing.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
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
	default:
		return "off; shmem statusline on to show it in Claude Code"
	}
}
