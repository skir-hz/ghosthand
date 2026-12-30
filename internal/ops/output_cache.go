package ops

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const (
	// OutputPageChars is the default page size of cached output and job logs.
	OutputPageChars = 8000

	maxCacheEntries   = 8
	cacheTTLSeconds   = 3600.0
	staleTmpSeconds   = 300.0
	maxCacheFileBytes = 4 * 1024 * 1024
	// futureClockSkewSeconds is how far in the future an entry may have been created.
	futureClockSkewSeconds = 60.0
	cacheFileVersion       = 1
	cacheReplaceRetries    = 4
)

var (
	hexIDRE    = regexp.MustCompile(`^[0-9a-f]{32}$`) // Output and job IDs.
	cacheTmpRE = regexp.MustCompile(`^[0-9a-f]{32}\.[0-9]+\.[0-9a-f]{8}\.tmp$`)
)

// OutputCache keeps the captured output of the latest truncated commands, in memory and as files that
// outlive the daemon. The files are compatible with the Python version. It is safe for concurrent use.
type OutputCache struct {
	dir string           // Empty means memory only.
	now func() time.Time // Replaced in tests.

	mu        sync.Mutex
	entries   map[string]*cachedOutput
	nextSeq   int
	seqLoaded bool // nextSeq is above the numbers of all files.
}

// cachedOutput is the output of one command. It is never changed.
type cachedOutput struct {
	createdAt float64 // Seconds since the Unix epoch.
	seq       int     // Orders entries that were created at the same time.
	streams   map[string]cachedStream
}

type cachedStream struct {
	content string
	total   int     // Characters before capturing, so at least those in content.
	omitted *[2]int // Range that was not displayed; nil if everything was.
}

// NewOutputCache returns a cache that stores its files in dir, or only in memory if dir is empty. It does
// not access dir yet. The parent and grandparent of dir must belong to ghosthand as well.
func NewOutputCache(dir string) *OutputCache {
	if dir != "" {
		dir = filepath.Clean(dir) // cacheDirLevels does not expect a separator at the end.
	}
	return &OutputCache{dir: dir, now: time.Now, entries: map[string]*cachedOutput{}, nextSeq: 1}
}

// OutputPage is a part of a cached stream. All positions count characters.
type OutputPage struct {
	Stream            string `json:"stream"`
	Offset            int    `json:"offset"`
	Content           string `json:"content"`
	NextOffset        *int   `json:"next_offset"` // nil at the end.
	CachedChars       int    `json:"cached_chars"`
	TotalChars        int    `json:"total_chars"`
	PageLimit         int    `json:"page_limit"`
	LengthClampedFrom *int   `json:"length_clamped_from,omitempty"`
	OmittedStart      *int   `json:"omitted_start,omitempty"`
	OmittedEnd        *int   `json:"omitted_end,omitempty"`
	OmittedOnly       bool   `json:"omitted_only,omitempty"`
}

func errOutputNotFound() error {
	return errs.New(errs.OutputNotFound, "Output ID is unknown or no longer cached")
}

func unixSeconds(t time.Time) float64 { return float64(t.Unix()) + float64(t.Nanosecond())/1e9 }

func isExpired(createdAt, now float64) bool { return now-createdAt > cacheTTLSeconds }

// Store keeps the captured output of a command, whose buffers must be final, and returns its ID. Problems
// with the files are ignored: the output is still available in memory then.
func (c *OutputCache) Store(stdout, stderr *PagedOutputBuffer) (id string) {
	entry := &cachedOutput{streams: map[string]cachedStream{"stdout": snapshot(stdout), "stderr": snapshot(stderr)}}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := unixSeconds(c.now())
	for id, old := range c.entries {
		if isExpired(old.createdAt, now) {
			delete(c.entries, id)
		}
	}
	if !c.seqLoaded {
		c.seqLoaded = true
		c.loadNextSeq(now)
	}
	c.makeRoom()
	id = randomHex(16)
	entry.createdAt, entry.seq = now, c.nextSeq
	c.nextSeq++
	c.entries[id] = entry
	if c.dir != "" && ensureCacheDir(c.dir) && c.writeEntry(id, entry) == nil {
		c.pruneFiles(now)
	}
	return id
}

