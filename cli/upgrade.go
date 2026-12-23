package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/staleservers"
	"github.com/second-moment-ai/shmem/internal/update"
)

// binaryVersion is set by Execute() so commands like `shmem upgrade`
// can read the running binary's tag without re-threading it through
// every constructor.
var binaryVersion string

func newUpgradeCmd() *cobra.Command {
	var check bool
	var force bool
	var pinVersion string

	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "Self-update shmem to the latest release",
		Long: `Fetches the latest shmem release and replaces the running shmem and
shmem-mcp binaries in place. Works the same on macOS, Linux, and WSL.

Use this when:
  - The once-per-day update-check nag tells you a new version is out
  - You're in CI / containers / any environment without brew
  - You installed via the install.sh one-liner and want to upgrade

Agents already connected over MCP keep their session: on macOS and Linux,
each running shmem-mcp switches to the new binary at its next request.

If you previously installed via Homebrew, shmem will print a migration
notice and then proceed. To finish the migration: run 'brew uninstall shmem'
after this upgrade, so brew stops managing the binary.

Examples:
  shmem upgrade                  # latest release
  shmem upgrade --check          # show what would be installed, don't act
  shmem upgrade --version v0.2.13   # pin to a specific version
  shmem upgrade --force          # reinstall even if already at latest

Honors the same opt-outs as the update-check nag for the version probe
(SHMEM_TELEMETRY=off, SHMEM_NO_UPDATE_CHECK=1) — but the explicit
'shmem upgrade' invocation will still fetch what it needs to do its
job; the opt-outs only mute the background nag.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runUpgrade(check, force, pinVersion)
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "Print latest version + exit; don't actually upgrade")
	cmd.Flags().BoolVar(&force, "force", false, "Replace even if already at the latest version")
	cmd.Flags().StringVar(&pinVersion, "version", "", "Install a specific version (e.g. v0.2.13) instead of latest")
	return cmd
}

func runUpgrade(check, force bool, pin string) error {
	// Locate self.
	selfPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate self: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(selfPath); err == nil {
		selfPath = resolved
	}

	// Homebrew support is deprecated. If the binary is brew-managed,
	// print a migration notice and proceed — we no longer refuse.
	if update.InstalledViaBrew() {
		fmt.Fprintf(os.Stderr, `Note: shmem looks like it was installed via Homebrew (path: %s).
Homebrew support is deprecated. This upgrade will proceed and replace
the brew-managed binary. To finish the migration, run:

  brew uninstall shmem

After that, 'shmem upgrade' handles all future updates automatically.

`, selfPath)
	}

	// Resolve current + target versions.
	current := trimVersion(binaryVersion)
	if current == "" {
		current = "dev"
	}

	var target string
	if pin != "" {
		target = strings.TrimPrefix(pin, "v")
	} else {
		latest, err := update.FetchLatestVersion()
		if err != nil {
			return fmt.Errorf("look up latest version: %w", err)
		}
		target = strings.TrimPrefix(latest, "v")
	}

	fmt.Printf("Current: v%s\n", current)
	fmt.Printf("Target:  v%s\n", target)

	if check {
		return nil
	}

	if !force && current != "dev" && update.CompareVersions(current, target) >= 0 {
		fmt.Println("Already at the latest version (use --force to reinstall).")
		return nil
	}

	// Build the tarball URL. Same shape goreleaser publishes to the
	// public homebrew-tap repo's releases.
	osName := runtime.GOOS
	arch := runtime.GOARCH
	if !supportedPlatform(osName, arch) {
		return fmt.Errorf("unsupported platform: %s/%s", osName, arch)
	}
	archive := fmt.Sprintf("shmem_%s_%s_%s.tar.gz", target, osName, arch)
	fmt.Printf("Fetching %s/v%s/%s\n", releaseBaseURL, target, archive)

	body, err := downloadVerified(releaseBaseURL+"/v"+target, archive)
	if err != nil {
		return err
	}

	tmp, err := os.MkdirTemp("", "shmem-upgrade-")
	if err != nil {
		return fmt.Errorf("temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)

	if err := extractShmemBinaries(bytes.NewReader(body), tmp); err != nil {
		return fmt.Errorf("extract: %w", err)
	}

	// Both binaries live in the same dir typically. Replace whichever
	// ones the tarball provided AND are already present alongside the
	// current binary; skip any that aren't there.
	targetDir := filepath.Dir(selfPath)
	replaced := 0
	replacedMCP := false
	newShmem := ""
	for _, bin := range []string{"shmem", "shmem-mcp"} {
		srcPath := filepath.Join(tmp, bin)
		if _, err := os.Stat(srcPath); err != nil {
			continue // tarball didn't include it
		}
		dstPath := filepath.Join(targetDir, bin)
		if err := installExecutable(srcPath, dstPath); err != nil {
			return fmt.Errorf("install %s: %w (need sudo? try: sudo shmem upgrade)", dstPath, err)
		}
		fmt.Printf("Installed %s\n", dstPath)
		replaced++
		replacedMCP = replacedMCP || bin == "shmem-mcp"
		if bin == "shmem" {
			newShmem = dstPath
		}
	}

	if replaced == 0 {
		return fmt.Errorf("no binaries replaced — none of shmem / shmem-mcp found in target dir %s", targetDir)
	}
	// A build from before the stale-server check can't record itself;
	// note it, so the next upgrade restarts the servers it leaves.
	staleservers.NoteInstalled(target)
	fmt.Printf("\nUpgraded to v%s\n", target)
	if replacedMCP && runtime.GOOS != "windows" {
		fmt.Println("Running agents switch to it at their next shmem call; no restart needed.")
	}
	// The new binary starts the one-time index build an existing store
	// may need, in the background. After an upgrade run by a binary older
	// than this call, the first write starts it instead.
	if newShmem != "" {
		// First, so the index build finds the store where the new
		// binary keeps it.
		postUpgradeMigrate(newShmem)
		postUpgradeIndexBuild(newShmem)
	}
	// OpenCode's plugin comes from npm, not this binary: repin it so OpenCode
	// fetches the matching version rather than reusing its cached copy.
	if path, changed, err := refreshOpenCodePlugin(target); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: couldn't update the OpenCode plugin entry: %v\n", err)
	} else if changed {
		fmt.Printf("Updated the shmem plugin in %s; restart OpenCode to load it.\n", path)
	}
	return nil
}

// releaseBaseURL is where release assets are published: the public
// homebrew-tap repo's releases, one directory per tag. A variable so tests
// can serve a release locally.
var releaseBaseURL = "https://github.com/second-moment-ai/homebrew-tap/releases/download"

// Size limits on what an upgrade will read: far above a real archive
// (tens of MB) and a real checksums.txt (under 1 KB).
const (
	maxArchiveBytes   = 512 << 20
	maxChecksumsBytes = 1 << 20
)

// downloadVerified fetches one archive of a release and returns its bytes
// only if their SHA-256 matches the entry for it in the release's
// checksums.txt. Nothing from an archive is unpacked or installed before
// this check. It catches a truncated, corrupted, or swapped archive; the
// checksums come from the same release, so it is not a defense against
// someone who can rewrite the whole release.
func downloadVerified(releaseURL, archive string) ([]byte, error) {
	body, err := httpGetLimited(releaseURL+"/"+archive, maxArchiveBytes)
	if err != nil {
		return nil, fmt.Errorf("download: %w (does this version exist on the tap?)", err)
	}
	sums, err := httpGetLimited(releaseURL+"/checksums.txt", maxChecksumsBytes)
	if err != nil {
		return nil, fmt.Errorf("download checksums.txt: %w; not installing an archive that can't be verified", err)
	}
	want, ok := checksumFor(string(sums), archive)
	if !ok {
		return nil, fmt.Errorf("checksums.txt has no entry for %s; not installing an archive that can't be verified", archive)
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != want {
		return nil, fmt.Errorf("checksum mismatch for %s: got %s, release says %s; nothing was installed", archive, got, want)
	}
	return body, nil
}

// httpGetLimited returns the body of a 200 response, failing if it is
// larger than limit bytes.
func httpGetLimited(url string, limit int64) ([]byte, error) {
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", url, limit)
	}
	return body, nil
}

// checksumFor finds name in a checksums.txt (lines of "<sha256 hex>  <file>",
// as sha256sum and GoReleaser write them) and returns its lowercase digest.
func checksumFor(sums, name string) (string, bool) {
	for _, line := range strings.Split(sums, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != name {
			continue
		}
		digest := strings.ToLower(fields[0])
		if len(digest) != sha256.Size*2 {
			return "", false
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return "", false
		}
		return digest, true
	}
	return "", false
}

func supportedPlatform(osName, arch string) bool {
	switch osName {
	case "darwin":
		return arch == "amd64" || arch == "arm64"
	case "linux":
		return arch == "amd64" || arch == "arm64"
	case "windows":
		return arch == "amd64"
	}
	return false
}

// trimVersion strips a trailing " (commit)" suffix and leading "v".
func trimVersion(v string) string {
	if i := strings.Index(v, " "); i >= 0 {
		v = v[:i]
	}
	return strings.TrimPrefix(v, "v")
}

// extractShmemBinaries reads a gzipped tarball and writes the `shmem`
// and `shmem-mcp` entries to dir/<name>, ignoring everything else
// (the tarballs ship checksum / completion files too). Flattens nested
// paths via filepath.Base so it doesn't matter whether the tarball has
// a top-level dir or not.
func extractShmemBinaries(r io.Reader, dir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := filepath.Base(hdr.Name)
		if name != "shmem" && name != "shmem-mcp" {
			continue
		}
		dst := filepath.Join(dir, name)
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}

// installExecutable replaces dst with a copy of src: written to a new
// file alongside, then renamed over. On Unix the rename succeeds even if
// the old file is open (running process holds the old inode; new lookups
// see new). The new file is created exclusively under a random name, so
// a symlink or file planted at a predictable path in a shared directory
// can't redirect the write or lend it its mode.
func installExecutable(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".new-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
