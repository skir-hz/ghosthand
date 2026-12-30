package manage

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"io/fs"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/version"
)

func TestAssetName(t *testing.T) {
	for target, want := range map[string]string{
		"windows/amd64": "ghosthand_0.10.0_windows_amd64.zip",
		"linux/amd64":   "ghosthand_0.10.0_linux_amd64.tar.gz",
		"linux/arm64":   "ghosthand_0.10.0_linux_arm64.tar.gz",
		"darwin/amd64":  "ghosthand_0.10.0_darwin_amd64.tar.gz",
		"darwin/arm64":  "ghosthand_0.10.0_darwin_arm64.tar.gz",
	} {
		goos, goarch, _ := strings.Cut(target, "/")
		if got, err := AssetName("v0.10.0", goos, goarch); got != want || err != nil {
			t.Errorf("%s: %q, %v", target, got, err)
		}
	}
	_, err := AssetName("0.10.0", "windows", "arm64")
	wantCode(t, err, errs.UpdateUnsupported)
	_, err = AssetName("../0.10.0", "linux", "amd64")
	wantCode(t, err, errs.InvalidArgument)
}

func TestSemverOrder(t *testing.T) {
	ordered := []string{
		"0.9.2", "0.10.0-dev", "0.10.0", "v0.10.1-alpha", "0.10.1-alpha.1", "0.10.1-alpha.beta", "0.10.1-beta.2",
		"0.10.1-beta.11", "0.10.1-rc.1", "0.10.1", "1.0.0",
	}
	for i, left := range ordered {
		for j, right := range ordered {
			a, errA := parseSemver(left)
			b, errB := parseSemver(right)
			want := 0
			if i != j {
				want = order(i < j)
			}
			if got := a.compare(b); errA != nil || errB != nil || got != want {
				t.Errorf("%s and %s: got %d, want %d", left, right, got, want)
			}
		}
	}
	for _, text := range []string{"", "1.2", "1.2.3.4", "01.2.3", "1.2.3-", "1.2.3+build", "1.2.3-a..b", "1.2.3\n", "99999999999999999999.0.0"} {
		if got, err := parseSemver(text); err == nil {
			t.Errorf("%q: accepted as %s", text, got)
		}
	}
	if _, err := parseSemver(version.Version); err != nil {
		t.Errorf("the version of this build cannot be compared: %v", err)
	}
}

func TestParseChecksums(t *testing.T) {
	digest := strings.Repeat("aB", 32)
	sums, err := ParseChecksums([]byte(digest + "  a.zip\n" + strings.Repeat("0", 64) + "  b.tar.gz\n"))
	if err != nil || len(sums) != 2 || sums["a.zip"] != strings.ToLower(digest) {
		t.Errorf("got %v, %v", sums, err)
	}
	for _, text := range []string{
		"", "\n", digest + " a.zip\n", digest + "  \n", digest[1:] + "  a.zip\n", digest + "  ../a.zip\n", digest + "  a.zip\r\n",
		digest + "  a.zip\n\n", digest + "  a.zip\n" + digest + "  a.zip\n", "<html>",
	} {
		if sums, err := ParseChecksums([]byte(text)); err == nil {
			t.Errorf("%q: accepted as %v", text, sums)
		}
	}
}

type archiveEntry struct {
	name string
	body string
	mode fs.FileMode
	link string // Makes a tar entry a hard link.
}