func snapshot(b *PagedOutputBuffer) cachedStream {
	out := cachedStream{content: b.Capture(), total: b.Total()}
	if start, end, ok := b.OmittedRange(); ok {
		out.omitted = &[2]int{start, end}
	}
	return out
}

// makeRoom removes the oldest entries from memory until one more fits.
func (c *OutputCache) makeRoom() {
	for len(c.entries) >= maxCacheEntries {
		oldest := ""
		for id, entry := range c.entries {
			if oldest == "" || compareAge(entry, id, c.entries[oldest], oldest) < 0 {
				oldest = id
			}
		}
		delete(c.entries, oldest)
	}
}

func compareAge(a *cachedOutput, idA string, b *cachedOutput, idB string) int {
	return cmp.Or(cmp.Compare(a.createdAt, b.createdAt), cmp.Compare(a.seq, b.seq), cmp.Compare(idA, idB))
}

// Page returns a part of the stream "stdout" or "stderr". length is the page size, or nil for a default
// that depends on limit, the configured output limit. If possible, a page ends after a line break. With
// omittedOnly, only the range that was not displayed is returned.
func (c *OutputCache) Page(outputID, stream string, offset int, length *int, limit int, omittedOnly bool) (*OutputPage, error) {
	if offset < 0 {
		return nil, invalidArgument("Expected offset >= 0 and length >= 1", "offset")
	}
	if stream != "stdout" && stream != "stderr" {
		return nil, invalidArgument("stream must be stdout or stderr", "stream")
	}
	pageChars, clampedFrom, err := resolvePageLimit(limit, length)
	if err != nil {
		return nil, err
	}
	entry := c.find(outputID)
	if entry == nil {
		return nil, errOutputNotFound()
	}
	cached := entry.streams[stream]
	content := []rune(cached.content)
	page := &OutputPage{
		Stream: stream, Offset: offset, CachedChars: len(content), TotalChars: cached.total,
		PageLimit: pageChars, LengthClampedFrom: clampedFrom, OmittedOnly: omittedOnly,
	}
	stop := len(content)
	if cached.omitted != nil {
		page.OmittedStart, page.OmittedEnd = &cached.omitted[0], &cached.omitted[1]
	}
	if omittedOnly {
		if cached.omitted == nil {
			return page, nil
		}
		page.Offset = max(offset, *page.OmittedStart)
		stop = min(stop, *page.OmittedEnd)
	}
	if page.Offset >= stop {
		return page, nil
	}
	end := page.Offset + min(pageChars, stop-page.Offset)
	if end < stop {
		for i := end - 1; i >= page.Offset; i-- {
			if content[i] == '\n' {
				end = i + 1
				break
			}
		}
		page.NextOffset = &end
	}
	page.Content = string(content[page.Offset:end])
	return page, nil
}

// resolvePageLimit returns the page size for cached output and job logs.
func resolvePageLimit(limit int, length *int) (pageChars int, clampedFrom *int, err error) {
	if length == nil {
		return min(OutputPageChars, limit), nil, nil
	}
	return config.ResolveOutputLimit(limit, length, 1, "length")
}

// find returns an entry from memory or its file, or nil if there is none or it has expired.
func (c *OutputCache) find(id string) *cachedOutput {
	if !hexIDRE.MatchString(id) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := unixSeconds(c.now())
	entry := c.entries[id]
	inMemory := entry != nil
	if !inMemory && c.dir != "" && isCacheDir(c.dir) {
		entry = readCacheFile(c.file(id), now)
	}
	switch {
	case entry == nil:
		return nil
	case isExpired(entry.createdAt, now):
		delete(c.entries, id)
		if c.dir != "" && isCacheDir(c.dir) {
			removeCacheFile(c.file(id))
		}
		return nil
	case !inMemory:
		c.makeRoom()
		c.entries[id] = entry
	}
	return entry
}

func (c *OutputCache) file(id string) string { return filepath.Join(c.dir, id+".json") }

// loadNextSeq continues the numbering of the files that are left from an earlier process.
func (c *OutputCache) loadNextSeq(now float64) {
	if c.dir == "" || !isCacheDir(c.dir) {
		return
	}
	files, _ := os.ReadDir(c.dir) // Whatever could be read is good enough.
	for _, file := range files {
		if id, ok := strings.CutSuffix(file.Name(), ".json"); ok && hexIDRE.MatchString(id) {
			if entry := readCacheFile(c.file(id), now); entry != nil {
				c.nextSeq = max(c.nextSeq, entry.seq+1)
			}
		}
	}
}

