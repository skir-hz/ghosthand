// Command release builds the archives of a GitHub release and their SHA256SUMS file:
//
//	go run ./scripts/release -version 0.10.0
//
// Equal sources, flags, and Go versions give identical archives.
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/skir-hz/ghosthand/internal/manage"
	"github.com/skir-hz/ghosthand/internal/version"
)

const (
	mainPackage    = "github.com/skir-hz/ghosthand/cmd/ghosthand"
	versionPackage = "github.com/skir-hz/ghosthand/internal/version"
)

type options struct {
	version, commit, buildDate string
	outDir                     string
	targets                    []string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	opts, err := parseOptions(ctx, args)
	if err != nil {
		return err
	}
	return opts.build(ctx)
}

// buildValueRE keeps spaces and quotes out of -ldflags.
var buildValueRE = regexp.MustCompile(`^[0-9A-Za-z.:+-]+$`)

func parseOptions(ctx context.Context, args []string) (options, error) {
	var opts options
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
	flags.StringVar(&opts.version, "version", version.Version, "release version without build metadata")
	flags.StringVar(&opts.commit, "commit", "", "commit to record (default: the current Git commit)")
	flags.StringVar(&opts.buildDate, "build-date", time.Now().UTC().Format(time.RFC3339), "build date to record")
	flags.StringVar(&opts.outDir, "out-dir", "dist", "output directory")
	targets := flags.String("targets", strings.Join(manage.ReleaseTargets, ","), "comma-separated `goos/goarch` list")
	if err := flags.Parse(args); err != nil {
		return options{}, err
	}
	if flags.NArg() > 0 {
		return options{}, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	// AssetName would drop a second "v", which the version in the binary would keep.
	if opts.version = strings.TrimPrefix(opts.version, "v"); strings.HasPrefix(opts.version, "v") {
		return options{}, fmt.Errorf("invalid version %q", "v"+opts.version)
	}
	for target := range strings.SplitSeq(*targets, ",") {
		if _, err := opts.asset(target); err != nil {
			return options{}, err
		}
		if !slices.Contains(opts.targets, target) {
			opts.targets = append(opts.targets, target)
		}
	}
	if opts.commit == "" {
		output, err := exec.CommandContext(ctx, "git", "rev-parse", "--short=12", "HEAD").Output()
		if err != nil {
			return options{}, fmt.Errorf("cannot determine the commit, pass -commit: %w", err)
		}
		opts.commit = strings.TrimSpace(string(output))
	}
	for _, value := range []string{opts.commit, opts.buildDate} {
		if !buildValueRE.MatchString(value) {
			return options{}, fmt.Errorf("invalid commit or build date %q", value)
		}
	}
	return opts, nil
}

func (o options) asset(target string) (string, error) {
	goos, goarch, _ := strings.Cut(target, "/")
	return manage.AssetName(o.version, goos, goarch)
}

func (o options) build(ctx context.Context) error {
	if err := os.MkdirAll(o.outDir, 0o755); err != nil {
		return err
	}
	temp, err := os.MkdirTemp("", "ghosthand-release-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(temp) }()
	digests := map[string][sha256.Size]byte{}
	for _, target := range o.targets {
		name, err := o.asset(target)
		if err != nil {
			return err
		}
		goos, goarch, _ := strings.Cut(target, "/")
		binary := filepath.Join(temp, goos+"-"+goarch)
		if err := o.compile(ctx, goos, goarch, binary); err != nil {
			return fmt.Errorf("%s: %w", target, err)
		}
		content, err := os.ReadFile(binary)
		if err != nil {
			return err
		}
		data, err := pack(goos, content)
		if err != nil {
			return fmt.Errorf("%s: %w", target, err)
		}
		if err := os.WriteFile(filepath.Join(o.outDir, name), data, 0o644); err != nil {
			return err
		}
		digests[name] = sha256.Sum256(data)
		fmt.Printf("%s (%.1f MiB)\n", name, float64(len(data))/(1<<20))
	}
	return os.WriteFile(filepath.Join(o.outDir, manage.ChecksumsFile), checksums(digests), 0o644)
}

func (o options) compile(ctx context.Context, goos, goarch, output string) error {
	ldflags := fmt.Sprintf("-s -w -X %[1]s.Version=%[2]s -X %[1]s.Commit=%[3]s -X %[1]s.BuildDate=%[4]s",
		versionPackage, o.version, o.commit, o.buildDate)
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags", ldflags, "-o", output, mainPackage)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// archiveTime is the fixed time of all archive entries. ZIP cannot store anything before 1980.
var archiveTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// pack puts the binary of goos into the archive format that the update command expects.
func pack(goos string, binary []byte) ([]byte, error) {
	name := manage.ExecutableName(goos)
	var buf bytes.Buffer
	if goos == "windows" {
		archive := zip.NewWriter(&buf)
		header := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: archiveTime}
		header.SetMode(0o755)
		file, err := archive.CreateHeader(header)
		if err == nil {
			_, err = file.Write(binary)
		}
		err = errors.Join(err, archive.Close())
		return buf.Bytes(), err
	}
	compressed, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	archive := tar.NewWriter(compressed)
	err = archive.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg, Name: name, Size: int64(len(binary)), Mode: int64(fs.FileMode(0o755)), ModTime: archiveTime,
	})
	if err == nil {
		_, err = archive.Write(binary)
	}
	err = errors.Join(err, archive.Close(), compressed.Close())
	return buf.Bytes(), err
}

// checksums renders SHA256SUMS in the format of sha256sum, sorted by file name.
func checksums(digests map[string][sha256.Size]byte) []byte {
	names := make([]string, 0, len(digests))
	for name := range digests {
		names = append(names, name)
	}
	slices.Sort(names)
	var buf bytes.Buffer
	for _, name := range names {
		fmt.Fprintf(&buf, "%x  %s\n", digests[name], name)
	}
	return buf.Bytes()
}
