package pytext

import (
	"reflect"
	"testing"
)

func TestSplitLines(t *testing.T) {
	for in, want := range map[string][]string{
		"": nil, "a": {"a"}, "a\n": {"a"}, "a\n\nb": {"a", "", "b"}, "a\r\nb\rc\r": {"a", "b", "c"},
		"a\u2028b\x1cc\x85": {"a", "b", "c\x85"}, "中\u0085文": {"中", "文"},
	} {
		if got := SplitLines(in); !reflect.DeepEqual(got, want) {
			t.Errorf("SplitLines(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitLinesKeepEnds(t *testing.T) {
	for in, want := range map[string][]string{
		"": nil, "a": {"a"}, "a\n": {"a\n"}, "\n\n": {"\n", "\n"}, "a\r\nb\rc\r": {"a\r\n", "b\r", "c\r"}, "\r\r\n": {"\r", "\r\n"}, "\n\r": {"\n", "\r"},
		"a\vb\fc\x1cd\x1de\x1ef": {"a\v", "b\f", "c\x1c", "d\x1d", "e\x1e", "f"}, "中\u0085文\u2028字\u2029": {"中\u0085", "文\u2028", "字\u2029"},
		"a\x1fb\tc\x85": {"a\x1fb\tc\x85"}, // Not line breaks, the last one because it is not valid UTF-8.
	} {
		if got := SplitLinesKeepEnds(in); !reflect.DeepEqual(got, want) {
			t.Errorf("SplitLinesKeepEnds(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseInt(t *testing.T) {
	for in, want := range map[string]int64{"010": 10, " -3\n": -3, "+1_000": 1000} {
		if got, err := ParseInt(in); err != nil || got != want {
			t.Errorf("ParseInt(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "0x1", "1_", "_1", "1.0", "- 1", "99999999999999999999"} {
		if got, err := ParseInt(in); err == nil {
			t.Errorf("ParseInt(%q) = %d, want an error", in, got)
		}
	}
}

func TestQuoting(t *testing.T) {
	for in, want := range map[string]string{
		"a": `'a'`, "it's": `"it's"`, `'"`: `'\'"'`, "\n\\\x01": `'\n\\\x01'`, "中\u200b\u3000": `'中\u200b\u3000'`,
	} {
		if got := Repr(in); got != want {
			t.Errorf("Repr(%q) = %s, want %s", in, got, want)
		}
	}
	if got, want := ShellJoin([]string{"echo", "", "a b", "it's", "中", "x=1"}), `echo '' 'a b' 'it'"'"'s' '中' x=1`; got != want {
		t.Errorf("ShellJoin = %s, want %s", got, want)
	}
	if got, want := JSONString("\"\\\n\x01\u2028<中>"), "\"\\\"\\\\\\n\\u0001\u2028<中>\""; got != want {
		t.Errorf("JSONString = %q, want %q", got, want)
	}
}
