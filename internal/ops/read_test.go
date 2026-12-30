package ops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

func digestOf(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

// sameJSON ignores the order of the fields.
func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	return reflect.DeepEqual(fields(t, json.RawMessage(a)), fields(t, json.RawMessage(b)))
}

func TestScanLines(t *testing.T) {
	for name, tc := range map[string]struct {
		data              string
		start, end, limit int
		want              string // JSON without the digest.
	}{
		"range":           {"a\nb\nc\nd\n", 2, 3, 100, `"content":"b\nc\n","content_truncated":false,"start_line":2,"end_line":3,"total_lines":4,"eol":"lf"`},
		"empty":           {"", 1, 9, 100, `"content":"","content_truncated":false,"start_line":1,"end_line":null,"total_lines":0,"eol":"none"`},
		"after the end":   {"a\n", 5, 9, 100, `"content":"","content_truncated":false,"start_line":5,"end_line":null,"total_lines":1,"eol":"lf"`},
		"no line break":   {"a\r\nb", 1, 9, 100, `"content":"a\r\nb","content_truncated":false,"start_line":1,"end_line":2,"total_lines":2,"eol":"crlf"`},
		"carriage":        {"a\rb\r", 2, 2, 100, `"content":"b\r","content_truncated":false,"start_line":2,"end_line":2,"total_lines":2,"eol":"mixed"`},
		"mixed":           {"a\r\nb\n\r", 1, 2, 100, `"content":"a\r\nb\n","content_truncated":false,"start_line":1,"end_line":2,"total_lines":3,"eol":"mixed"`},
		"one BOM":         {"\ufeff\ufeffa\n\ufeffb", 1, 9, 100, `"content":"` + "\ufeffa\\n\ufeffb" + `","content_truncated":false,"start_line":1,"end_line":2,"total_lines":2,"eol":"lf"`},
		"characters":      {"中文🙂\nx", 1, 9, 3, `"content":"中文🙂","content_truncated":true,"start_line":1,"end_line":1,"total_lines":2,"eol":"lf"`},
		"exact limit":     {"ab\nc", 1, 1, 3, `"content":"ab\n","content_truncated":false,"start_line":1,"end_line":1,"total_lines":2,"eol":"lf"`},
		"limit at line":   {"ab\nc", 1, 2, 3, `"content":"ab\n","content_truncated":true,"start_line":1,"end_line":1,"total_lines":2,"eol":"lf"`},
		"half CRLF":       {"ab\r\nc", 1, 2, 3, `"content":"ab","content_truncated":true,"start_line":1,"end_line":1,"total_lines":2,"eol":"crlf"`},
		"other line ends": {"a\vb\fc\u2028d\u0085e\n", 1, 1, 100, `"content":"a\u000bb\u000cc\u2028d` + "\u0085" + `e\n","content_truncated":false,"start_line":1,"end_line":1,"total_lines":1,"eol":"lf"`},
	} {
		for chunk := 1; chunk <= len(tc.data)+1; chunk++ {
			got, err := scanLines(strings.NewReader(tc.data), tc.start, tc.end, tc.limit, chunk)
			var want = "{" + tc.want + `,"sha256":"` + digestOf(tc.data) + `"}`
			if err != nil || !sameJSON(t, toJSON(got), want) {
				t.Errorf("%s with chunks of %d: %v\n got %s\nwant %s", name, chunk, err, toJSON(got), want)
				break
			}
		}
	}
	for data, code := range map[string]string{
		"a\x00b": errs.BinaryFile, "\xff\x00": errs.BinaryFile, "a\xffb": errs.NonUTF8File, "a\xe4\xb8": errs.NonUTF8File,
		"\xed\xa0\x80": errs.NonUTF8File, "\xc0\x80": errs.NonUTF8File, "\xf4\x90\x80\x80": errs.NonUTF8File,
	} {
		for chunk := 2; chunk < 6; chunk++ {
			if _, err := scanLines(strings.NewReader(data), 1, 1, 100, chunk); !errs.IsCode(err, code) {
				t.Errorf("%q: got %v, want %s", data, err, code)
			}
		}
	}
	if _, err := scanLines(iotest.ErrReader(io.ErrClosedPipe), 1, 1, 100, 10); err != io.ErrClosedPipe {
		t.Errorf("got %v", err)
	}
	// The size is checked again while reading, in case the file grows.
	if _, err := scanLines(strings.NewReader(strings.Repeat("a", maxFileBytes+1)), 1, 1, 100, 1<<20); !errs.IsCode(err, errs.FileTooLarge) {
		t.Errorf("got %v", err)
	}
	if got, err := scanLines(strings.NewReader(strings.Repeat("a", maxFileBytes)), 1, 1, 100, 1<<20); err != nil || got.TotalLines != 1 {
		t.Errorf("got %v", err)
	}
}

