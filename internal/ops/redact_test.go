package ops

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

// loadGolden decodes the cases that scripts/export_golden.py recorded from the Python baseline.
func loadGolden(t *testing.T, name string, cases any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &struct{ Cases any }{cases}); err != nil {
		t.Fatal(err)
	}
}

// split cuts text into chunks of width characters; zero means a single chunk.
func split(text string, width int) []string {
	runes := []rune(text)
	if width <= 0 || len(runes) == 0 {
		return []string{text}
	}
	var chunks []string
	for len(runes) > 0 {
		n := min(width, len(runes))
		chunks = append(chunks, string(runes[:n]))
		runes = runes[n:]
	}
	return chunks
}

type goldenView struct {
	Display string
	Total   int
	Capture string
}

func TestGoldenRedaction(t *testing.T) {
	var cases struct {
		Buffers []struct {
			Name        string
			Input       string
			Limit       int
			ChunkWidths []int `json:"chunk_widths"`
			Expected    struct{ Redacted, Terminal, Paged goldenView }
		}
	}
	loadGolden(t, "redaction.json", &cases)
	if len(cases.Buffers) < 40 {
		t.Fatalf("only %d golden cases", len(cases.Buffers))
	}
	for _, tc := range cases.Buffers {
		for _, width := range tc.ChunkWidths {
			redacted := NewRedactedOutputBuffer(tc.Limit)
			terminal := NewTerminalOutputBuffer(tc.Limit)
			paged := NewPagedOutputBuffer(tc.Limit)
			for _, chunk := range append(split(tc.Input, width), "") {
				final := chunk == ""
				redacted.Append(chunk, final)
				terminal.Append(chunk, final)
				paged.Append(chunk, final)
			}
			for _, got := range []struct {
				name      string
				got, want goldenView
			}{
				{"redacted", goldenView{redacted.Display(), redacted.Total(), ""}, tc.Expected.Redacted},
				{"terminal", goldenView{terminal.Display(), terminal.Total(), ""}, tc.Expected.Terminal},
				{"paged", goldenView{paged.Display(), paged.Total(), paged.Capture()}, tc.Expected.Paged},
			} {
				if got.got != got.want {
					t.Errorf("%s, width %d, %s:\n got %+v\nwant %+v", tc.Name, width, got.name, got.got, got.want)
				}
			}
		}
	}
}

// segments is a compact text: every part is repeated.
type segments []struct {
	Text   string
	Repeat int
}

func (s segments) String() string {
	var b strings.Builder
	for _, part := range s {
		b.WriteString(strings.Repeat(part.Text, part.Repeat))
	}
	return b.String()
}

type goldenText struct {
	Runes  int
	SHA256 string
	Text   *string
}

func (g goldenText) check(t *testing.T, label, got string) {
	t.Helper()
	sum := sha256.Sum256([]byte(got))
	if utf8.RuneCountInString(got) != g.Runes || hex.EncodeToString(sum[:]) != g.SHA256 {
		t.Errorf("%s: got %d characters %.300q, want %d characters", label, utf8.RuneCountInString(got), got, g.Runes)
	}
}

type goldenBuffer struct {
	Display      goldenText
	Capture      *goldenText
	Total        int
	OmittedRange []int `json:"omitted_range"`
}

func (g goldenBuffer) check(t *testing.T, label string, b *OutputBuffer) {
	t.Helper()
	g.Display.check(t, label, b.Display())
	var omitted []int
	if start, end, ok := b.OmittedRange(); ok {
		omitted = []int{start, end}
	}
	if b.Total() != g.Total || !reflect.DeepEqual(omitted, g.OmittedRange) || b.Truncated() != (omitted != nil) {
		t.Errorf("%s: total %d omitted %v, want %d %v", label, b.Total(), omitted, g.Total, g.OmittedRange)
	}
}

