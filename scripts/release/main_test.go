package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/manage"
	"github.com/skir-hz/ghosthand/internal/version"
)

func TestParseOptions(t *testing.T) {
	opts, err := parseOptions(t.Context(), []string{"-commit", "abc", "-targets", "linux/amd64,linux/amd64,windows/amd64", "-version", "v1.2.3"})
	if err != nil || opts.version != "1.2.3" || opts.outDir != "dist" || !slices.Equal(opts.targets, []string{"linux/amd64", "windows/amd64"}) {
		t.Errorf("got %+v, %v", opts, err)
	}
	if opts, err := parseOptions(t.Context(), []string{"-commit", "abc"}); err != nil || opts.version != version.Version || len(opts.targets) != 5 {
		t.Errorf("defaults: %+v, %v", opts, err)
	}
	for _, args := range [][]string{
		{"-version", "1.2"}, {"-version", "vv1.2.3"}, {"-targets", "linux/386"}, {"-targets", ""}, {"-commit", "a -X b"}, {"-build-date", "'"}, {"extra"},
	} {
		if opts, err := parseOptions(t.Context(), append([]string{"-commit", "abc"}, args...)); err == nil {
			t.Errorf("%q: accepted as %+v", args, opts)
		}
	}
}

// unpack returns the only file of an archive and checks its name, type, mode, and time.
func unpack(t *testing.T, goos string, data []byte) []byte {
	t.Helper()
	if goos == "windows" {
		reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil || len(reader.File) != 1 {
			t.Fatalf("zip: %v", err)
		}
		file := reader.File[0]
		if file.Name != "ghosthand.exe" || !file.Mode().IsRegular() || !file.Modified.Equal(archiveTime) {
			t.Errorf("zip entry: %+v", file.FileHeader)
		}
		content, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = content.Close() }()
		body, err := io.ReadAll(content)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	compressed, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = compressed.Close() }()
	if !compressed.ModTime.IsZero() {
		t.Errorf("gzip time: %v", compressed.ModTime)
	}
	reader := tar.NewReader(compressed)
	header, err := reader.Next()
	if err != nil || header.Name != "ghosthand" || header.Typeflag != tar.TypeReg || header.Mode != 0o755 || !header.ModTime.Equal(archiveTime) {
		t.Fatalf("tar entry: %+v, %v", header, err)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Next(); err != io.EOF {
		t.Errorf("after the first tar entry: %v", err)
	}
	return body
}

func TestPack(t *testing.T) {
	for _, goos := range []string{"windows", "linux", "darwin"} {
		first, err := pack(goos, []byte("binary"))
		if err != nil || string(unpack(t, goos, first)) != "binary" {
			t.Errorf("%s: %v", goos, err)
		}
		if second, err := pack(goos, []byte("binary")); err != nil || !bytes.Equal(first, second) {
			t.Errorf("%s: archives differ between runs", goos)
		}
	}
}

func TestChecksumsMatchUpdater(t *testing.T) {
	digests := map[string][sha256.Size]byte{}
	for _, target := range manage.ReleaseTargets {
		name, err := options{version: "1.2.3"}.asset(target)
		if err != nil {
			t.Fatal(err)
		}
		digests[name] = sha256.Sum256([]byte(name))
	}
	text := checksums(digests)
	lines := strings.Split(strings.TrimSuffix(string(text), "\n"), "\n")
	if len(lines) != 5 || !slices.IsSortedFunc(lines, func(a, b string) int { return strings.Compare(a[66:], b[66:]) }) || bytes.Contains(text, []byte("\r")) {
		t.Errorf("unexpected layout: %q", text)
	}
	sums, err := manage.ParseChecksums(text)
	if err != nil || len(sums) != 5 {
		t.Fatalf("got %v, %v", sums, err)
	}
	for name, digest := range digests {
		if sums[name] != hex.EncodeToString(digest[:]) {
			t.Errorf("%s: %s", name, sums[name])
		}
	}
}

func TestReleaseForThisPlatform(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("needs the Go toolchain")
	}
	name, err := manage.AssetName("9.8.7", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "dist")
	if err := run(t.Context(), []string{
		"-version", "9.8.7", "-commit", "0123456789ab", "-build-date", "2026-01-02T03:04:05Z", "-out-dir", out,
		"-targets", runtime.GOOS + "/" + runtime.GOARCH,
	}); err != nil {
		t.Fatal(err)
	}
	archive, err := os.ReadFile(filepath.Join(out, name))
	if err != nil {
		t.Fatal(err)
	}
	sums, err := os.ReadFile(filepath.Join(out, manage.ChecksumsFile))
	if digest := sha256.Sum256(archive); err != nil || string(sums) != hex.EncodeToString(digest[:])+"  "+name+"\n" {
		t.Errorf("checksums %q, %v", sums, err)
	}
	binary := filepath.Join(dir, manage.ExecutableName(runtime.GOOS))
	if err := os.WriteFile(binary, unpack(t, runtime.GOOS, archive), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "version")
	cmd.Env = append(os.Environ(), "GHOSTHAND_STATE_DIR="+filepath.Join(dir, "state"))
	output, err := cmd.Output()
	if text := string(output); err != nil || !strings.HasPrefix(text, "ghosthand 9.8.7\ngit_commit: 0123456789ab\nbuild_date: 2026-01-02T03:04:05Z\n") {
		t.Errorf("version: %q, %v", output, err)
	}
}
