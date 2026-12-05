package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTrimVersion(t *testing.T) {
	cases := map[string]string{
		"v0.2.13":           "0.2.13",
		"v0.2.13 (abc1234)": "0.2.13",
		"0.2.13":            "0.2.13",
		"0.2.13 (deadbeef)": "0.2.13",
		"":                  "",
		"dev":               "dev",
		"dev (none)":        "dev",
	}
	for in, want := range cases {
		if got := trimVersion(in); got != want {
			t.Errorf("trimVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSupportedPlatform(t *testing.T) {
	ok := []struct{ os, arch string }{
		{"darwin", "amd64"}, {"darwin", "arm64"},
		{"linux", "amd64"}, {"linux", "arm64"},
		{"windows", "amd64"},
	}
	for _, c := range ok {
		if !supportedPlatform(c.os, c.arch) {
			t.Errorf("supportedPlatform(%q,%q) = false, want true", c.os, c.arch)
		}
	}
	bad := []struct{ os, arch string }{
		{"freebsd", "amd64"}, {"openbsd", "arm64"},
		{"windows", "arm64"}, // we don't ship windows/arm64
		{"darwin", "386"},
		{"linux", "ppc64le"},
		{"", ""},
	}
	for _, c := range bad {
		if supportedPlatform(c.os, c.arch) {
			t.Errorf("supportedPlatform(%q,%q) = true, want false", c.os, c.arch)
		}
	}
}

// TestExtractShmemBinaries_HandlesFlatAndNestedLayouts confirms the
// extractor pulls both binaries regardless of whether the tarball has
// a top-level directory wrapping them. The real goreleaser output is
// flat (`shmem`, `shmem-mcp` at root); older releases wrapped them.
// filepath.Base in the extractor handles both.
func TestExtractShmemBinaries_HandlesFlatAndNestedLayouts(t *testing.T) {
	t.Run("flat layout", func(t *testing.T) {
		tarball := makeTestTarball(t, map[string]string{
			"shmem":     "shmem-binary-content",
			"shmem-mcp": "shmem-mcp-binary-content",
			"README.md": "ignored",
		})
		dir := t.TempDir()
		if err := extractShmemBinaries(bytes.NewReader(tarball), dir); err != nil {
			t.Fatalf("extract: %v", err)
		}
		assertFileExists(t, filepath.Join(dir, "shmem"), "shmem-binary-content")
		assertFileExists(t, filepath.Join(dir, "shmem-mcp"), "shmem-mcp-binary-content")
		assertFileMissing(t, filepath.Join(dir, "README.md"))
	})
	t.Run("nested layout", func(t *testing.T) {
		tarball := makeTestTarball(t, map[string]string{
			"shmem_0.2.13_darwin_arm64/shmem":     "shmem-binary-content",
			"shmem_0.2.13_darwin_arm64/shmem-mcp": "shmem-mcp-binary-content",
			"shmem_0.2.13_darwin_arm64/LICENSE":   "ignored",
		})
		dir := t.TempDir()
		if err := extractShmemBinaries(bytes.NewReader(tarball), dir); err != nil {
			t.Fatalf("extract: %v", err)
		}
		assertFileExists(t, filepath.Join(dir, "shmem"), "shmem-binary-content")
		assertFileExists(t, filepath.Join(dir, "shmem-mcp"), "shmem-mcp-binary-content")
	})
}

// TestExtractShmemBinaries_OnlyOne — tarball with only shmem (no
// shmem-mcp) should produce a valid shmem and no error.
func TestExtractShmemBinaries_OnlyOne(t *testing.T) {
	tarball := makeTestTarball(t, map[string]string{
		"shmem": "shmem-only",
	})
	dir := t.TempDir()
	if err := extractShmemBinaries(bytes.NewReader(tarball), dir); err != nil {
		t.Fatalf("extract: %v", err)
	}
	assertFileExists(t, filepath.Join(dir, "shmem"), "shmem-only")
	assertFileMissing(t, filepath.Join(dir, "shmem-mcp"))
}

func TestInstallExecutable_ReplacesWithExecBit(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "shmem")
	if err := os.WriteFile(dst, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := installExecutable(src, dst); err != nil {
		t.Fatalf("installExecutable: %v", err)
	}
	assertFileExists(t, dst, "payload")
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0755 {
		t.Errorf("dst mode=%v, want 0755", info.Mode().Perm())
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("leftover files beside the binary: %v", entries)
	}
}

// A symlink planted where the new binary used to be written (the binary
// plus ".new", in a directory others may write to) must not be written
// through, and a stale file there must not lend the binary its mode.
func TestInstallExecutable_IgnoresPlantedNewPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "shmem")
	if err := os.WriteFile(dst, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, dst+".new"); err != nil {
		t.Fatal(err)
	}
	if err := installExecutable(src, dst); err != nil {
		t.Fatalf("installExecutable: %v", err)
	}
	assertFileExists(t, victim, "untouched")
	assertFileExists(t, dst, "payload")
	if fi, err := os.Lstat(dst); err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm() != 0755 {
		t.Errorf("dst should be a regular 0755 file: %v %v", fi.Mode(), err)
	}
}

// --- helpers ---

func makeTestTarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{
			Name:     name,
			Size:     int64(len(content)),
			Mode:     0755,
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func assertFileExists(t *testing.T, path, wantContent string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("expected file %s, got error: %v", path, err)
		return
	}
	if got := string(data); !strings.Contains(got, wantContent) {
		t.Errorf("file %s content = %q, want contains %q", path, got, wantContent)
	}
}

func assertFileMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("file %s present unexpectedly (err=%v)", path, err)
	}
}