func TestReadLines(t *testing.T) {
	r := newRemote(t, nil)
	lines := make([]string, 500)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d\n", i+1)
	}
	data := strings.Join(lines, "")
	r.FS.File("/srv/app/a.txt", data)
	got, err := r.Read(t.Context(), ReadRequest{Path: "a.txt", StartLine: 1})
	if err != nil {
		t.Fatal(err)
	}
	wantKeys(t, got, "content", "content_truncated", "start_line", "end_line", "total_lines", "eol", "sha256", "max_chars")
	if got.Content != strings.Join(lines[:200], "") || got.TotalLines != 500 || *got.EndLine != 200 ||
		*got.SHA256 != digestOf(data) {
		t.Errorf("got %s", toJSON(got))
	}
	got, err = r.Read(t.Context(), ReadRequest{Path: "a.txt", StartLine: 3, EndLine: intp(400), MaxChars: intp(100)})
	if err != nil || len(got.Content) != 100 || !got.ContentTruncated || got.MaxChars != 100 {
		t.Errorf("limited: %v, %s", err, toJSON(got))
	}
	got, err = r.Read(t.Context(), ReadRequest{Path: "a.txt", StartLine: 1, MaxChars: intp(1_000_000)})
	if err != nil || got.MaxChars != config.MaxOutputOverrideChars || *got.MaxCharsClampedFrom != 1_000_000 || got.MaxCharsCap != 0 {
		t.Errorf("clamped: %v, %+v", err, got.CharLimits)
	}

	big := int64(maxFileBytes + 1)
	r.FS.Add("/srv/app/big", sshtest.Node{Mode: 0o644, Size: &big})
	r.FS.File("/srv/app/binary", "a\x00")
	r.FS.File("/srv/app/latin", "\xe9t\xe9")
	r.FS.Dir("/srv/app/dir")
	r.FS.Add("/srv/app/pipe", sshtest.Node{Mode: os.ModeNamedPipe | 0o644})
	r.FS.Add("/srv/app/secret", sshtest.Node{})
	for path, code := range map[string]string{
		"big": errs.FileTooLarge, "binary": errs.BinaryFile, "latin": errs.NonUTF8File, "dir": errs.IsADirectory,
		"pipe": errs.PathNotFound, "secret": errs.PermissionDenied, "gone": errs.PathNotFound,
	} {
		_, err := r.Read(t.Context(), ReadRequest{Path: path, StartLine: 1})
		wantError(t, path, err, code, "/srv/app/"+path)
	}
	if opened := r.FS.Opened(); slices.Contains(opened, "/srv/app/big") || slices.Contains(opened, "/srv/app/pipe") {
		t.Errorf("opened %q", opened)
	}
}

func TestRaisedCharLimit(t *testing.T) {
	const configured = config.MaxOutputOverrideChars + 1000
	r := newRemote(t, func(s *config.Settings) { s.OutputLimit = configured })
	r.FS.File("/srv/app/a.txt", strings.Repeat("a", configured+1))
	got, err := r.Read(t.Context(), ReadRequest{Path: "a.txt", StartLine: 1})
	if err != nil || len(got.Content) != configured || got.MaxCharsCap != configured || got.MaxCharsClampedFrom != nil {
		t.Errorf("%v, %+v", err, got.CharLimits)
	}
}

