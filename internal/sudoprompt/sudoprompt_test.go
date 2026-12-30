package sudoprompt

import (
	"bytes"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestParsePayload(t *testing.T) {
	const none = missingField
	for name, tc := range map[string]struct {
		payload string
		want    Review // Raw is checked separately.
	}{
		"SSH with IPv6": {
			`{"host":"2001:db8::1","port":2222,"user":"deploy","run_as":"root","cwd":"/srv/\u53d1\u5e03",` +
				`"argv":["/usr/bin/printf","a b",""],"timeout_seconds":45,"extra":true}`,
			Review{Target: "deploy@[2001:db8::1]:2222", RunAs: "root", CWD: "/srv/发布", ExecTimeout: "45s",
				Argv: []string{"/usr/bin/printf", "a b", ""}, RequirePassword: true},
		},
		"bracketed host": {`{"host":"[::1]","port":22}`, Review{Target: "[::1]:22", RunAs: none, CWD: none, ExecTimeout: none, RequirePassword: true}},
		"malformed fields": {
			`{"host":"build.example.net","port":false,"argv":["/bin/true",null],"timeout_seconds":-1,"user":7,"cwd":""}`,
			Review{Target: "build.example.net", RunAs: none, CWD: none, ExecTimeout: none, RequirePassword: true},
		},
		"numbers that are not integers": {
			`{"host":"h","port":22.0,"timeout_seconds":1e2,"argv":"ls"}`,
			Review{Target: "h", RunAs: none, CWD: none, ExecTimeout: none, RequirePassword: true},
		},
		"port range":      {`{"host":"h","port":65536,"timeout_seconds":0}`, Review{Target: "h", RunAs: none, CWD: none, ExecTimeout: none, RequirePassword: true}},
		"boolean timeout": {`{"host":"h","port":true,"timeout_seconds":true}`, Review{Target: "h", RunAs: none, CWD: none, ExecTimeout: none, RequirePassword: true}},
		"WSL as root": {
			`{"wsl_distro":"Ubuntu-22.04","user":"root","run_as":"root","cwd":"/srv","argv":["/usr/bin/id","-u"],"timeout_seconds":30,"require_password":false}`,
			Review{Target: "wsl:root@Ubuntu-22.04", RunAs: "root", CWD: "/srv", ExecTimeout: "30s", Argv: []string{"/usr/bin/id", "-u"}},
		},
		"WSL without user":  {`{"wsl_distro":"Debian-12","port":2222}`, Review{Target: "wsl:Debian-12", RunAs: none, CWD: none, ExecTimeout: none, RequirePassword: true}},
		"user without host": {`{"user":"u"}`, Review{Target: "u@" + none, RunAs: none, CWD: none, ExecTimeout: none, RequirePassword: true}},
		"wrong key case":    {`{"HOST":"h","Require_Password":false}`, Review{Target: none, RunAs: none, CWD: none, ExecTimeout: none, RequirePassword: true}},
		"lone surrogates": {
			`{"host":"\ud83d\ude00\udc00","argv":["\\ud800","\ud800\ud800","\uD83Dx"]}`,
			Review{Target: `😀\udc00`, RunAs: none, CWD: none, ExecTimeout: none, Argv: []string{`\ud800`, `\ud800\ud800`, `\uD83Dx`}, RequirePassword: true},
		},
	} {
		got := ParsePayload([]byte(tc.payload))
		if got.Raw == "" {
			t.Errorf("%s: no raw text", name)
		}
		got.Raw = ""
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, tc.want)
		}
	}
	for payload, raw := range map[string]string{
		"":                            "",
		"legacy review\n/bin/true":    "legacy review\n/bin/true",
		`["/bin/true"]`:               `["/bin/true"]`,
		"null":                        "null",
		`{"host":"h"} {"host":"x"}`:   `{"host":"h"} {"host":"x"}`,
		"{\"host\":\"h\xe4\"}":        `{"host":"h\xe4"}`,
		"a\x1b[2K\rb\x00":             `a\x1b[2K\rb\x00`,
		` {"b":[1,{}],"a":"\u202e"} `: "{\n  \"b\": [\n    1,\n    {}\n  ],\n  \"a\": \"\\u202e\"\n}",
	} {
		got := ParsePayload([]byte(payload))
		if got.Raw != raw || !got.RequirePassword {
			t.Errorf("%q: got %q", payload, got.Raw)
		}
		if !strings.HasPrefix(payload, " ") && (got.Target != missingField || got.Argv != nil) {
			t.Errorf("%q: got %+v", payload, got)
		}
	}
}

