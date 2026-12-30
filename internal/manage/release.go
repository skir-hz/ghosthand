package manage

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strconv"
	"strings"

	"github.com/skir-hz/ghosthand/internal/errs"
)

// This file defines the layout of a release, which scripts/release produces and update consumes.

// ChecksumsFile is the release asset that lists the SHA-256 digests of the archives.
const ChecksumsFile = "SHA256SUMS"

// ReleaseTargets lists the platforms with prebuilt binaries as "goos/goarch".
var ReleaseTargets = []string{"windows/amd64", "linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"}

// semver is a semantic version without build metadata, which releases do not use.
type semver struct {
	numbers    [3]uint64
	prerelease []string
}

var semverRE = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)

func parseSemver(text string) (semver, error) {
	match := semverRE.FindStringSubmatch(text)
	if match == nil {
		return semver{}, fmt.Errorf("invalid version %q", text)
	}
	var v semver
	for i := range v.numbers {
		number, err := strconv.ParseUint(match[i+1], 10, 64)
		if err != nil {
			return semver{}, fmt.Errorf("invalid version %q", text)
		}
		v.numbers[i] = number
	}
	if match[4] != "" {
		v.prerelease = strings.Split(match[4], ".")
	}
	return v, nil
}

func (v semver) String() string {
	text := fmt.Sprintf("%d.%d.%d", v.numbers[0], v.numbers[1], v.numbers[2])
	if v.prerelease != nil {
		text += "-" + strings.Join(v.prerelease, ".")
	}
	return text
}

// compare returns -1, 0, or 1 by semantic version precedence, so 0.10.0-dev is older than 0.10.0.
func (v semver) compare(other semver) int {
	for i, number := range v.numbers {
		if number != other.numbers[i] {
			return order(number < other.numbers[i])
		}
	}
	a, b := v.prerelease, other.prerelease
	switch {
	case len(a) == 0 && len(b) == 0:
		return 0
	case len(a) == 0 || len(b) == 0:
		return order(len(b) == 0)
	}
	for i := range min(len(a), len(b)) {
		if a[i] == b[i] {
			continue
		}
		left, leftErr := strconv.ParseUint(a[i], 10, 64)
		right, rightErr := strconv.ParseUint(b[i], 10, 64)
		switch {
		case leftErr == nil && rightErr == nil:
			if left != right {
				return order(left < right)
			}
		case leftErr == nil || rightErr == nil:
			return order(leftErr == nil) // Numbers are older than words.
		default:
			return order(a[i] < b[i])
		}
	}
	if len(a) != len(b) {
		return order(len(a) < len(b))
	}
	return 0
}

func order(less bool) int {
	if less {
		return -1
	}
	return 1
}

// AssetName returns the archive name of a release, for example ghosthand_0.10.0_linux_amd64.tar.gz. A
// leading "v" of ver is ignored.
func AssetName(ver, goos, goarch string) (string, error) {
	parsed, err := parseSemver(ver)
	if err != nil {
		return "", errs.New(errs.InvalidArgument, err.Error())
	}
	for _, target := range ReleaseTargets {
		if target == goos+"/"+goarch {
			ext := ".tar.gz"
			if goos == "windows" {
				ext = ".zip"
			}
			return fmt.Sprintf("ghosthand_%s_%s_%s%s", parsed, goos, goarch, ext), nil
		}
	}
	return "", errs.New(errs.UpdateUnsupported, fmt.Sprintf(
		"No prebuilt ghosthand binary for %s/%s; build it from source with `go build ./cmd/ghosthand`", goos, goarch))
}

var checksumLineRE = regexp.MustCompile(`^([0-9a-fA-F]{64})  ([^\s/\\]+)$`)

// ParseChecksums parses SHA256SUMS strictly and returns the lowercase digests by file name.
func ParseChecksums(data []byte) (map[string]string, error) {
	sums := map[string]string{}
	for i, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		match := checksumLineRE.FindStringSubmatch(line)
		if match == nil {
			return nil, fmt.Errorf("%s line %d is malformed", ChecksumsFile, i+1)
		}
		if _, seen := sums[match[2]]; seen {
			return nil, fmt.Errorf("%s lists %s twice", ChecksumsFile, match[2])
		}
		sums[match[2]] = strings.ToLower(match[1])
	}
	return sums, nil
}

// maxBinaryBytes bounds the size of the unpacked binary.
const maxBinaryBytes = 256 << 20

// maxTarPadding bounds the zeros after the end marker of a tar archive; tar pads to blocks of 10 KiB by default.
const maxTarPadding = 1 << 20

// extractBinary copies the only file of a release archive to dst. It rejects archives that contain
// anything else, so no path from the archive is ever used.
func extractBinary(archive io.ReaderAt, size int64, name, goos string, dst io.Writer) error {
	want := ExecutableName(goos)
	check := func(entry string, mode fs.FileMode, entrySize int64) error {
		switch {
		case entry != want || !mode.IsRegular():
			return fmt.Errorf("%s contains the unexpected entry %q", name, entry)
		case entrySize <= 0 || entrySize > maxBinaryBytes:
			return fmt.Errorf("%s contains a binary of invalid size %d", name, entrySize)
		}
		return nil
	}
	if strings.HasSuffix(name, ".zip") {
		reader, err := zip.NewReader(archive, size)
		if err != nil {
			return fmt.Errorf("cannot read %s: %w", name, err)
		}
		if len(reader.File) != 1 {
			return fmt.Errorf("%s contains %d entries instead of only %s", name, len(reader.File), want)
		}
		file := reader.File[0]
		if err := check(file.Name, file.Mode(), int64(min(file.UncompressedSize64, maxBinaryBytes+1))); err != nil {
			return err
		}
		content, err := file.Open()
		if err != nil {
			return fmt.Errorf("cannot read %s: %w", name, err)
		}
		defer func() { _ = content.Close() }()
		return copyExactly(dst, content, int64(file.UncompressedSize64), name)
	}
	unzipped, err := gzip.NewReader(io.NewSectionReader(archive, 0, size))
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", name, err)
	}
	defer func() { _ = unzipped.Close() }()
	reader := tar.NewReader(unzipped)
	header, err := reader.Next()
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", name, err)
	}
	mode := header.FileInfo().Mode()
	if header.Typeflag != tar.TypeReg { // FileInfo reports hard links as regular files.
		mode |= fs.ModeIrregular
	}
	if err := check(header.Name, mode, header.Size); err != nil {
		return err
	}
	if err := copyExactly(dst, reader, header.Size, name); err != nil {
		return err
	}
	if _, err := reader.Next(); !errors.Is(err, io.EOF) {
		if err != nil {
			return fmt.Errorf("cannot read %s: %w", name, err)
		}
		return fmt.Errorf("%s contains more than %s", name, want)
	}
	// tar stops at its end marker, but gzip only verifies its checksum at the end of the stream.
	padding, err := io.Copy(io.Discard, io.LimitReader(unzipped, maxTarPadding+1))
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", name, err)
	}
	if padding > maxTarPadding {
		return fmt.Errorf("%s contains data after the end of the archive", name)
	}
	return nil
}

// copyExactly reads up to the end of src, where zip verifies its checksum, but never more than size bytes.
func copyExactly(dst io.Writer, src io.Reader, size int64, name string) error {
	written, err := io.Copy(dst, io.LimitReader(src, size+1))
	if err != nil {
		return fmt.Errorf("cannot unpack %s: %w", name, err)
	}
	if written != size {
		return fmt.Errorf("%s contains a binary that does not match its recorded size", name)
	}
	return nil
}
