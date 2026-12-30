package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshcfg"
)

const sshEnv = "SSH_HOST=ssh.example\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/app\n"

func loadText(t *testing.T, content string) (*Settings, error) {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".ghosthand.env"), content)
	return LoadSettings(LoadOptions{CWD: dir})
}

func TestCommandBlacklistRE2(t *testing.T) {
	s, err := loadText(t, sshEnv+`SSH_COMMAND_BLACKLIST=["^reboot$","rm\\s+-rf\\b"]`+"\n")
	if err != nil {
		t.Fatal(err)
	}
	for command, blocked := range map[string]bool{
		"reboot": true, "reboot\n": true, "reboot\r\n": true, "reboot\n\n": false,
		"sudo rm  -rf /": true, "echo reboot": false, "": false,
	} {
		if got := errs.IsCode(s.CheckCommand(command), errs.CommandBlocked); got != blocked {
			t.Errorf("CheckCommand(%q) blocked = %v, want %v", command, got, blocked)
		}
	}
	for _, rule := range []string{`(?<=a)b`, `(a)\\1`, `x(?!y)`, `a{,4}`, `end\\Z`} {
		_, err := loadText(t, sshEnv+`SSH_COMMAND_BLACKLIST=["ok","`+rule+`"]`+"\n")
		if !errs.IsCode(err, errs.ConfigInvalid) || !strings.Contains(err.Error(), "rule 2") {
			t.Errorf("rule %s: got %v, want CONFIG_INVALID naming rule 2", rule, err)
		}
	}
	if _, err := loadText(t, sshEnv+"SSH_COMMAND_BLACKLIST=null\n"); !errs.IsCode(err, errs.ConfigInvalid) {
		t.Errorf("null blacklist: got %v", err)
	}
}

func TestIntegerSyntaxMatchesPython(t *testing.T) {
	for raw, want := range map[string]int{"010": 10, " 7 ": 7, "+5": 5, "1_0": 10} {
		s, err := loadText(t, sshEnv+fmt.Sprintf("SSH_MAX_CONCURRENT_EXEC='%s'\n", raw))
		if err != nil || s.MaxConcurrentExec != want {
			t.Errorf("%q: got %v, %v", raw, s, err)
		}
	}
	for _, raw := range []string{"0x10", "1__0", "4.0", "٣x"} {
		if _, err := loadText(t, sshEnv+"SSH_MAX_CONCURRENT_EXEC="+raw+"\n"); !errs.IsCode(err, errs.ConfigInvalid) {
			t.Errorf("%q must be rejected, got %v", raw, err)
		}
	}
}