// pruneFiles deletes files that expired or were abandoned, and the oldest ones if there are too many. What
// it deletes is also removed from memory.
func (c *OutputCache) pruneFiles(now float64) {
	type candidate struct {
		id    string
		entry *cachedOutput
	}
	var valid []candidate
	files, _ := os.ReadDir(c.dir) // The rest is left for the next time.
	for _, file := range files {
		name := filepath.Join(c.dir, file.Name())
		info, err := os.Lstat(name)
		if err != nil || !isCacheFile(info) {
			continue
		}
		age := now - unixSeconds(info.ModTime())
		if cacheTmpRE.MatchString(file.Name()) {
			if age > staleTmpSeconds {
				_ = os.Remove(name)
			}
			continue
		}
		id, ok := strings.CutSuffix(file.Name(), ".json")
		if !ok || !hexIDRE.MatchString(id) {
			continue
		}
		entry := readCacheFile(name, now)
		if entry != nil {
			age = now - entry.createdAt
		}
		switch {
		case age > cacheTTLSeconds:
			_ = os.Remove(name)
			delete(c.entries, id)
		case entry != nil:
			valid = append(valid, candidate{id, entry})
		}
	}
	slices.SortFunc(valid, func(a, b candidate) int { return compareAge(a.entry, a.id, b.entry, b.id) })
	for _, old := range valid[:max(0, len(valid)-maxCacheEntries)] {
		_ = os.Remove(c.file(old.id))
		delete(c.entries, old.id)
	}
}

// cacheFile is the format of the files. Python writes and reads the same.
type cacheFile struct {
	Version   int                        `json:"version"`
	CreatedAt float64                    `json:"created_at"`
	Seq       int                        `json:"seq"`
	Streams   map[string]cacheFileStream `json:"streams"`
}

type cacheFileStream struct {
	Content      string  `json:"content"`
	Total        int     `json:"total"`
	OmittedRange *[2]int `json:"omitted_range"`
}

// writeEntry creates the file of an entry atomically. The cache directory must have been checked.
func (c *OutputCache) writeEntry(id string, entry *cachedOutput) error {
	target := c.file(id)
	if info, err := os.Lstat(target); err == nil && !isCacheFile(info) || err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fs.ErrInvalid
	}
	data := cacheFile{Version: cacheFileVersion, CreatedAt: entry.createdAt, Seq: entry.seq, Streams: map[string]cacheFileStream{}}
	for name, stream := range entry.streams {
		data.Streams[name] = cacheFileStream{stream.content, stream.total, stream.omitted}
	}
	temp := filepath.Join(c.dir, fmt.Sprintf("%s.%d.%s.tmp", id, os.Getpid(), randomHex(4)))
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|openNoFollow, 0o600)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	err = errors.Join(encoder.Encode(data), file.Close())
	if err == nil {
		err = renameLocal(context.Background(), temp, target, cacheReplaceRetries)
	}
	if err != nil {
		_ = os.Remove(temp)
	}
	return err
}

// Links and foreign files are never followed, read, or deleted: they could make the cache expose or destroy
// something else. On Windows, a junction or another reparse point is neither a plain directory nor a
// regular file for package os.

func isPlainDir(info fs.FileInfo) bool { return info.Mode().Type() == fs.ModeDir }

func isCacheFile(info fs.FileInfo) bool { return info.Mode().IsRegular() && ownedByUser(info) }

// cacheDirLevels lists the state directory, the directory for all output, and dir itself.
func cacheDirLevels(dir string) [3]string {
	return [3]string{filepath.Dir(filepath.Dir(dir)), filepath.Dir(dir), dir}
}

// isCacheDir reports whether the cache directory exists and is safe to use.
func isCacheDir(dir string) bool {
	for _, level := range cacheDirLevels(dir) {
		info, err := os.Lstat(level)
		if err != nil || !isPlainDir(info) || level == dir && !ownedByUser(info) {
			return false
		}
	}
	return true
}

