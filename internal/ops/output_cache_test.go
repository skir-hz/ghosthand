package ops

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/errs"
)

func pagedBuffer(limit int, text string) *PagedOutputBuffer {
	b := NewPagedOutputBuffer(limit)
	b.Append(text, true)
	return b
}

// newCacheDir returns a cache directory with private parents, which does not exist yet.
func newCacheDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "state", "outputs", "0123456789abcdef")
}

// clockedCache returns a cache whose time is *now, in seconds.
func clockedCache(dir string, now *float64) *OutputCache {
	c := NewOutputCache(dir)
	c.now = func() time.Time {
		seconds, fraction := math.Modf(*now)
		return time.Unix(int64(seconds), int64(fraction*1e9))
	}
	return c
}

func storeText(c *OutputCache, text string) string {
	return c.Store(pagedBuffer(100, text), pagedBuffer(100, ""))
}

// pageText returns the first page of stdout, or the error code.
func pageText(c *OutputCache, id string) string {
	page, err := c.Page(id, "stdout", 0, nil, 12_000, false)
	if err != nil {
		public, _ := errs.As(err)
		return public.ErrorCode
	}
	return page.Content
}

func cacheFiles(t *testing.T, dir string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func writeCacheFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGoldenOutputCachePages(t *testing.T) {
	var cases struct {
		Caches []struct {
			Name           string
			BufferLimit    int `json:"buffer_limit"`
			Stdout, Stderr segments
			Pages          []struct {
				Stream        string
				Offset, Limit int
				Length        *int
				OmittedOnly   bool `json:"omitted_only"`
				Result        map[string]any
				Error         map[string]any
			}
		} `json:"output_cache_page"`
	}
	loadGolden(t, "pagination.json", &cases)
	total := 0
	for _, tc := range cases.Caches {
		dir := newCacheDir(t)
		stored := NewOutputCache(dir)
		id := stored.Store(pagedBuffer(tc.BufferLimit, tc.Stdout.String()), pagedBuffer(tc.BufferLimit, tc.Stderr.String()))
		for i, request := range tc.Pages {
			total++
			for source, cache := range map[string]*OutputCache{"memory": stored, "disk": NewOutputCache(dir)} {
				label := fmt.Sprintf("%s, page %d from %s", tc.Name, i, source)
				page, err := cache.Page(id, request.Stream, request.Offset, request.Length, request.Limit, request.OmittedOnly)
				if request.Error != nil {
					if err == nil || !reflect.DeepEqual(fields(t, err), request.Error) {
						t.Errorf("%s: got %s, want %v", label, toJSON(err), request.Error)
					}
					continue
				}
				if err != nil {
					t.Errorf("%s: %v", label, err)
					continue
				}
				got, want := fields(t, page), fields(t, request.Result)
				var content goldenText
				if err := json.Unmarshal([]byte(toJSON(want["content"])), &content); err != nil {
					t.Fatal(err)
				}
				content.check(t, label, page.Content)
				delete(got, "content")
				delete(want, "content")
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s:\n got %v\nwant %v", label, got, want)
				}
			}
		}
	}
	if total < 36 {
		t.Fatalf("only %d golden pages", total)
	}
}

