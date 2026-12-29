package ssh

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/embedassets"
)

// TestLiveReadOnlyProbe connects to the project configured in GHOSTHAND_LIVE_TEST_DIR and only reads.
// Failures name the step and the public error code: the underlying errors, the settings, and the probe
// output contain host names, addresses, and accounts and must never be printed.
func TestLiveReadOnlyProbe(t *testing.T) {
	dir := os.Getenv("GHOSTHAND_LIVE_TEST_DIR")
	if dir == "" {
		t.Skip("set GHOSTHAND_LIVE_TEST_DIR to a directory with .ghosthand.env")
	}
	check := func(step string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s failed with %s", step, backend.ToGhosthandError(err, backend.TransportSSH).ErrorCode)
		}
	}
	cfg, err := config.LoadSettings(config.LoadOptions{CWD: dir})
	check("loading the settings", err)
	if cfg.IsWSL() {
		t.Fatal("the live probe needs an SSH project")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	manager := backend.NewManager(NewOpener(cfg))
	defer func() { _ = manager.Close() }()

	err = manager.RunIdempotent(ctx, func(s backend.Session) error {
		root, err := s.FS().Realpath(ctx, s.Root())
		check("Realpath", err)
		isDir, err := s.FS().IsDir(ctx, root)
		check("IsDir", err)
		if root != s.Root() || !isDir {
			t.Error("the project root is not a canonical directory")
		}
		command := "sh -c " + quote(embedassets.MustScript("remote_info_probe.sh")) + " sh " + quote(s.Root())
		result, err := s.Conn().Run(ctx, command, nil)
		check("the info probe", err)
		if result.ExitStatus == nil || *result.ExitStatus != 0 || len(result.Stdout) == 0 {
			t.Errorf("the info probe reported no success (%d bytes of output)", len(result.Stdout))
		}
		const limit = 5
		entries, _, err := s.FS().ScanDir(ctx, []byte(s.Root()), limit)
		check("ScanDir", err)
		if len(entries) > limit+1 {
			t.Errorf("ScanDir returned %d entries for limit %d", len(entries), limit)
		}
		return nil
	})
	check("the session", err)
}

func quote(text string) string { return "'" + strings.ReplaceAll(text, "'", `'"'"'`) + "'" }