// ensureCacheDir creates the cache directory if necessary and reports whether it is safe to use.
func ensureCacheDir(dir string) bool {
	levels := cacheDirLevels(dir)
	for _, level := range levels { // Nothing may be created before all of them have been checked.
		info, err := os.Lstat(level)
		if err == nil && !isPlainDir(info) || err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	for _, level := range levels {
		info, err := os.Lstat(level)
		missing := errors.Is(err, fs.ErrNotExist)
		if missing {
			if err := os.MkdirAll(level, 0o700); err != nil {
				return false
			}
			info, err = os.Lstat(level)
		}
		if err != nil || !isPlainDir(info) {
			return false
		}
		if (missing || level == dir) && (!ownedByUser(info) || chmodCacheDir(level) != nil) {
			return false
		}
	}
	return true
}

func removeCacheFile(name string) {
	if info, err := os.Lstat(name); err == nil && isCacheFile(info) {
		_ = os.Remove(name)
	}
}

// readCacheFile returns nil unless the file is safe to read and its content is valid.
func readCacheFile(name string, now float64) *cachedOutput {
	if info, err := os.Lstat(name); err != nil || !isCacheFile(info) {
		return nil
	}
	file, err := os.OpenFile(name, os.O_RDONLY|openNoFollow, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	if info, err := file.Stat(); err != nil || !isCacheFile(info) || info.Size() > maxCacheFileBytes {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(file, maxCacheFileBytes+1))
	if err != nil || len(data) > maxCacheFileBytes {
		return nil
	}
	return parseCacheFile(data, now)
}

// parseCacheFile decodes generic values, because decoding into cacheFile would accept other spellings of
// the names and would not tell a missing value from zero.
func parseCacheFile(data []byte, now float64) *cachedOutput {
	// The decoder would silently replace what is not valid Unicode.
	if !utf8.Valid(data) || !json.Valid(data) || hasLoneSurrogate(data) {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var raw map[string]any
	if decoder.Decode(&raw) != nil {
		return nil
	}
	if version, ok := jsonInt(raw["version"]); !ok || version != cacheFileVersion {
		return nil
	}
	created, ok := raw["created_at"].(json.Number)
	if !ok {
		return nil
	}
	createdAt, err := created.Float64()
	if err != nil || math.IsInf(createdAt, 0) || createdAt > now+futureClockSkewSeconds {
		return nil
	}
	entry := &cachedOutput{createdAt: createdAt, streams: map[string]cachedStream{}}
	if value, given := raw["seq"]; given {
		if entry.seq, ok = jsonInt(value); !ok || entry.seq < 0 {
			return nil
		}
	}
	streams, _ := raw["streams"].(map[string]any)
	for _, name := range []string{"stdout", "stderr"} {
		stream, ok := parseCachedStream(streams[name])
		if !ok {
			return nil
		}
		entry.streams[name] = stream
	}
	return entry
}

func parseCachedStream(value any) (out cachedStream, ok bool) {
	raw, _ := value.(map[string]any)
	if out.content, ok = raw["content"].(string); !ok {
		return out, false
	}
	if out.total, ok = jsonInt(raw["total"]); !ok || out.total < utf8.RuneCountInString(out.content) {
		return out, false
	}
	if raw["omitted_range"] == nil {
		return out, true
	}
	bounds, _ := raw["omitted_range"].([]any)
	if len(bounds) != 2 {
		return out, false
	}
	start, startOK := jsonInt(bounds[0])
	end, endOK := jsonInt(bounds[1])
	out.omitted = &[2]int{start, end}
	return out, startOK && endOK && 0 <= start && start <= end && end <= out.total
}

// jsonInt accepts integers only, and neither 1.0 nor 1e0.
func jsonInt(value any) (int, bool) {
	number, _ := value.(json.Number)
	parsed, err := strconv.Atoi(number.String())
	return parsed, err == nil
}

// hasLoneSurrogate reports whether valid JSON escapes one half of a UTF-16 pair without the other.
func hasLoneSurrogate(data []byte) bool {
	unit := func(at int) uint64 { // The escaped UTF-16 code unit at a position, or 0.
		if at+6 > len(data) || data[at] != '\\' || data[at+1] != 'u' {
			return 0
		}
		value, _ := strconv.ParseUint(string(data[at+2:at+6]), 16, 16)
		return value
	}
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		switch high := unit(i); {
		case high >= 0xd800 && high < 0xdc00 && unit(i+6) >= 0xdc00 && unit(i+6) < 0xe000:
			i += 11
		case high >= 0xd800 && high < 0xe000:
			return true
		default:
			i++ // An escaped backslash must not start another escape.
		}
	}
	return false
}