func TestPasswordIsRequiredByDefault(t *testing.T) {
	for value, want := range map[string]bool{
		"false": false, "true": true, `"false"`: true, "0": true, "null": true, "[]": true, `""`: true, "{}": true,
	} {
		if got := ParsePayload([]byte(`{"require_password":` + value + `}`)); got.RequirePassword != want {
			t.Errorf("%s: got %v", value, got.RequirePassword)
		}
	}
}

func TestVisibleLine(t *testing.T) {
	for input, want := range map[string]string{
		"plain text 'q' \"d\" \\ 中文 é 😀": "plain text 'q' \"d\" \\ 中文 é 😀",
		"a\tb\nc\rd":                     `a\tb\nc\rd`,
		"\x00\x07\x1b[31m\x7f\u0085":     `\x00\x07\x1b[31m\x7f\x85`,
		"\u202eabc\u2066\u2069":          `\u202eabc\u2066\u2069`,
		"\u200b\u200d\ufeff\u00ad":       `\u200b\u200d\ufeff\xad`,
		"\u00a0\u3000\u2028\u2029":       `\xa0\u3000\u2028\u2029`,
		"\ue000\U000e0001\U0010ffff":     `\ue000\U000e0001\U0010ffff`,
		"bad\xff\xed\xa0\x80 \ufffd":     "bad\\xff\\xed\\xa0\\x80 \ufffd",
	} {
		if got := VisibleLine(input); got != want {
			t.Errorf("%q: got %s, want %s", input, got, want)
		}
	}
}

func TestFormatCommand(t *testing.T) {
	head, args := FormatCommand([]string{"/opt/my tools/printf", "", "two words", "it's", "$HOME", "a\nb\u202e", "-x=1"})
	if head != `'/opt/my tools/printf'` || args != ` '' 'two words' 'it'"'"'s' '$HOME' 'a\nb\u202e' -x=1` {
		t.Errorf("got %s and %s", head, args)
	}
	if head, args := FormatCommand(nil); head != "" || args != "" {
		t.Errorf("got %q and %q", head, args)
	}
	if head, got := (Review{}).commandText(false); head != "" || got != missingField {
		t.Errorf("got %q", got)
	}
	if head, got := (Review{Raw: "raw"}).commandText(false); head != "" || got != "raw" {
		t.Errorf("got %q", got)
	}
}

func TestValidatePassword(t *testing.T) {
	for password, want := range map[string]bool{
		"a": true, " ": true, strings.Repeat("x", 127): true, strings.Repeat("密", 42) + "x": true,
		"": false, strings.Repeat("x", 128): false, strings.Repeat("密", 43): false,
		"a\x00b": false, "a\nb": false, "a\rb": false, "\xff": false, "\xed\xa0\x80": false,
	} {
		if ValidatePassword([]byte(password)) != want {
			t.Errorf("%q: want %v", password, want)
		}
	}
}

func TestDecodeUTF16Strict(t *testing.T) {
	for _, text := range []string{"", "pässwörd", "密码", "😀x\U0010ffff", "\ufffd"} {
		got, ok := DecodeUTF16Strict(utf16.Encode([]rune(text)))
		if !ok || string(got) != text {
			t.Errorf("%q: got %q, %v", text, got, ok)
		}
	}
	for _, units := range [][]uint16{
		{0xd83d}, {'a', 0xd83d}, {0xd83d, 'a'}, {0xde00}, {0xde00, 0xd83d}, {'a', 0xdc00, 'b'}, {0xd83d, 0xd83d, 0xde00},
	} {
		if got, ok := DecodeUTF16Strict(units); ok || got != nil {
			t.Errorf("%x: got %q", units, got)
		}
	}
	units := slices.Repeat([]uint16{0xffff}, 200)
	if got, _ := DecodeUTF16Strict(units); len(got) != 600 || cap(got) < 600 {
		t.Errorf("got %d bytes", len(got))
	}
}

func TestUnavailableOutsideWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("covered by the desktop tests")
	}
	var out bytes.Buffer
	if code := Run(strings.NewReader("{}"), &out); code != ExitUnavailable || out.Len() != 0 {
		t.Errorf("exit code %d, output %q", code, out.String())
	}
}