func TestGoldenOutputBuffers(t *testing.T) {
	type streamCase struct {
		Name     string
		Limit    int
		Chunks   []segments
		Expected goldenBuffer
	}
	var cases struct {
		OutputBuffer []struct {
			Name        string
			Limit       int
			Input       segments
			ChunkWidths []int `json:"chunk_widths"`
			Expected    goldenBuffer
		} `json:"output_buffer"`
		Terminal []streamCase `json:"terminal_output_buffer"`
		Paged    []streamCase `json:"paged_output_buffer"`
	}
	loadGolden(t, "pagination.json", &cases)
	if len(cases.OutputBuffer) == 0 || len(cases.Terminal) == 0 || len(cases.Paged) == 0 {
		t.Fatal("golden cases are missing")
	}
	for _, tc := range cases.OutputBuffer {
		for _, width := range append(tc.ChunkWidths, 1, 1000) {
			b := NewOutputBuffer(tc.Limit)
			for _, chunk := range split(tc.Input.String(), width) {
				b.Append(chunk)
			}
			tc.Expected.check(t, fmt.Sprintf("%s, width %d", tc.Name, width), b)
		}
	}
	for _, tc := range cases.Terminal {
		b := NewTerminalOutputBuffer(tc.Limit)
		for _, chunk := range tc.Chunks {
			b.Append(chunk.String(), false)
		}
		b.Append("", true)
		tc.Expected.check(t, "terminal "+tc.Name, &b.OutputBuffer)
	}
	for _, tc := range cases.Paged {
		b := NewPagedOutputBuffer(tc.Limit)
		for _, chunk := range tc.Chunks {
			b.Append(chunk.String(), false)
		}
		b.Append("", true)
		tc.Expected.check(t, "paged "+tc.Name, &b.OutputBuffer)
		if tc.Expected.Capture == nil {
			t.Fatalf("%s: no capture recorded", tc.Name)
		}
		tc.Expected.Capture.check(t, "capture "+tc.Name, b.Capture())
		if b.Captured() != tc.Expected.Capture.Runes {
			t.Errorf("%s: captured %d", tc.Name, b.Captured())
		}
	}
}

func TestGoldenResolveOutputLimit(t *testing.T) {
	var cases struct {
		Limits []struct {
			DefaultLimit int `json:"default_limit"`
			Requested    *int
			MinValue     int    `json:"min_value"`
			ParamName    string `json:"param_name"`
			Limit        int
			ClampedFrom  *int `json:"clamped_from"`
			Error        *struct {
				Code    string `json:"error_code"`
				Message string
			}
		} `json:"resolve_output_limit"`
	}
	loadGolden(t, "pagination.json", &cases)
	if len(cases.Limits) == 0 {
		t.Fatal("golden cases are missing")
	}
	for i, tc := range cases.Limits {
		limit, clamped, err := config.ResolveOutputLimit(tc.DefaultLimit, tc.Requested, tc.MinValue, tc.ParamName)
		if tc.Error != nil {
			if !errs.IsCode(err, tc.Error.Code) || err.Error() != tc.Error.Message {
				t.Errorf("case %d: %v", i, err)
			}
			continue
		}
		if err != nil || limit != tc.Limit || !reflect.DeepEqual(clamped, tc.ClampedFrom) {
			t.Errorf("case %d: got %d %v %v, want %d %v", i, limit, clamped, err, tc.Limit, tc.ClampedFrom)
		}
	}
}

// collect runs raw bytes through the decoder and a buffer, as a remote stream is processed.
func collect(limit int, chunks [][]byte) [3]string {
	var dec UTF8Decoder
	redacted, paged := NewRedactedOutputBuffer(limit), NewPagedOutputBuffer(limit)
	for _, chunk := range chunks {
		text := dec.Decode(chunk)
		redacted.Append(text, false)
		paged.Append(text, false)
	}
	rest := dec.Flush()
	redacted.Append(rest, true)
	paged.Append(rest, true)
	return [3]string{redacted.Display(), paged.Display(), paged.Capture()}
}

func splitBytes(data []byte, next func() int) (chunks [][]byte) {
	for len(data) > 0 {
		n := min(next(), len(data))
		chunks = append(chunks, data[:n])
		data = data[n:]
	}
	return chunks
}

// checkSplits asserts that no way of splitting data changes the result.
func checkSplits(t *testing.T, name string, limit int, data []byte, rng *rand.Rand, rounds int) {
	t.Helper()
	want := collect(limit, [][]byte{data})
	check := func(label string, next func() int) {
		t.Helper()
		got := collect(limit, splitBytes(data, next))
		for i, view := range []string{"redacted display", "paged display", "capture"} {
			if got[i] != want[i] {
				t.Fatalf("%s, %s, %s:\ninput %q\n got %q\nwant %q", name, label, view, data, got[i], want[i])
			}
		}
	}
	for _, width := range []int{1, 2, 3, 5, 7, 13, 64} {
		check(fmt.Sprintf("width %d", width), func() int { return width })
	}
	for round := range rounds {
		limit := []int{4, 40, 400}[round%3]
		check(fmt.Sprintf("random split %d", round), func() int { return 1 + rng.IntN(limit) })
	}
}

