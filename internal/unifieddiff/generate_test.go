package unifieddiff

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func generate(before, after []string) string {
	return strings.Join(slices.Collect(Generate("a/f", "b/f", before, after)), "")
}

func TestGenerate(t *testing.T) {
	const header = "--- a/f\n+++ b/f\n"
	for name, tc := range map[string]struct {
		before, after []string
		want          string
	}{
		"both empty":    {nil, nil, ""},
		"equal":         {[]string{"a\n"}, []string{"a\n"}, ""},
		"create":        {nil, []string{"a\n", "b\n"}, header + "@@ -0,0 +1,2 @@\n+a\n+b\n"},
		"insert":        {[]string{"a\n", "b\n"}, []string{"a\n", "x\n", "b\n"}, header + "@@ -1,0 +2 @@\n+x\n"},
		"two hunks":     {[]string{"a\n", "b\n", "c\n"}, []string{"b\n", "C\n"}, header + "@@ -1 +0,0 @@\n-a\n@@ -3 +2 @@\n-c\n+C\n"},
		"line breaks":   {[]string{"a\r", "b\r\n", "c"}, []string{"a\r", "b\n", "c"}, header + "@@ -2 +2 @@\n-b\r\n+b\n"},
		"no line break": {[]string{"a"}, []string{"b\r"}, header + "@@ -1 +1 @@\n-a\n\\ No newline at end of file\n+b\r"},
	} {
		if got := generate(tc.before, tc.after); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
	for range Generate("a", "b", []string{"1\n", "2\n"}, []string{"3\n"}) {
		break // Must not panic.
	}
}

// Python ignores popular lines as anchors in long files, which leads to other hunks. The digest is the one
// of ”.join(difflib.unified_diff(before, after, 'a/f', 'b/f', n=0)).
func TestGenerateWithPopularLinesMatchesPython(t *testing.T) {
	var before []string
	for i := range 400 {
		line := fmt.Sprintf("line %d\n", i%90)
		if i%4 == 3 {
			line = "}\n"
		}
		before = append(before, line)
	}
	after := slices.Concat(before[:50], []string{"new\n"}, before[53:200], before[210:300], []string{"}\n", "}\n"}, before[300:])
	got := generate(before, after)
	sum := sha256.Sum256([]byte(got))
	if digest := hex.EncodeToString(sum[:]); len(got) != 2660 || digest != "b8822b6da0d04c05c03af4beb4131a7c80eef10b23abac8847dfa4afb9681ee2" {
		t.Errorf("%d bytes, %s\n%s", len(got), digest, got)
	}
}