// TestCacheFileFormat pins the format that the Python version reads and writes.
func TestCacheFileFormat(t *testing.T) {
	dir, now := newCacheDir(t), 1_700_000_000.25
	c := clockedCache(dir, &now)
	id := c.Store(pagedBuffer(100, "<中>&\n"+strings.Repeat("x", 200)), pagedBuffer(100, "password=hunter2"))
	data, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"version":1,"created_at":1700000000.25,"seq":1,"streams":{` +
		`"stderr":{"content":"password=[REDACTED]","total":19,"omitted_range":null},` +
		`"stdout":{"content":"<中>&\n` + strings.Repeat("x", 200) + `","total":205,"omitted_range":[5,165]}}}` + "\n"
	if string(data) != want {
		t.Errorf("got  %s\nwant %s", data, want)
	}
	if files := cacheFiles(t, dir); len(files) != 1 {
		t.Errorf("files %q", files)
	}
	if runtime.GOOS != "windows" {
		for name, mode := range map[string]os.FileMode{dir: 0o700, filepath.Dir(dir): 0o700, filepath.Join(dir, id+".json"): 0o600} {
			if info, err := os.Stat(name); err != nil || info.Mode().Perm() != mode {
				t.Errorf("%s: %v, %v", name, info.Mode(), err)
			}
		}
	}

	const python = "0123456789abcdef0123456789abcdef"
	writeCacheFile(t, filepath.Join(dir, python+".json"), `{"version": 1, "created_at": 1700000000, "seq": 41, "streams": {`+
		`"stdout": {"content": "行\u2028\ud83d\ude00\\ud800", "total": 9, "omitted_range": [2, 9]}, `+
		`"stderr": {"content": "", "total": 0, "omitted_range": null}}}`)
	c = clockedCache(dir, &now)
	page, err := c.Page(python, "stdout", 0, nil, 12_000, true)
	if err != nil || page.Content != "😀\\ud800" || page.Offset != 2 || page.CachedChars != 9 {
		t.Errorf("%v, %s", err, toJSON(page))
	}
	id = storeText(c, "next")
	if data, _ := os.ReadFile(filepath.Join(dir, id+".json")); !strings.Contains(string(data), `"seq":42,`) {
		t.Errorf("the numbering must continue: %s", data)
	}
}

func TestCacheExpiry(t *testing.T) {
	dir, now := newCacheDir(t), 1_700_000_000.0
	c := clockedCache(dir, &now)
	inMemory, onDisk := storeText(c, "a"), storeText(c, "b")
	now += cacheTTLSeconds
	other := clockedCache(dir, &now)
	if pageText(c, inMemory) != "a" || pageText(other, onDisk) != "b" {
		t.Error("entries are valid until the end of their lifetime")
	}
	now++
	if got := pageText(c, inMemory); got != errs.OutputNotFound {
		t.Errorf("memory: %s", got)
	}
	if got := pageText(clockedCache(dir, &now), onDisk); got != errs.OutputNotFound {
		t.Errorf("disk: %s", got)
	}
	if files := cacheFiles(t, dir); len(files) != 0 || len(c.entries) != 1 {
		t.Errorf("left: files %q, %d entries", files, len(c.entries))
	}
	storeText(c, "c")
	if len(c.entries) != 1 {
		t.Errorf("%d entries after storing another one", len(c.entries))
	}
}

func TestCacheEvictsInOrder(t *testing.T) {
	dir, now := newCacheDir(t), 1_700_000_000.0 // The clock stands still, so only the numbers give the order.
	var ids []string
	for i := range 3 { // Each round is a new process.
		c := clockedCache(dir, &now)
		for j := range 5 {
			ids = append(ids, storeText(c, fmt.Sprint(i, j)))
		}
	}
	var want []string
	for _, id := range ids[len(ids)-maxCacheEntries:] {
		want = append(want, id+".json")
	}
	slices.Sort(want)
	if got := cacheFiles(t, dir); !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}

	c := clockedCache("", &now)
	ids = nil
	for i := range maxCacheEntries + 2 {
		ids = append(ids, storeText(c, fmt.Sprint(i)))
	}
	for i, id := range ids {
		if got := pageText(c, id); (got == fmt.Sprint(i)) != (i >= 2) {
			t.Errorf("entry %d: %s", i, got)
		}
	}
	// Entries of another process count as well, and what is deleted on disk is gone from memory too.
	first, second := clockedCache(dir, &now), clockedCache(dir, &now)
	now++
	old := storeText(first, "old")
	for range maxCacheEntries - 1 {
		now++
		storeText(second, "new")
	}
	if got := pageText(first, old); got != "old" {
		t.Errorf("evicted too early: %s", got)
	}
	last := storeText(first, "last")
	if got := pageText(first, old); got != errs.OutputNotFound || pageText(first, last) != "last" {
		t.Errorf("the oldest entry is still there: %s", got)
	}
}

func TestCachePrunesFiles(t *testing.T) {
	dir, now := newCacheDir(t), float64(time.Now().Unix())
	id := strings.Repeat("a", 32)
	for name, tc := range map[string]struct {
		age  time.Duration
		kept bool
	}{
		id + ".1.0123abcd.tmp":             {6 * time.Minute, false},
		id + ".2.0123abcd.tmp":             {4 * time.Minute, true},
		id + ".tmp":                        {24 * time.Hour, true}, // Not one of our names, like the next ones.
		"notes.json":                       {24 * time.Hour, true},
		strings.Repeat("A", 32) + ".json":  {24 * time.Hour, true},
		strings.Repeat("b", 32) + ".json":  {59 * time.Minute, true}, // Damaged, but maybe somebody wants to look.
		strings.Repeat("c", 32) + ".json":  {61 * time.Minute, false},
		strings.Repeat("d", 32) + ".jsonx": {24 * time.Hour, true},
	} {
		full := filepath.Join(dir, name)
		writeCacheFile(t, full, "{")
		at := time.Unix(int64(now), 0).Add(-tc.age)
		if err := os.Chtimes(full, at, at); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := os.Lstat(full); (err == nil) != tc.kept {
				t.Errorf("%s: %v, want kept %v", name, err, tc.kept)
			}
		}()
	}
	storeText(clockedCache(dir, &now), "x")
}

func TestCacheRejectsDamagedFiles(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	const stderr = `"stderr":{"content":"","total":0}`
	file := func(head, stdout string) string {
		return `{` + head + `,"streams":{"stdout":` + stdout + `,` + stderr + `}}`
	}
	const head, stdout = `"version":1,"created_at":1000,"seq":0`, `{"content":"中文","total":2,"omitted_range":[0,2]}`
	valid := file(head, stdout)
	padded := func(size int) string { return valid + strings.Repeat(" ", size-len(valid)) }
	for name, tc := range map[string]struct {
		content string
		ok      bool
	}{
		"valid":                  {valid, true},
		"no seq":                 {file(`"version":1,"created_at":1000.5`, stdout), true},
		"more fields":            {file(head+`,"x":[{}]`, stdout), true},
		"small clock skew":       {file(`"version":1,"created_at":1060`, stdout), true},
		"no omitted range":       {file(head, `{"content":"中文","total":2}`), true},
		"largest":                {padded(maxCacheFileBytes), true},
		"too large":              {padded(maxCacheFileBytes + 1), false},
		"empty":                  {"", false},
		"cut off":                {valid[:len(valid)-1], false},
		"more data":              {valid + "{}", false},
		"list":                   {"[" + valid + "]", false},
		"null":                   {"null", false},
		"version missing":        {file(`"created_at":1000`, stdout), false},
		"version 2":              {file(`"version":2,"created_at":1000`, stdout), false},
		"version float":          {file(`"version":1.0,"created_at":1000`, stdout), false},
		"version bool":           {file(`"version":true,"created_at":1000`, stdout), false},
		"version string":         {file(`"version":"1","created_at":1000`, stdout), false},
		"other case":             {file(`"Version":1,"created_at":1000`, stdout), false},
		"time missing":           {file(`"version":1`, stdout), false},
		"time string":            {file(`"version":1,"created_at":"1000"`, stdout), false},
		"time NaN":               {file(`"version":1,"created_at":NaN`, stdout), false},
		"time infinite":          {file(`"version":1,"created_at":1e999`, stdout), false},
		"time in the future":     {file(`"version":1,"created_at":1061`, stdout), false},
		"negative seq":           {file(`"version":1,"created_at":1000,"seq":-1`, stdout), false},
		"seq null":               {file(`"version":1,"created_at":1000,"seq":null`, stdout), false},
		"seq float":              {file(`"version":1,"created_at":1000,"seq":1.5`, stdout), false},
		"no streams":             {`{` + head + `}`, false},
		"streams list":           {`{` + head + `,"streams":[]}`, false},
		"stderr missing":         {`{` + head + `,"streams":{"stdout":` + stdout + `}}`, false},
		"stream null":            {file(head, `null`), false},
		"content missing":        {file(head, `{"total":2}`), false},
		"content number":         {file(head, `{"content":1,"total":2}`), false},
		"content not UTF-8":      {file(head, "{\"content\":\"\xff\",\"total\":2}"), false},
		"content lone surrogate": {file(head, `{"content":"\ud83dx","total":2}`), false},
		"content low surrogate":  {file(head, `{"content":"\\\ude00","total":2}`), false},
		"total missing":          {file(head, `{"content":"中文"}`), false},
		"total too small":        {file(head, `{"content":"中文","total":1}`), false},
		"total bool":             {file(head, `{"content":"","total":true}`), false},
		"range of one":           {file(head, `{"content":"中文","total":2,"omitted_range":[0]}`), false},
		"range object":           {file(head, `{"content":"中文","total":2,"omitted_range":{}}`), false},
		"range reversed":         {file(head, `{"content":"中文","total":2,"omitted_range":[2,1]}`), false},
		"range negative":         {file(head, `{"content":"中文","total":2,"omitted_range":[-1,1]}`), false},
		"range too long":         {file(head, `{"content":"中文","total":2,"omitted_range":[0,3]}`), false},
		"range float":            {file(head, `{"content":"中文","total":2,"omitted_range":[0,1.0]}`), false},
	} {
		dir, now := newCacheDir(t), 1000.0
		writeCacheFile(t, filepath.Join(dir, id+".json"), tc.content)
		want := errs.OutputNotFound
		if tc.ok {
			want = "中文"
		}
		if got := pageText(clockedCache(dir, &now), id); got != want {
			t.Errorf("%s: got %s, want %s", name, got, want)
		}
	}
}

func TestCacheRejectsInvalidIDs(t *testing.T) {
	dir := newCacheDir(t)
	c := NewOutputCache(dir)
	id := storeText(c, "x")
	for _, bad := range []string{"", "x", id[1:], id + "0", id + "\n", strings.ToUpper(id[:31]) + "A", "../" + id, id + ".json", strings.Repeat("g", 32)} {
		if got := pageText(c, bad); got != errs.OutputNotFound {
			t.Errorf("%q: %s", bad, got)
		}
	}
}

// linkDir creates a directory link that needs no privilege: a junction on Windows.
func linkDir(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		return
	}
	if output, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v, %s", err, output)
	}
}

func TestCacheDirectoryPath(t *testing.T) {
	dir := newCacheDir(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	want := os.FileMode(0o700)
	if runtime.GOOS == "windows" { // The attributes of a directory stay as they are.
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		want = 0o555
	}
	cache := NewOutputCache(dir + string(filepath.Separator))
	if cache.dir != dir {
		t.Errorf("the levels of %q would be wrong", cache.dir)
	}
	if got := pageText(NewOutputCache(dir), storeText(cache, "x")); got != "x" {
		t.Errorf("the file is not in the directory: %q", got)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != want {
		t.Errorf("mode %v, %v, want %v", info.Mode(), err, want)
	}
}

func TestCacheRefusesLinkedDirectories(t *testing.T) {
	for level := range 3 {
		dir := newCacheDir(t)
		id := storeText(NewOutputCache(dir), "secret")
		linked := cacheDirLevels(dir)[level]
		moved := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.Rename(linked, moved); err != nil {
			t.Fatal(err)
		}
		linkDir(t, moved, linked)
		if _, err := os.Stat(filepath.Join(dir, id+".json")); err != nil {
			t.Fatalf("level %d: the link does not work: %v", level, err)
		}
		c := NewOutputCache(dir)
		if got := pageText(c, id); got != errs.OutputNotFound {
			t.Errorf("level %d: read %q", level, got)
		}
		if other := storeText(c, "new"); pageText(c, other) != "new" {
			t.Errorf("level %d: the output must stay available in memory", level)
		}
		if files := cacheFiles(t, dir); !slices.Equal(files, []string{id + ".json"}) {
			t.Errorf("level %d: files %q", level, files)
		}
	}
}

func TestCacheRefusesSpecialFiles(t *testing.T) {
	dir, now := newCacheDir(t), 1_700_000_000.0
	id := storeText(clockedCache(dir, &now), "secret")
	name := filepath.Join(dir, id+".json")
	moved := filepath.Join(t.TempDir(), "target")
	if err := os.Rename(name, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(name, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := pageText(clockedCache(dir, &now), id); got != errs.OutputNotFound {
		t.Errorf("directory: %s", got)
	}
	storeText(clockedCache(dir, &now), "x") // Must neither fail nor delete it.
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, name); err != nil {
		t.Skipf("symlinks are not available: %v", err) // Windows without the privilege.
	}
	if got := pageText(clockedCache(dir, &now), id); got != errs.OutputNotFound {
		t.Errorf("symlink: %s", got)
	}
	now += 2 * cacheTTLSeconds
	c := clockedCache(dir, &now)
	storeText(c, "x")
	if err := c.writeEntry(id, &cachedOutput{}); err == nil {
		t.Error("the link was replaced")
	}
	if _, err := os.Lstat(name); err != nil {
		t.Errorf("the link was deleted: %v", err)
	}
	if data, err := os.ReadFile(moved); err != nil || !strings.Contains(string(data), "secret") {
		t.Errorf("the target of the link was changed: %v", err)
	}
}

func TestCacheSurvivesDiskFailure(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	writeCacheFile(t, state, "a file where the directory should be")
	c := NewOutputCache(filepath.Join(state, "outputs", "x"))
	if id := storeText(c, "text"); pageText(c, id) != "text" {
		t.Error("the output must stay available in memory")
	}
	if data, err := os.ReadFile(state); err != nil || !strings.HasPrefix(string(data), "a file") {
		t.Errorf("%q, %v", data, err)
	}
}

func TestLargestOutputFitsIntoCacheFile(t *testing.T) {
	dir := newCacheDir(t)
	limit := 550_000
	big := func(text string) *PagedOutputBuffer { return pagedBuffer(limit, strings.Repeat(text, 300_000)) }
	id := NewOutputCache(dir).Store(big("😀"), big("\u2028"))
	page, err := NewOutputCache(dir).Page(id, "stdout", 0, &limit, limit, false)
	if err != nil || utf8.RuneCountInString(page.Content) != MaxOutputCaptureChars || page.TotalChars != 300_000 || page.NextOffset != nil {
		t.Errorf("%v, %+v", err, page.NextOffset)
	}
}

func TestCacheIsSafeForConcurrentUse(t *testing.T) {
	dir := newCacheDir(t)
	caches := []*OutputCache{NewOutputCache(dir), NewOutputCache(dir)} // As in two processes.
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Go(func() {
			for i := range 6 {
				c, text := caches[worker%2], fmt.Sprint(worker, i)
				id := storeText(c, text)
				if got := pageText(c, id); got != text && got != errs.OutputNotFound { // Others may have evicted it.
					t.Errorf("got %q, want %q", got, text)
				}
			}
		})
	}
	wg.Wait()
	last := storeText(caches[0], "last")
	if files := cacheFiles(t, dir); len(files) != maxCacheEntries || pageText(NewOutputCache(dir), last) != "last" {
		t.Errorf("%d files: %q", len(files), files)
	}
}
