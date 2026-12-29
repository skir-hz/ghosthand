package sshcfg

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
)

// setup writes ~/.ssh files into an isolated home directory; keys are relative to ~/.ssh.
func setup(t *testing.T, files map[string]string) (home string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOGNAME", "local")
	for name, content := range files {
		path := filepath.Join(home, ".ssh", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func resolve(t *testing.T, config string) (*Resolution, error) {
	t.Helper()
	setup(t, map[string]string{"config": config})
	return ResolveAlias("target", "", nil)
}

func mustResolve(t *testing.T, config string) *Resolution {
	t.Helper()
	resolution, err := resolve(t, config)
	if err != nil {
		t.Fatalf("%q: %v", config, err)
	}
	return resolution
}

func wantInvalid(t *testing.T, title string, err error, message string) {
	t.Helper()
	structured, ok := errs.As(err)
	if !ok || structured.ErrorCode != errs.ConfigInvalid || !strings.Contains(structured.Message, message) {
		t.Errorf("%s: got %v, want CONFIG_INVALID %q", title, err, message)
	}
}

func TestDirectives(t *testing.T) {
	got := mustResolve(t, "\ufeffStrictHostKeyChecking no\r\nForwardAgent yes\r\nUnknown \"unbalanced\r\n"+
		"Host other\n User wrong\n HostName 'unbalanced\n"+
		"Host target # comment\n HOSTNAME = real.example\n user=first\n\tPort\t2200 # inline\n"+
		" IdentityFile \"key one\"\n UserKnownHostsFile /dev/null\n IdentitiesOnly yes\n"+
		"Host *\n HostName later\n User later\n Port 1\n IdentityFile C:\\keys\\two\n").Target
	want := Endpoint{Host: "real.example", User: "first", Port: 2200, Keys: []string{"key one", `C:\keys\two`}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got := mustResolve(t, "").Target; !reflect.DeepEqual(got, Endpoint{Host: "target", User: "local", Port: 22}) {
		t.Errorf("defaults: %+v", got)
	}
}

func TestLexer(t *testing.T) {
	for line, want := range map[string][]string{
		`a b	c`:              {"a", "b", "c"},
		`a "b c" d#e # rest`: {"a", "b c", "d#e"},
		`"a b"c'd "e'`:       {`a bcd "e`},
		`C:\dir\file a\ b`:   {`C:\dir\file`, "a b"},
		`\"q\' \\x "a\ b"`:   {`"q'`, `\x`, `a\ b`},
		`"" x\`:              {"", `x\`},
		"":                   nil,
	} {
		if got, err := splitArgs(line); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: got %q, %v; want %q", line, got, err, want)
		}
	}
	if _, err := splitArgs(`"open`); err == nil {
		t.Error("unbalanced quotes must fail")
	}
}

func TestHostPatterns(t *testing.T) {
	for _, tc := range []struct {
		patterns, host string
		want           bool
	}{
		{"target", "TARGET", true}, {"TAR*", "target", true}, {"t?rget", "target", true}, {"t?get", "target", false},
		{"*", "", true}, {"**a*b*", "xaxxb", true}, {"*a", "ab", false}, {"", "x", false},
		{"other,target", "target", true}, {"!target,*", "target", false}, {"*,!tar*", "target", false}, {"!other", "target", false},
		{"[ab]", "a", false}, {"[AB]", "[ab]", true}, {"[*]:22?", "[h]:220", true}, {"中?", "中文", true},
	} {
		if got := MatchPatterns(tc.patterns, tc.host); got != tc.want {
			t.Errorf("%q against %q: got %v", tc.patterns, tc.host, got)
		}
	}
	if got := mustResolve(t, "Host a,b !x target\n Port 5\nHost * !target\n User u\n").Target; got.Port != 5 || got.User != "local" {
		t.Errorf("got %+v", got)
	}
	// Adversarial wildcards must not backtrack exponentially.
	if MatchPatterns(strings.Repeat("*a", 200)+"b", strings.Repeat("a", 5000)) {
		t.Error("unexpected match")
	}
}

func TestNone(t *testing.T) {
	got := mustResolve(t, "Host target\n User none\n ProxyJump None\n ProxyCommand NONE\n IdentityFile none\n"+
		"Host *\n User later\n ProxyJump jump\n ProxyCommand nc %h\n")
	if got.Target.User != "local" || got.Jumps != nil {
		t.Errorf("none must block later stanzas: %+v", got)
	}
	if got.Target.Keys == nil || len(got.Target.Keys) != 0 {
		t.Errorf("IdentityFile none must give an empty, non-nil list: %#v", got.Target.Keys)
	}
	if keys := mustResolve(t, "Host target\n Port 1\n").Target.Keys; keys != nil {
		t.Errorf("without IdentityFile the list must be nil: %#v", keys)
	}
}

func TestForbiddenDirectives(t *testing.T) {
	for config, message := range map[string]string{
		"Host other\n Match all\n":                                "OpenSSH Match is unsupported",
		"match exec \"true\n":                                     "OpenSSH Match is unsupported",
		"\"Match\" host x\n":                                      "OpenSSH Match is unsupported",
		"Match=all\n":                                             "OpenSSH Match is unsupported",
		"ProxyCommand ssh -W %h:%p gate\n":                        "ProxyCommand is unsupported",
		"ProxyCommand=sh -c \"it's\n":                             "ProxyCommand is unsupported",
		"ProxyCommand = \"none\"\n":                               "ProxyCommand is unsupported",
		"ProxyCommand\n":                                          "Cannot load",
		"Host target\n ProxyJump a\nHost a\n ProxyJump b\n":       "List all ProxyJump hops on the target",
		"ProxyJump target\n":                                      "List all ProxyJump hops on the target",
		"Host target\n ProxyJump a\nHost a\n ProxyCommand nc x\n": "ProxyCommand is unsupported",
		"Host target\n ProxyJump a,,b\n":                          "Expected ProxyJump",
		"Host target\n ProxyJump ssh://a\n":                       "Expected ProxyJump",
		"ProxyJump a b\n":                                         "Cannot load",
		"Host target\n ProxyJump a:0\n":                           "between 1 and 65535",
		"Host target\n ProxyJump a:65536\n":                       "between 1 and 65535",
		"Host target\n ProxyJump a:99999999999999999999\n":        "between 1 and 65535",
		"Port 0\n":                             "between 1 and 65535",
		"Port -1\n":                            "between 1 and 65535",
		"Port 65536\n":                         "between 1 and 65535",
		"Port 70000000\n":                      "between 1 and 65535",
		"Port ssh\n":                           "Cannot load",
		"Port\n":                               "Cannot load",
		"User a b\n":                           "Cannot load",
		"User \"a\n":                           "Cannot load",
		"HostName %p\n":                        "Cannot load",
		"IdentityFile %z":                      "Cannot load",
		"IdentityFile ${GHOSTHAND_TEST_UNSET}": "Cannot load",
	} {
		_, err := resolve(t, config)
		wantInvalid(t, strconv.Quote(config), err, message)
	}
	mustResolve(t, "Host other\n ProxyCommand nc x\nHost target\n Port 1\n")

	setup(t, nil)
	_, err := ResolveAlias("target", "", nil)
	wantInvalid(t, "missing config", err, "Cannot load OpenSSH alias configuration")
}

func TestTokens(t *testing.T) {
	home := setup(t, map[string]string{"config": "HostName %h.Example%%\nUser remote\nPort 2222\n" +
		"IdentityFile ~/.ssh/%n-%h-%p-%r-%u-%%h\nIdentityFile %d/x\nIdentityFile ${GHOSTHAND_TEST_KEY}\nIdentityFile a-%L-%l-%C\n"})
	t.Setenv("GHOSTHAND_TEST_KEY", "from-%h-env")
	got, err := ResolveAlias("target", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Target.Host != "target.Example%" {
		t.Errorf("HostName %q", got.Target.Host)
	}
	want := []string{
		filepath.Join(home, ".ssh", "target-target.example%-2222-remote-local-%h"),
		filepath.Join(home, "x"), "from-%h-env", // Expansion is a single pass.
	}
	if !slices.Equal(got.Target.Keys[:3], want) {
		t.Errorf("got %q, want %q", got.Target.Keys[:3], want)
	}
	host, _ := os.Hostname()
	short, _, _ := strings.Cut(host, ".")
	if key := got.Target.Keys[3]; !strings.HasPrefix(key, "a-"+short+"-"+host+"-") || len(key) != len("a--")+len(short)+len(host)+1+40 {
		t.Errorf("unexpected %q", key)
	}
	_, err = resolve(t, "IdentityFile %i\n")
	if runtime.GOOS == "windows" {
		wantInvalid(t, "%i on Windows", err, "Cannot load")
	} else if err != nil {
		t.Error(err)
	}
}

func TestInclude(t *testing.T) {
	home := setup(t, map[string]string{
		// The include inside the matching stanza ends that stanza: matching restarts afterwards.
		"config": "Include missing nowhere/*\nInclude conf.d/* ~/.ssh/extra\nHost other\n Include broken\n" +
			"Host target\n Include sub/nested\n User after\n",
		"conf.d/20-b":   "Host target\n Port 20\n",
		"conf.d/10-a":   "Host target\n Port 10\nHost other\n",
		"conf.d/.a.swp": "Match all\n",
		"broken":        "Match all\n",
		"extra":         "Host nobody\n",
		"sub/nested":    "Include relative\nHost nobody\n",
		"relative":      "HostName relative.example\n", // Relative to ~/.ssh, not to ~/.ssh/sub.
		"sub/relative":  "Match all\n",
	})
	if err := os.Mkdir(filepath.Join(home, ".ssh", "conf.d", "directory"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveAlias("target", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Target.Port != 10 || got.Target.User != "after" || got.Target.Host != "relative.example" {
		t.Errorf("got %+v", got.Target)
	}
	var files []string
	for _, name := range []string{"config", "conf.d/10-a", "conf.d/20-b", "extra", "sub/nested", "relative"} {
		files = append(files, filepath.Join(home, ".ssh", filepath.FromSlash(name)))
	}
	if !slices.Equal(got.ConfigFiles, files) {
		t.Errorf("ConfigFiles %q, want %q", got.ConfigFiles, files)
	}
	// After an Include in a non-matching stanza nothing changes, so its remaining lines stay skipped.
	if got := mustResolve(t, "Host other\n Include x\n Port 5\n").Target.Port; got != 22 {
		t.Errorf("port %d", got)
	}
}

func TestIncludeAbsoluteAndMatchInside(t *testing.T) {
	home := setup(t, map[string]string{"abs": "Host other\n Match all\n"})
	path := filepath.Join(home, ".ssh", "config")
	if err := os.WriteFile(path, []byte("Include \""+filepath.Join(home, ".ssh", "abs")+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := ResolveAlias("target", "", nil)
	wantInvalid(t, "Match in an included file", err, "OpenSSH Match is unsupported")
}

func TestIncludeLimits(t *testing.T) {
	setup(t, map[string]string{"config": "Include a\n", "a": "Include b\n", "b": "Include a\n"})
	_, err := ResolveAlias("target", "", nil)
	wantInvalid(t, "cycle", err, "Cannot load")

	for depth, ok := range map[int]bool{maxIncludeDepth: true, maxIncludeDepth + 1: false} {
		files := map[string]string{"config": "Include 1\n"}
		for i := 1; i < depth; i++ {
			files[strconv.Itoa(i)] = "Include " + strconv.Itoa(i+1) + "\n"
		}
		files[strconv.Itoa(depth)] = "Port 7\n"
		setup(t, files)
		got, err := ResolveAlias("target", "", nil)
		if ok && (err != nil || got.Target.Port != 7) {
			t.Errorf("depth %d: %v, %v", depth, got, err)
		} else if !ok {
			wantInvalid(t, "depth", err, "Cannot load")
		}
	}
	// Reading a file twice without a cycle is fine and listed once.
	setup(t, map[string]string{"config": "Include a a\n", "a": "Port 3\n"})
	if got, err := ResolveAlias("target", "", nil); err != nil || len(got.ConfigFiles) != 2 {
		t.Errorf("repeated include: %+v, %v", got, err)
	}
}

func TestProxyJump(t *testing.T) {
	got := mustResolve(t, "Host target\n ProxyJump admin@gate,inner:2201,plain\n"+
		"Host gate\n HostName gate.example\n User ignored\n Port 2200\n IdentityFile none\n"+
		"Host inner\n User inner-user\n Port 1\n ProxyJump none\n IdentityFile k\n").Jumps
	want := []Endpoint{
		{Host: "gate.example", User: "admin", Port: 2200, Keys: []string{}},
		{Host: "inner", User: "inner-user", Port: 2201, Keys: []string{"k"}},
		{Host: "plain", User: "local", Port: 22},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestOverrides(t *testing.T) {
	setup(t, map[string]string{"config": "Host target\n User u\n Port 5\n ProxyJump gate\nHost gate\n Port 6\n"})
	port := 2222
	got, err := ResolveAlias("target", "me", &port)
	if err != nil || got.Target.User != "me" || got.Target.Port != 2222 || got.Jumps[0].Port != 6 || got.Jumps[0].User != "local" {
		t.Errorf("overrides must apply to the target only: %+v, %v", got, err)
	}
}
