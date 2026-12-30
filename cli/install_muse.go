package cli

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// Muse keeps no transcript on disk and has no hooks on a conversation (its
// own hooks poll a script on a timer): its history lives
// server-side, behind an API only the agent itself can page, and its
// scheduled jobs can only be created by the agent from inside a
// conversation. What it does have is custom connectors, a directory of
// instructions plus a registration file under its workspace, that it
// lists in every conversation. So install writes shmem's connector
// there and prints the steps it can't do itself, the capture job and the
// hook that reports shares, as a setup block for the agent that ran it.

//go:embed muse/CONNECTOR.md
var museConnectorDoc string

//go:embed muse/connector.yaml
var museConnectorYAML string

//go:embed muse/setup.txt
var museSetupBlock string

// museConnectorsDir is where Muse looks for custom connectors:
// $MUSE_WORKSPACE/custom-connectors, by default ~/workspace/custom-connectors.
func museConnectorsDir() string {
	ws := os.Getenv("MUSE_WORKSPACE")
	if ws == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		ws = filepath.Join(home, "workspace")
	}
	return filepath.Join(ws, "custom-connectors")
}

// museConnectorDir is shmem's own connector directory.
func museConnectorDir() string {
	dir := museConnectorsDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "custom.shmem")
}

// museStateDir holds the capture job's watermark and pending items.
func museStateDir() string {
	return filepath.Join(projects.GetShmemRoot(), "muse")
}

// museOptRoot is where Muse's system directories (/opt/muse, /opt/hatch)
// are looked for; a var so tests can point it elsewhere.
var museOptRoot = "/"

// musePresent reports signs of a Muse runtime. There is no Muse binary to
// find, so it reads what the runtime leaves in every shell, interactive or
// a scheduled job's. Only Muse-specific signs count alone: its
// HATCH_API_SOCKET, or its /opt/muse and /opt/hatch directories together.
// A JARVIS_* variable or a ~/workspace/custom-connectors directory could
// belong to something else (and install creates the latter), so they
// count only together. None of this is a documented contract; --for muse
// works without any of it.
func musePresent() bool {
	if os.Getenv("HATCH_API_SOCKET") != "" {
		return true
	}
	if dirExists(filepath.Join(museOptRoot, "opt", "muse")) && dirExists(filepath.Join(museOptRoot, "opt", "hatch")) {
		return true
	}
	jarvis := false
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "JARVIS_") {
			jarvis = true
			break
		}
	}
	return jarvis && dirExists(museConnectorsDir())
}

// museFill replaces the templates' placeholders. Muse runs each command,
// the capture job's included, in a fresh shell without the install's
// environment, so a custom root is pinned on every command, as hooks and
// MCP entries pin it for other hosts. A prefix rather than --root, which
// shmem-mcp call and most shmem commands don't take. For the same reason
// the state directory is absolute, and the pending files are written as a
// command's argument: a root given as a relative path, or one with a
// space in it, still names the file that shell will find.
// The scheduled job and the agent's own in-conversation syncs can overlap,
// so each has its own pending file.
func museFill(s, shmemCmd, shmemMCP string) string {
	if root := customRoot(); root != "" {
		prefix := "SHMEM_ROOT=" + shellQuote(root) + " "
		shmemCmd, shmemMCP = prefix+shmemCmd, prefix+shmemMCP
	}
	state := museStateDir()
	if abs, err := filepath.Abs(state); err == nil {
		state = abs
	}
	return strings.NewReplacer(
		"{{SHMEM}}", shmemCmd,
		"{{SHMEM_MCP}}", shmemMCP,
		"{{ROOT}}", tildePath(filepath.Dir(state)),
		"{{STATE}}", tildePath(state),
		"{{PENDING}}", shellPath(filepath.Join(state, "pending.json")),
		"{{PENDING_TURN}}", shellPath(filepath.Join(state, "pending-turn.json")),
		"{{CONNECTOR_DIR}}", tildePath(museConnectorDir()),
	).Replace(s)
}

// wireMuse writes shmem's connector (CONNECTOR.md and connector.yaml)
// and creates the capture state directory. Both files are shmem's own
// and are rewritten on every install, so they follow the binary.
func wireMuse(shmemCmd, shmemMCP string) error {
	dir := museConnectorDir()
	if dir == "" {
		return fmt.Errorf("resolve the Muse workspace: no home directory")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	files := map[string]string{
		"CONNECTOR.md":   museFill(museConnectorDoc, shmemCmd, shmemMCP),
		"connector.yaml": museConnectorYAML,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", filepath.Join(dir, name), err)
		}
	}
	if err := os.MkdirAll(museStateDir(), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", museStateDir(), err)
	}
	return nil
}

// printMuseSetup prints the capture setup block for the agent that ran
// install: the steps install can't do (creating the recurring job and the
// share-notification hook).
func printMuseSetup(shmemCmd, shmemMCP string) {
	fmt.Println()
	fmt.Print(museFill(museSetupBlock, shmemCmd, shmemMCP))
	fmt.Println()
}

// museConfigured reports whether install has written the connector.
func museConfigured() bool {
	return fileExistsAt(filepath.Join(museConnectorDir(), "connector.yaml"))
}