func TestTail(t *testing.T) {
	const all = 1000
	for name, tc := range map[string]struct {
		data    string
		lines   int // Lines, or bytes if negative.
		limit   int
		content string
		offset  int64
		count   int
		eol     string
		cut     bool
	}{
		"two lines":          {"line1\nline2\nline3\n", 2, all, "line2\nline3\n", 6, 2, "lf", false},
		"more than there is": {"line1\nline2\n", 9, all, "line1\nline2\n", 0, 2, "lf", false},
		"exactly all":        {"line1\nline2\n", 2, all, "line1\nline2\n", 0, 2, "lf", false},
		"no final break":     {"alpha\nbeta\ngamma", 1, all, "gamma", 11, 1, "none", false},
		"two without final":  {"alpha\nbeta\ngamma", 2, all, "beta\ngamma", 6, 2, "lf", false},
		"empty":              {"", 5, all, "", 0, 0, "none", false},
		"empty bytes":        {"", -5, all, "", 0, 0, "none", false},
		"empty line":         {"\n\n", 1, all, "\n", 1, 1, "lf", false},
		"empty lines":        {"\n\n", 2, all, "\n\n", 0, 2, "lf", false},
		"CRLF":               {"aa\r\nbb\r\n", 1, all, "bb\r\n", 4, 1, "crlf", false},
		"all CRLF":           {"aa\r\nbb\r\n", 2, all, "aa\r\nbb\r\n", 0, 2, "crlf", false},
		"CR":                 {"a\rb\r", 1, all, "b\r", 2, 1, "mixed", false},
		"CR before CRLF":     {"a\r\r\nb\n\r", 3, all, "\r\nb\n\r", 2, 3, "mixed", false},
		"mixed":              {"a\r\nb\nc\r\n", 3, all, "a\r\nb\nc\r\n", 0, 3, "mixed", false},
		"BOM":                {"\ufeffone\r\ntwo\r\n", 9, all, "one\r\ntwo\r\n", 0, 2, "crlf", false},
		"BOM within":         {"head\n\ufeffmid\n", 1, all, "\ufeffmid\n", 5, 1, "lf", false},
		"within character":   {"a中文🙂\n", -10, all, "文🙂\n", 4, 1, "lf", false},
		"within emoji":       {"a中文🙂\n", -4, all, "\n", 11, 1, "lf", false},
		"all bytes":          {"a中\n", -99, all, "a中\n", 0, 1, "lf", false},
		"invalid":            {"ok\n\xff\xfeend\n", 1, all, "\ufffd\ufffdend\n", 3, 1, "lf", false},
		"limit at a line":    {"line1\nline2\nline3\n", 9, 12, "line2\nline3\n", 6, 2, "lf", true},
		"limit in a line":    {"line1\nline2\nline3\n", 9, 10, "line3\n", 12, 1, "lf", true},
		"limit, one line":    {"0123456789\n", -11, 5, "6789\n", 6, 1, "lf", true},
		"limit in CRLF":      {"line1\r\nline2\r\n", 9, 8, "line2\r\n", 7, 1, "crlf", true},
		"limit before CRLF":  {"line1\r\nline2\r\n", 9, 10, "line2\r\n", 7, 1, "crlf", true},
		"limit with CR":      {"line1\rline2\r", 9, 8, "line2\r", 6, 1, "mixed", true},
		"limit after CR":     {"line1\rline2\r", 9, 6, "line2\r", 6, 1, "mixed", true},
		"limit, invalid":     {"\xff\n\xffaaaaaaaaa", 2, 10, "\ufffdaaaaaaaaa", 2, 1, "none", true},
		"limit, BOM":         {"\ufeff\xff\n\xffaaaaaaaaa", 2, 10, "\ufffdaaaaaaaaa", 5, 1, "none", true},
		"limit, incomplete":  {"\xf0\x9f\x99\xe4\xb8\n\xffaaaaaaaaa", 2, 10, "\ufffdaaaaaaaaa", 6, 1, "none", true},
		"limit, surrogate":   {"\xed\xa0\x80aa", -5, 4, "\ufffd\ufffdaa", 1, 1, "none", true},
	} {
		lines, size := &tc.lines, (*int)(nil)
		if tc.lines < 0 {
			lines, size = nil, intp(-tc.lines)
		}
		for chunk := int64(1); chunk <= int64(len(tc.data))+1; chunk++ {
			tail := &tailReader{strings.NewReader(tc.data), int64(len(tc.data)), chunk}
			got, err := tail.read(lines, size, tc.limit)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				break
			}
			want := tailContent{Text{tc.content, tc.cut, tc.eol, nil}, TailRange{"tail", int64(len(tc.data)), tc.offset, int64(len(tc.data)) - tc.offset, tc.count, lines, size}}
			if toJSON(got) != toJSON(want) {
				t.Errorf("%s with chunks of %d:\n got %s\nwant %s", name, chunk, toJSON(got), toJSON(want))
				break
			}
		}
	}
}

