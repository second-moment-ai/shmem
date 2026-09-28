package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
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

func TestCopyExecutable_PreservesExecBit(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "dst")
	if err := copyExecutable(src, dst); err != nil {
		t.Fatalf("copyExecutable: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0100 == 0 {
		t.Errorf("dst not user-executable: mode=%v", info.Mode())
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