const (
	csi = "\x1b[1;31m"
	osc = "\x1b]8;;https://example.net\x1b\\"
)

var complexStream = strings.Join([]string{
	"普通输出 😀 plain\r\n",
	"pass" + csi + "wo\x1b(Brd" + osc + "=密码😀\x1b[0m\n",
	"\x1b]0;标题\aAuthor" + csi + "ization" + strings.Repeat(" \t", 95) + ": Ba\u009b0msic\tdXNlcg==\n",
	"db_password" + strings.Repeat(" ", 187) + "= 值\r下载 10%\r下载 😀 55%\r\x1b[2K下载 100%\r\n",
	"passwordless=yes mysecret=value BearerCount=2 密token=1\n",
	"Password:\r\nBearer   \t\nSECRET=" + strings.Repeat("\u3000 ", 60) + "\n",
	"x -----BEGIN OPEN" + csi + "SSH PRIV\u009b0mATE KEY-----\rMIIE密\n-----END RSA PRIVATE KEY-----\n",
	"\x1b[0m-----END OPENSSH\x1b[K PRIVATE KEY----- GITHUB_TOKEN" + osc + "='泄露'\nafter\n",
	"-----BEGIN PRIVATE KEY-----ABC-----END PRIVATE KEY-----visible\r\n",
	"-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----\n",
	"\xff\xf0\x9f\x98\xe4\xb8bad\xed\xa0\x80\xc0\xaf bytes\n\u009d0;t\u009cBearer\ttoken\n",
	strings.Repeat("进度😀", 30) + "\rdone\r\r\n",
}, "")

func TestChunkInvariance(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for name, data := range map[string]string{
		"complete":         complexStream,
		"unterminated key": complexStream + "tail -----BEGIN EC PRIVATE KEY-----\nMHcC机密\nmore\r",
		"partial banner":   complexStream + "-----BEGIN OPENSSH PRIV",
		"partial rune":     complexStream + "Password=\t \xf0\x9f",
		"dangling escape":  complexStream + "frame\rlast\x1b]0;x",
		"empty value":      complexStream + "Password:" + strings.Repeat(" ", 200),
	} {
		for _, limit := range []int{100, 300, 100_000} {
			checkSplits(t, fmt.Sprintf("%s, limit %d", name, limit), limit, []byte(data), rng, 60)
		}
	}
	for _, secret := range []string{"密码", "dXNlcg==", "值", "MIIE", "泄露", "token\n", "ABC"} {
		if strings.Contains(collect(100_000, [][]byte{[]byte(complexStream)})[0], secret) {
			t.Errorf("%q was not redacted", secret)
		}
	}
	for _, visible := range []string{"passwordless=yes mysecret=value BearerCount=2 密token=1\n", "Password:\r\nBearer   \t\n", "visible\r\n",
		"-----BEGIN PUBLIC KEY-----\nAAAA\n"} {
		if !strings.Contains(collect(100_000, [][]byte{[]byte(complexStream)})[0], visible) {
			t.Errorf("%q must stay visible", visible)
		}
	}
}

// TestChunkInvarianceOfRandomStreams combines fragments that interact with each other at random.
func TestChunkInvarianceOfRandomStreams(t *testing.T) {
	fragments := []string{
		"password", "PassWord", "secret", "_key", "authorization", "basic", "Bearer", "api_token", "aws_secret_access_key",
		"=", ":", " ", "\t", "'", `"`, "x", "中", "😀", "\r", "\n", "\r\n", "\x1b", "[", "]", "\\", "\a", "\b", "m", "(",
		"\u009b", "\u009c", "\u009d", csi, osc, "\x1c", "\u00a0", "\u3000", "\xf0\x9f", "\xe4", "\x80", strings.Repeat(" ", 40),
		"-----", "-", "BEGIN ", "END ", "PRIVATE KEY", " BLOCK", "RSA ", "-----BEGIN PRIVATE KEY-----", "-----END PRIVATE KEY-----",
		"-----BEGIN RSA PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----", strings.Repeat("A", 40),
	}
	rng := rand.New(rand.NewPCG(3, 4))
	for round := range 3000 {
		var b strings.Builder
		for range 1 + rng.IntN(40) {
			b.WriteString(fragments[rng.IntN(len(fragments))])
		}
		checkSplits(t, fmt.Sprintf("stream %d", round), 100+rng.IntN(200), []byte(b.String()), rng, 3)
	}
}