func TestTailScanLimit(t *testing.T) {
	// The limit falls into the character, whose remaining bytes are dropped.
	data := strings.Repeat("x", 1000) + "中" + strings.Repeat("y", maxTailScan-3) + "\n"
	got, err := (&tailReader{strings.NewReader(data), int64(len(data)), fileChunkSize}).read(intp(1), nil, maxTailScan)
	if err != nil || !got.ContentTruncated || got.ByteOffset != 1003 || got.Content != data[1003:] || got.LinesReturned != 1 {
		t.Errorf("%v, offset %d, %d bytes", err, got.ByteOffset, len(got.Content))
	}
}

func TestReadTail(t *testing.T) {
	r := newRemote(t, nil)
	// Too large to read as a whole. Only the end may be read.
	data := bytes.Repeat([]byte("x"), 40<<20)
	copy(data[len(data)-15:], "\nlast-2\nlast-1\n")
	r.FS.Add("/srv/app/huge", sshtest.Node{Mode: 0o644, Data: data})
	var lowest atomic.Int64
	lowest.Store(int64(len(data)))
	r.FS.OnRead = func(_ string, offset int64) error {
		for old := lowest.Load(); offset < old && !lowest.CompareAndSwap(old, offset); old = lowest.Load() {
		}
		return nil
	}
	got, err := r.Read(t.Context(), ReadRequest{Path: "huge", StartLine: 1, TailLines: intp(2)})
	if err != nil {
		t.Fatal(err)
	}
	wantKeys(t, got, "mode", "content", "content_truncated", "file_size", "byte_offset", "bytes_read", "lines_returned", "eol", "sha256", "tail_lines", "max_chars")
	if got.Content != "last-2\nlast-1\n" || got.ByteOffset != 40<<20-14 || lowest.Load() < 40<<20-fileChunkSize {
		t.Errorf("got %s, read from %d", toJSON(got), lowest.Load())
	}
	got, err = r.Read(t.Context(), ReadRequest{Path: "huge", StartLine: 1, TailBytes: intp(7), MaxChars: intp(100)})
	if err != nil {
		t.Fatal(err)
	}
	wantKeys(t, got, "mode", "content", "content_truncated", "file_size", "byte_offset", "bytes_read", "lines_returned", "eol", "sha256", "tail_bytes", "max_chars")
	if got.Content != "last-1\n" || got.MaxChars != 100 {
		t.Errorf("got %s", toJSON(got))
	}
	r.FS.OnRead = nil

	r.FS.File("/srv/app/binary", "a\x00\nb\n")
	r.FS.Dir("/srv/app/dir")
	r.FS.Add("/srv/app/pipe", sshtest.Node{Mode: os.ModeNamedPipe | 0o644})
	for path, code := range map[string]string{
		"binary": errs.BinaryFile, "dir": errs.IsADirectory, "pipe": errs.PathNotFound, "gone": errs.PathNotFound,
	} {
		_, err := r.Read(t.Context(), ReadRequest{Path: path, StartLine: 1, TailLines: intp(2)})
		wantError(t, path, err, code, "/srv/app/"+path)
	}
}

func TestReadTailOfShrinkingFile(t *testing.T) {
	r := newRemote(t, nil)
	old := int64(300)
	for name, req := range map[string]ReadRequest{
		"lines": {Path: "log", StartLine: 1, TailLines: intp(2)}, "bytes": {Path: "log", StartLine: 1, TailBytes: intp(10)},
	} {
		// The reported size is outdated until the first read.
		r.FS.Add("/srv/app/log", sshtest.Node{Mode: 0o644, Data: []byte("new1\nn2\n"), Size: &old})
		r.FS.OnRead = func(string, int64) error { r.FS.File("/srv/app/log", "new1\nn2\n"); return nil }
		got, err := r.Read(t.Context(), req)
		if err != nil || got.FileSize != 8 || got.ByteOffset != 0 || got.Content != "new1\nn2\n" {
			t.Errorf("%s: %v, %s", name, err, toJSON(got))
		}
		r.FS.OnRead = nil
		r.FS.Add("/srv/app/log", sshtest.Node{Mode: 0o644, Data: []byte("tiny\n"), Size: &old})
		_, err = r.Read(t.Context(), req)
		wantError(t, name, err, errs.IOError, "/srv/app/log")
	}
}