func makeArchive(t *testing.T, name string, entries ...archiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	var err error
	check := func(e error) {
		if err == nil {
			err = e
		}
	}
	if strings.HasSuffix(name, ".zip") {
		w := zip.NewWriter(&buf)
		for _, entry := range entries {
			header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
			header.SetMode(entry.mode)
			file, e := w.CreateHeader(header)
			check(e)
			_, e = file.Write([]byte(entry.body))
			check(e)
		}
		check(w.Close())
	} else {
		zipped := gzip.NewWriter(&buf)
		w := tar.NewWriter(zipped)
		for _, entry := range entries {
			header := &tar.Header{Name: entry.name, Mode: int64(entry.mode.Perm()), Size: int64(len(entry.body)), Typeflag: tar.TypeReg}
			switch {
			case entry.mode&fs.ModeSymlink != 0:
				header.Typeflag, header.Linkname, header.Size, entry.body = tar.TypeSymlink, entry.body, 0, ""
			case entry.link != "":
				header.Typeflag, header.Linkname, header.Size = tar.TypeLink, entry.link, 0
			}
			check(w.WriteHeader(header))
			_, e := w.Write([]byte(entry.body))
			check(e)
		}
		check(w.Close())
		check(zipped.Close())
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractBinary(t *testing.T) {
	for _, target := range []struct{ goos, archive, binary string }{
		{"windows", "a.zip", "ghosthand.exe"}, {"linux", "a.tar.gz", "ghosthand"},
	} {
		good := archiveEntry{name: target.binary, body: "binary", mode: 0o755}
		extract := func(data []byte) (string, error) {
			var out bytes.Buffer
			err := extractBinary(bytes.NewReader(data), int64(len(data)), target.archive, target.goos, &out)
			return out.String(), err
		}
		if got, err := extract(makeArchive(t, target.archive, good)); got != "binary" || err != nil {
			t.Errorf("%s: got %q, %v", target.goos, got, err)
		}
		for name, entries := range map[string][]archiveEntry{
			"empty archive":  {},
			"empty binary":   {{name: target.binary, mode: 0o755}},
			"path traversal": {{name: "../" + target.binary, body: "x", mode: 0o755}},
			"absolute path":  {{name: "/" + target.binary, body: "x", mode: 0o755}},
			"subdirectory":   {{name: "bin/" + target.binary, body: "x", mode: 0o755}},
			"symlink":        {{name: target.binary, body: "/bin/sh", mode: fs.ModeSymlink | 0o777}},
			"extra file":     {good, {name: "README.md", body: "x", mode: 0o644}},
			"duplicate":      {good, good},
		} {
			if _, err := extract(makeArchive(t, target.archive, entries...)); err == nil {
				t.Errorf("%s: accepted an archive with %s", target.goos, name)
			}
		}
		if data := makeArchive(t, target.archive, good); target.goos == "linux" {
			// How many bytes the compressor needs for the end differs between Go versions.
			for cut := 1; cut <= 24; cut++ {
				if _, err := extract(data[:len(data)-cut]); err == nil {
					t.Errorf("accepted an archive without its last %d bytes", cut)
				}
			}
			damaged := bytes.Clone(data)
			damaged[len(damaged)-8] ^= 1
			if _, err := extract(damaged); !errors.Is(err, gzip.ErrChecksum) {
				t.Errorf("wrong checksum: %v", err)
			}
			var padded bytes.Buffer
			w := gzip.NewWriter(&padded)
			_, _ = w.Write(make([]byte, maxTarPadding+1))
			_ = w.Close()
			if _, err := extract(append(bytes.Clone(data), padded.Bytes()...)); err == nil {
				t.Error("accepted data after the end of the archive")
			}
			if _, err := extract(makeArchive(t, target.archive, archiveEntry{name: target.binary, link: "x"})); err == nil {
				t.Error("accepted a hard link")
			}
		} else {
			// The recorded size is the last field of 4 bytes before the name length in the central directory.
			i := bytes.Index(data, []byte("PK\x01\x02"))
			data[i+24]--
			if _, err := extract(data); err == nil {
				t.Error("accepted a file that is larger than recorded")
			}
			data[i+27] = 0x7f
			if _, err := extract(data); err == nil || !strings.Contains(err.Error(), "invalid size") {
				t.Errorf("oversized binary: %v", err)
			}
		}
		if _, err := extract([]byte("not an archive")); err == nil {
			t.Error("accepted garbage")
		}
	}
}