func TestAliasResolver(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".ghosthand.env"), "SSH_HOST_ALIAS=prod\nREMOTE_PROJECT_ROOT=/srv\n")
	s, err := LoadSettings(LoadOptions{CWD: dir, AliasResolver: func(alias, user string, port *int) (*sshcfg.Resolution, error) {
		if alias != "prod" || user != "" || port != nil {
			t.Errorf("resolver got %q %q %v", alias, user, port)
		}
		return &sshcfg.Resolution{
			Target:      Endpoint{Host: "h", User: "u", Port: 2200, Keys: []string{"k"}},
			Jumps:       []Endpoint{{Host: "jump"}},
			ConfigFiles: []string{"c"},
		}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Target() != "u@h:2200" || len(s.Jumps) != 1 || len(s.IdentityFiles) != 1 || len(s.SSHConfigFiles) != 1 {
		t.Errorf("unexpected settings %+v", s)
	}
}

func TestAliasFromSSHConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	writeFile(t, filepath.Join(home, ".ssh", "config"), "Include hosts\n")
	writeFile(t, filepath.Join(home, ".ssh", "hosts"),
		"Host prod\n HostName h.example\n User stanza\n Port 2200\n IdentityFile none\n ProxyJump gate\n")
	load := func(extra string) *Settings {
		t.Helper()
		s, err := loadText(t, "SSH_HOST_ALIAS=prod\nREMOTE_PROJECT_ROOT=/srv\n"+extra)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := load("")
	if s.Target() != "stanza@h.example:2200" || s.IdentityFiles == nil || len(s.IdentityFiles) != 0 ||
		len(s.Jumps) != 1 || s.Jumps[0].Host != "gate" || len(s.SSHConfigFiles) != 2 {
		t.Errorf("unexpected settings %+v", s)
	}
	s = load("SSH_USER=me\nSSH_PORT=22\nSSH_KEY_PATH=~/key\n")
	if s.Target() != "me@h.example:22" || s.Key != filepath.Join(home, "key") {
		t.Errorf("project settings must win: %s, key %s", s.Target(), s.Key)
	}
	if _, err := loadText(t, sshEnv+"SSH_HOST_ALIAS=prod\n"); !errs.IsCode(err, errs.ConfigInvalid) {
		t.Errorf("SSH_HOST and SSH_HOST_ALIAS: %v", err)
	}
}

func TestEnvFileErrors(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.env")
	if err := os.WriteFile(bad, []byte("A=\xff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for file, code := range map[string]string{
		bad: errs.ConfigInvalid, dir: errs.ConfigInvalid, dir + "\x00": errs.ConfigInvalid,
		filepath.Join(dir, "missing"): errs.ConfigMissing,
	} {
		if _, err := LoadSettings(LoadOptions{EnvFile: file}); !errs.IsCode(err, code) {
			t.Errorf("%q: got %v, want %s", file, err, code)
		}
	}
}

func TestResolveOutputLimit(t *testing.T) {
	ptr := func(v int) *int { return &v }
	for _, tc := range []struct {
		fallback  int
		requested *int
		limit     int
		clamped   bool
	}{
		{12000, nil, 12000, false},
		{12000, ptr(100), 100, false},
		{12000, ptr(200000), 200000, false},
		{12000, ptr(200001), 200000, true},
		{300000, ptr(250000), 250000, false},
		{300000, ptr(300001), 300000, true},
	} {
		limit, clamped, err := ResolveOutputLimit(tc.fallback, tc.requested, 100, "max_chars")
		if err != nil || limit != tc.limit || (clamped != nil) != tc.clamped {
			t.Errorf("%+v: got %d %v %v", tc, limit, clamped, err)
		}
	}
	_, _, err := ResolveOutputLimit(12000, ptr(99), 100, "max_chars")
	if !errs.IsCode(err, errs.InvalidArgument) || !strings.Contains(err.Error(), "max_chars must be an integer >= 100") {
		t.Errorf("got %v", err)
	}
}

func TestFindProjectDirIgnoresPlainDotenv(t *testing.T) {
	root := resolvedTempDir(t)
	deep := filepath.Join(root, "a", "b")
	writeFile(t, filepath.Join(deep, ".env"), "")
	// A directory with the marker name is not a marker file.
	if err := os.MkdirAll(filepath.Join(root, "a", ".ghosthand.env"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := FindProjectDir(deep); err != nil || got != deep {
		t.Errorf("without marker: got %q, %v", got, err)
	}
	writeFile(t, filepath.Join(root, ".ghosthand.env"), "")
	if got, err := FindProjectDir(deep); err != nil || got != root {
		t.Errorf("with marker: got %q, %v, want %q", got, err, root)
	}
}

func TestConfigFingerprintTracksEdits(t *testing.T) {
	dir := t.TempDir()
	read := func(envFile string) EnvFingerprint {
		t.Helper()
		fp, err := ConfigFingerprint(dir, envFile)
		if err != nil {
			t.Fatal(err)
		}
		return fp
	}
	if read("") != (EnvFingerprint{}) {
		t.Error("missing files must be absent")
	}
	writeFile(t, filepath.Join(dir, ".env"), "A=1")
	first := read("")
	if first[0].Present || !first[1].Present || first[1].Size != 3 {
		t.Errorf("unexpected fingerprint %+v", first)
	}
	writeFile(t, filepath.Join(dir, ".env"), "A=12")
	if read("") == first {
		t.Error("an edit must change the fingerprint")
	}
	if fp := read(filepath.Join(dir, ".env")); !fp[0].Present || fp[1].Present {
		t.Errorf("explicit env file fingerprint %+v", fp)
	}
	if fp := read(dir); fp[0].Present {
		t.Error("a directory is not a regular env file")
	}
}

func TestLoadUserConfig(t *testing.T) {
	dir := resolvedTempDir(t)
	file := filepath.Join(dir, "config.toml")
	if cfg, err := LoadUserConfig(file); err != nil || cfg.EnableSudo || cfg.IdleTimeoutSeconds != 1200 {
		t.Fatalf("missing file: %+v, %v", cfg, err)
	}
	writeFile(t, file, fmt.Sprintf("enable_sudo = false\nsudo_projects = ['%s', '%s']\nidle_timeout_seconds = 5\n",
		dir, filepath.Join(dir, "gone")))
	cfg, err := LoadUserConfig(file)
	if err != nil || cfg.IdleTimeoutSeconds != 5 {
		t.Fatalf("got %+v, %v", cfg, err)
	}
	if !cfg.SudoAllowed(dir) || cfg.SudoAllowed(filepath.Dir(dir)) {
		t.Error("only the listed project may use sudo")
	}
	// Both sides name the same missing directory, but neither can be canonicalized.
	if cfg.SudoAllowed(filepath.Join(dir, "gone")) {
		t.Error("an unresolvable project must be denied")
	}

	for content, field := range map[string]string{
		"enable_sudo = 1":                       "enable_sudo",
		"enable_sudo = 'true'":                  "enable_sudo",
		"sudo_projects = 'x'":                   "sudo_projects",
		"sudo_projects = ['relative']":          "sudo_projects",
		"sudo_projects = [1]":                   "sudo_projects",
		"idle_timeout_seconds = 0":              "idle_timeout_seconds",
		"idle_timeout_seconds = 1.5":            "idle_timeout_seconds",
		"idle_timeout_seconds = true":           "idle_timeout_seconds",
		"enable_sudo = false\nenable-sudo = 1":  "enable-sudo",
		"Enable_Sudo = true":                    "Enable_Sudo",
		"[sudo]\nenabled = true":                "sudo",
		"enable_sudo.nested = true":             "enable_sudo",
		"enable_sudo = false\n[[extra]]\nx = 1": "extra",
	} {
		writeFile(t, file, content)
		_, err := LoadUserConfig(file)
		got, ok := errs.As(err)
		if !ok || got.ErrorCode != errs.ConfigInvalid {
			t.Errorf("%q: got %v, want CONFIG_INVALID", content, err)
			continue
		}
		if fields, _ := got.Details["fields"].([]string); !slices.Equal(fields, []string{field}) {
			t.Errorf("%q: fields = %v, want [%s]", content, got.Details["fields"], field)
		}
	}
	for _, content := range []string{"enable_sudo = ", "enable_sudo = true\nenable_sudo = true", "x = '\xff'"} {
		writeFile(t, file, content)
		if _, err := LoadUserConfig(file); !errs.IsCode(err, errs.ConfigInvalid) {
			t.Errorf("%q: got %v", content, err)
		}
	}
	if _, err := LoadUserConfig(dir); !errs.IsCode(err, errs.ConfigInvalid) {
		t.Errorf("directory: got %v", err)
	}
}

func TestPathCanonicalization(t *testing.T) {
	dir := resolvedTempDir(t)
	real := filepath.Join(dir, "RealDir")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	want, err := CanonicalPath(real)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if want != strings.ToLower(real) {
			t.Errorf("canonical form %q is not lowercase of %q", want, real)
		}
		if got, err := CanonicalPath(strings.ToUpper(real)); err != nil || got != want {
			t.Errorf("case variant: got %q, %v", got, err)
		}
	}
	if _, err := CanonicalPath(filepath.Join(real, "missing")); err == nil {
		t.Error("CanonicalPath must fail for a missing path")
	}
	missing := filepath.Join(real, "missing", "child")
	if got, err := ResolvePath(missing); err != nil || got != missing {
		t.Errorf("ResolvePath(missing) = %q, %v", got, err)
	}
	for _, resolve := range []func(string) (string, error){CanonicalPath, ResolvePath, CacheKeyPath} {
		if _, err := resolve("a\x00b"); err == nil {
			t.Error("NUL must be rejected")
		}
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}
	if got, err := CanonicalPath(link); err != nil || got != want {
		t.Errorf("symlink: got %q, %v, want %q", got, err, want)
	}
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "nowhere"), dangling); err != nil {
		t.Fatal(err)
	}
	if got, err := ResolvePath(filepath.Join(dangling, "x")); err != nil || got != filepath.Join(dir, "nowhere", "x") {
		t.Errorf("dangling symlink: got %q, %v", got, err)
	}
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	if got, err := ResolvePath(loop); err == nil {
		t.Errorf("symlink loop resolved to %q", got)
	}
}

func TestRemotePaths(t *testing.T) {
	for raw, want := range map[string]string{
		"/srv//app/./": "/srv/app", "//srv/x": "//srv/x", "///srv": "/srv", "/": "/", "a/../b": "a/../b", ".": ".",
	} {
		if got := NormalizePOSIX(raw); got != want {
			t.Errorf("NormalizePOSIX(%q) = %q, want %q", raw, got, want)
		}
	}
	if got, err := CleanRemotePath("a//b/./c/", true); err != nil || got != "a/b/c" {
		t.Errorf("got %q, %v", got, err)
	}
	if got, err := CleanRemotePath("/etc/hosts", false); err != nil || got != "/etc/hosts" {
		t.Errorf("got %q, %v", got, err)
	}
	for _, tc := range []struct {
		raw      string
		relative bool
		code     string
	}{
		{"", false, errs.InvalidArgument},
		{"a\x00b", false, errs.InvalidArgument},
		{`a\b`, false, errs.InvalidArgument},
		{"a/../b", false, errs.PathOutsideRoot}, // Harmless after cleaning, but still rejected.
		{"..", true, errs.PathOutsideRoot},
		{"/etc", true, errs.PathOutsideRoot},
	} {
		if _, err := CleanRemotePath(tc.raw, tc.relative); !errs.IsCode(err, tc.code) {
			t.Errorf("CleanRemotePath(%q, %v): got %v, want %s", tc.raw, tc.relative, err, tc.code)
		}
	}
}

func directoryLink(t *testing.T, link, target string) {
	t.Helper()
	if runtime.GOOS == "windows" { // Unlike symlinks, junctions need no privilege.
		if output, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			t.Fatalf("mklink: %v: %s", err, output)
		}
	} else if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestResolvePathBoundsDanglingLinks(t *testing.T) {
	dir, err := ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Links that lead through each other never settle.
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	directoryLink(t, first, filepath.Join(second, "a"))
	directoryLink(t, second, filepath.Join(first, "b"))
	if got, err := ResolvePath(filepath.Join(first, "x")); err == nil {
		t.Errorf("resolved a link cycle to %q", got)
	}
	// Windows detects that cycle itself, so a long chain to a missing target checks our own limit.
	chain := func(i int) string { return filepath.Join(dir, fmt.Sprint("link", i)) }
	for i := range maxSymlinks + 1 {
		directoryLink(t, chain(i), chain(i+1))
	}
	if got, err := ResolvePath(chain(0)); err == nil {
		t.Errorf("followed %d links to %q", maxSymlinks+1, got)
	}
	if got, err := ResolvePath(filepath.Join(chain(1), "x")); err != nil || got != filepath.Join(chain(maxSymlinks+1), "x") {
		t.Errorf("%d links: got %q, %v", maxSymlinks, got, err)
	}
}

func TestDotenvUnclosedKeyQuote(t *testing.T) {
	file := filepath.Join(t.TempDir(), "x.env")
	writeFile(t, file, "'A=1\nSSH_USER=u\r\nX='y'\n'Q'=z\n")
	got, err := ParseDotenvFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, binding := range got {
		keys = append(keys, binding.Key)
	}
	if strings.Join(keys, ",") != "SSH_USER,X,Q" {
		t.Errorf("keys = %q", keys)
	}
}

func TestValidWSLDistro(t *testing.T) {
	for name, want := range map[string]bool{
		"*": true, "Ubuntu-22.04": true, "": false, "-d": false, "a b": false, "a/b": false, "a*": false, "a\x00": false,
	} {
		if got := ValidWSLDistro(name); got != want {
			t.Errorf("%q: got %v", name, got)
		}
	}
}