func TestReadFiles(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.File("/srv/app/a.txt", "a1\na2\na3\n")
	r.FS.File("/srv/app/b.txt", "b1\r\nb2")
	r.FS.File("/srv/app/binary", "\x00")
	r.FS.File("/etc/secret", "x")
	r.FS.Symlink("/srv/app/escape", "/etc/secret")
	got, err := r.ReadFiles(t.Context(), []FileRange{
		{Path: "./a.txt", StartLine: intp(2), EndLine: intp(2)}, {Path: "gone"}, {Path: "binary"}, {Path: "escape"}, {Path: "b.txt"}, {Path: "a.txt"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantKeys(t, got, "files", "total_files", "succeeded", "failed", "total_chars", "max_chars", "truncated")
	want := []string{
		`{"ok":true,"path":"/srv/app/a.txt","requested_path":"./a.txt","content":"a2\n","content_truncated":false,"start_line":2,"end_line":2,"total_lines":3,"eol":"lf","sha256":"` + digestOf("a1\na2\na3\n") + `"}`,
		`{"ok":false,"path":"/srv/app/gone","requested_path":"gone","error_code":"PATH_NOT_FOUND","message":"File or directory does not exist"}`,
		`{"ok":false,"path":"/srv/app/binary","requested_path":"binary","error_code":"BINARY_FILE","message":"File appears to be binary (contains NUL byte)"}`,
		`{"ok":false,"path":"/srv/app/escape","requested_path":"escape","error_code":"PATH_OUTSIDE_ROOT","message":"Path resolves outside REMOTE_PROJECT_ROOT"}`,
	}
	for i := range want {
		if line := toJSON(got.Files[i]); !sameJSON(t, line, want[i]) {
			t.Errorf("file %d:\n got %s\nwant %s", i, line, want[i])
		}
	}
	if got.TotalFiles != 6 || got.Succeeded != 3 || got.Failed != 3 || got.TotalChars != 3+6+9 || got.Truncated || got.Path != "/srv/app/a.txt" {
		t.Errorf("got %s", toJSON(got))
	}
	if got, err = r.ReadFiles(t.Context(), []FileRange{{Path: "gone"}}, nil); err != nil || got.Failed != 1 || got.Path != "/srv/app/gone" {
		t.Errorf("only failures: %v, %s", err, toJSON(got))
	}
	clamped, err := r.ReadFiles(t.Context(), []FileRange{{Path: "a.txt"}}, intp(300_000))
	if err != nil || clamped.MaxChars != config.MaxOutputOverrideChars || clamped.MaxCharsClampedFrom == nil || *clamped.MaxCharsClampedFrom != 300_000 {
		t.Errorf("clamped: %v, %s", err, toJSON(clamped))
	}
}

type failingFS struct {
	backend.FileSystem
	err error
}

func (f failingFS) Realpath(context.Context, string) (string, error) { return "", f.err }

type failingSession struct {
	backend.Session
	fs backend.FileSystem
}

func (s failingSession) FS() backend.FileSystem { return s.fs }
func (s failingSession) Root() string           { return "/srv/app" }

func TestReadFilesTransportAbort(t *testing.T) {
	p := NewProject(&config.Settings{Host: "127.0.0.1", User: "dev", Port: 22, Root: "/srv/app", OutputLimit: 12_000}, nil, false, "")
	specs := []fileSpec{{"a.txt", "a.txt", 1, 200}, {"b.txt", "b.txt", 1, 200}}
	for _, want := range []error{backend.ErrChannelOpen, backend.ErrTimeout, context.DeadlineExceeded} {
		items, err := p.readBatch(t.Context(), failingSession{fs: failingFS{err: want}}, specs, 1000)
		if items != nil || !errors.Is(err, want) {
			t.Errorf("batch on %v: got %v, %v; want it to abort", want, items, err)
		}
	}
}

func TestReadFilesBudget(t *testing.T) {
	r := newRemote(t, nil)
	files := map[string]string{
		"40": strings.Repeat("a", 39) + "\n", "80": strings.Repeat("中", 39) + "\n" + strings.Repeat("c", 39) + "\n",
		"long": strings.Repeat("d", 300), "empty": "", "1": "x", "crlf": strings.Repeat("e", 99) + "\r\nf\r\n",
	}
	for name, content := range files {
		r.FS.File("/srv/app/"+name, content)
	}
	for name, tc := range map[string]struct {
		paths string
		want  string // Per file: characters, "+" if complete, and the last line.
		total int
	}{
		"complete lines":  {"40 80 1 empty", "40+1 40-1 0-0 0+0", 80},
		"no partial line": {"40 long 40 gone 1", "40+1 0-0 0-0 ! 0-0", 40},
		"first file":      {"empty long 1", "0+0 100-1 0-0", 100},
		"exact":           {"40 40 1", "40+1 40+1 1+1", 81},
		"half CRLF":       {"crlf 1", "99-1 0-0", 99},
	} {
		var ranges []FileRange
		for path := range strings.FieldsSeq(tc.paths) {
			ranges = append(ranges, FileRange{Path: path})
		}
		got, err := r.ReadFiles(t.Context(), ranges, intp(100))
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, item := range got.Files {
			file, ok := item.(*fileSuccess)
			if !ok {
				lines = append(lines, "!")
				continue
			}
			end, sign := 0, "+"
			if file.EndLine != nil {
				end = *file.EndLine
			}
			if file.ContentTruncated {
				sign = "-"
			}
			if file.BudgetExhausted != file.ContentTruncated || *file.SHA256 != digestOf(files[file.RequestedPath]) {
				t.Errorf("%s: wrong metadata %s", name, toJSON(file))
			}
			lines = append(lines, fmt.Sprint(len([]rune(file.Content)), sign, end))
		}
		if text := strings.ReplaceAll(strings.Join(lines, " "), " + ", "+"); strings.ReplaceAll(text, " - ", "-") != tc.want ||
			got.TotalChars != tc.total || got.Truncated != strings.Contains(tc.want, "-") {
			t.Errorf("%s: got %q, %s", name, lines, toJSON(got))
		}
	}
}

func TestAlignBatchSlice(t *testing.T) {
	for _, tc := range []struct {
		content string
		budget  int
		first   bool
		want    string
	}{
		{"a\nb\n", 4, false, "a\nb\n"}, {"a\nb\n", 3, false, "a\n"}, {"a\nb\n", 0, true, ""}, {"abc", 2, true, "ab"}, {"abc", 2, false, ""},
		{"a\r\nb\r\n", 5, false, "a\r\n"}, {"a\r\n", 2, true, "a"}, {"a\r\n", 2, false, ""}, {"\r\n", 1, true, "\r"},
		{"a\rb", 2, false, "a\r"}, {"中\n文\n", 3, true, "中\n"},
	} {
		if got := alignBatchSlice(tc.content, tc.budget, tc.first); got != tc.want {
			t.Errorf("alignBatchSlice(%q, %d, %v) = %q, want %q", tc.content, tc.budget, tc.first, got, tc.want)
		}
	}
}

func TestReadFilesConcurrency(t *testing.T) {
	r := newRemote(t, nil)
	var ranges []FileRange
	for i := range MaxReadFiles {
		name := fmt.Sprintf("%d.txt", i)
		r.FS.File("/srv/app/"+name, name)
		ranges = append(ranges, FileRange{Path: name})
	}
	var running, highest atomic.Int32
	r.FS.OnRealpath = func(name string) error { // Called once per file.
		if strings.HasSuffix(name, ".txt") {
			now := running.Add(1)
			defer running.Add(-1)
			for old := highest.Load(); now > old && !highest.CompareAndSwap(old, now); old = highest.Load() {
			}
			time.Sleep(5 * time.Millisecond)
		}
		return nil
	}
	got, err := r.ReadFiles(t.Context(), ranges, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, item := range got.Files {
		if file, ok := item.(*fileSuccess); !ok || file.Content != ranges[i].Path {
			t.Errorf("file %d: %s", i, toJSON(item))
		}
	}
	if highest.Load() > readFilesSlots {
		t.Errorf("%d files at the same time", highest.Load())
	}
}