func TestChunkInvarianceOfOversizedFrames(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	for _, size := range []int{frameLimit - 1, frameLimit, frameLimit + 1} {
		data := []byte(strings.Repeat("甲", size) + "\rold\r完成")
		want := collect(1000, [][]byte{data})
		for _, limit := range []int{7, 5000, 100_000} {
			got := collect(1000, splitBytes(data, func() int { return 1 + rng.IntN(limit) }))
			if got != want {
				t.Errorf("size %d, chunks up to %d: %.200q", size, limit, got[1])
			}
		}
		if kept := strings.HasPrefix(want[2], "甲"); kept != (size > frameLimit) || !strings.HasSuffix(want[2], "完成") {
			t.Errorf("size %d: frame kept = %v", size, kept)
		}
	}
}

func TestCredentialPrefixes(t *testing.T) {
	for input, want := range map[string]string{
		"openai_api_key = sk\n":      "openai_api_key = [REDACTED]\n",
		"passwords=1 paſsword=2\n":   "passwords=1 paſsword=2\n",
		"password '=1\n":             "password '=1\n",
		"password\"\t =1\n":          "password\"\t =[REDACTED]\n",
		"authorization: digest a\n":  "authorization: digest a\n",
		"authorization: basics a\n":  "authorization: basics a\n",
		"secret_keys=1 secret_=2\n":  "secret_keys=1 secret_=2\n",
		"9bearer x -bearer y\n":      "9bearer x -bearer [REDACTED]\n",
		"token=\u00a0\npassword=x\r": "token=\u00a0\npassword=[REDACTED]\r",
		"password=\x1c\x1dvalue":     "password=\x1c\x1d[REDACTED]",
	} {
		b := NewRedactedOutputBuffer(1000)
		b.Append(input, true)
		if got := b.Display(); got != want {
			t.Errorf("%q: got %q, want %q", input, got, want)
		}
	}
}

func TestUTF8Decoder(t *testing.T) {
	for input, want := range map[string]string{
		"":                             "",
		"ascii 中 😀":                    "ascii 中 😀",
		"\xe4\xb8":                     "\ufffd",
		"\xe4\xb8A":                    "\ufffdA",
		"\xf0\x9f\x98":                 "\ufffd",
		"\xf0\x9f\x98\xf0\x9f\x98\x80": "\ufffd😀",
		"\xc0\xaf":                     "\ufffd\ufffd",
		"\xe0\x80\x80":                 "\ufffd\ufffd\ufffd",
		"\xe0\xa0":                     "\ufffd",
		"\xed\xa0\x80":                 "\ufffd\ufffd\ufffd",
		"\xed\x9f\xbf":                 "\ud7ff",
		"\xf0\x80\x80\x80":             "\ufffd\ufffd\ufffd\ufffd",
		"\xf4\x90\x80\x80":             "\ufffd\ufffd\ufffd\ufffd",
		"\xf4\x8f\xbf\xbf":             "\U0010ffff",
		"\xf5\x80":                     "\ufffd\ufffd",
		"\x80\xbf":                     "\ufffd\ufffd",
		"\ufffd\xff":                   "\ufffd\ufffd",
		"\xe4\xb8\xe4\xb8\xad":         "\ufffd中",
	} {
		for width := 1; width <= 5; width++ {
			var dec UTF8Decoder
			got := ""
			for _, chunk := range splitBytes([]byte(input), func() int { return width }) {
				got += dec.Decode(chunk)
				if len(dec.pending) > 3 {
					t.Errorf("%q: %d bytes pending", input, len(dec.pending))
				}
			}
			if got += dec.Flush(); got != want {
				t.Errorf("%q, width %d: got %q, want %q", input, width, got, want)
			}
			if dec.Flush() != "" {
				t.Errorf("%q: Flush must reset the decoder", input)
			}
		}
	}
}

func TestDecoderKeepsItsInputIntact(t *testing.T) {
	buf := make([]byte, 0, 16)
	buf = append(buf, "\xe4\xb8"...)
	var dec UTF8Decoder
	first := dec.Decode(buf)
	copy(buf[:2], "zz") // Readers reuse their buffer.
	if got := first + dec.Decode([]byte("\xad!")); got != "中!" {
		t.Errorf("got %q", got)
	}
}