// serveRelease serves files as one release directory, the way the tap's
// release download URLs do.
func serveRelease(t *testing.T, files map[string][]byte) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestDownloadVerified(t *testing.T) {
	const name = "shmem_1.2.3_linux_amd64.tar.gz"
	archive := makeTestTarball(t, map[string]string{"shmem": "binary"})
	other := "0000000000000000000000000000000000000000000000000000000000000000  shmem_1.2.3_darwin_arm64.tar.gz\n"

	t.Run("matching checksum returns the archive", func(t *testing.T) {
		url := serveRelease(t, map[string][]byte{
			name:            archive,
			"checksums.txt": []byte(other + sha256Hex(archive) + "  " + name + "\n"),
		})
		got, err := downloadVerified(url, name)
		if err != nil {
			t.Fatalf("downloadVerified: %v", err)
		}
		if !bytes.Equal(got, archive) {
			t.Fatal("returned bytes differ from the served archive")
		}
	})

	t.Run("altered archive is refused", func(t *testing.T) {
		tampered := append([]byte{}, archive...)
		tampered[len(tampered)-1] ^= 0xff
		url := serveRelease(t, map[string][]byte{
			name:            tampered,
			"checksums.txt": []byte(sha256Hex(archive) + "  " + name + "\n"),
		})
		_, err := downloadVerified(url, name)
		if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("want a checksum mismatch error, got %v", err)
		}
	})

	t.Run("no entry for the archive is refused", func(t *testing.T) {
		url := serveRelease(t, map[string][]byte{name: archive, "checksums.txt": []byte(other)})
		_, err := downloadVerified(url, name)
		if err == nil || !strings.Contains(err.Error(), "no entry") {
			t.Fatalf("want a no-entry error, got %v", err)
		}
	})

	t.Run("missing checksums.txt is refused", func(t *testing.T) {
		url := serveRelease(t, map[string][]byte{name: archive})
		_, err := downloadVerified(url, name)
		if err == nil || !strings.Contains(err.Error(), "checksums.txt") {
			t.Fatalf("want a checksums.txt error, got %v", err)
		}
	})
}

func TestChecksumFor(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	cases := []struct {
		name, sums string
		want       string
		ok         bool
	}{
		{"plain", digest + "  a.tar.gz\n", digest, true},
		{"binary-mode star", digest + " *a.tar.gz\n", digest, true},
		{"uppercase digest", strings.ToUpper(digest) + "  a.tar.gz\n", digest, true},
		{"other file only", digest + "  b.tar.gz\n", "", false},
		{"name is a prefix of another", digest + "  a.tar.gz.sig\n", "", false},
		{"short digest", "abcd  a.tar.gz\n", "", false},
		{"not hex", strings.Repeat("zz", 32) + "  a.tar.gz\n", "", false},
		{"empty", "", "", false},
	}
	for _, c := range cases {
		got, ok := checksumFor(c.sums, "a.tar.gz")
		if got != c.want || ok != c.ok {
			t.Errorf("%s: checksumFor = %q, %v; want %q, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}
