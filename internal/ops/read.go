package ops

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const (
	maxFileBytes   = 32 * 1024 * 1024
	defaultLines   = 200
	minReadChars   = 100
	readFilesSlots = 4 // Files of one request that are read at the same time.

	// MaxReadFiles bounds one ReadFiles request.
	MaxReadFiles = 20
)

// ReadRequest selects a part of one file: a range of lines, or the end of the file.
type ReadRequest struct {
	Path      string
	StartLine int  // The first line is 1.
	EndLine   *int // Inclusive; nil means 200 lines.
	// TailLines or TailBytes replaces the range, which must have its default values then.
	TailLines *int
	TailBytes *int
	MaxChars  *int // nil means the configured output limit.
}

// CharLimits reports the character limit that applied to a read.
type CharLimits struct {
	MaxChars int `json:"max_chars"`
	// MaxCharsCap is the largest accepted limit, if the configuration raises it.
	MaxCharsCap int `json:"max_chars_cap,omitempty"`
	// MaxCharsClampedFrom is the requested limit if it was too large.
	MaxCharsClampedFrom *int `json:"max_chars_clamped_from,omitempty"`
}

func (p *Project) charLimits(requested *int) (limits CharLimits, err error) {
	configured := p.settings.OutputLimit
	limits.MaxChars, limits.MaxCharsClampedFrom, err = config.ResolveOutputLimit(configured, requested, minReadChars, "max_chars")
	if configured > config.MaxOutputOverrideChars {
		limits.MaxCharsCap = configured
	}
	return limits, err
}

// Text is the content that a read returns.
type Text struct {
	Content          string  `json:"content"`
	ContentTruncated bool    `json:"content_truncated"`
	EOL              string  `json:"eol"`    // lf, crlf, mixed, or none.
	SHA256           *string `json:"sha256"` // Digest of the whole file, or null if only its end was read.
}

// LineRange tells which lines a Text holds. TotalLines and the EOL cover the whole file.
type LineRange struct {
	StartLine  int  `json:"start_line"`
	EndLine    *int `json:"end_line"` // Last line that is at least partly in the content, if any.
	TotalLines int  `json:"total_lines"`
}

// TailRange tells which part of the end of a file a Text holds.
type TailRange struct {
	Mode          string `json:"mode"` // Always "tail".
	FileSize      int64  `json:"file_size"`
	ByteOffset    int64  `json:"byte_offset"` // Where the content starts in the file.
	BytesRead     int64  `json:"bytes_read"`
	LinesReturned int    `json:"lines_returned"`
	TailLines     *int   `json:"tail_lines,omitempty"`
	TailBytes     *int   `json:"tail_bytes,omitempty"`
}

type fileContent struct {
	Text
	LineRange
}

type tailContent struct {
	Text
	TailRange
}

// ReadResult has either a LineRange or a TailRange.
type ReadResult struct {
	Text
	*LineRange
	*TailRange
	CharLimits
	*Envelope
}

// Read returns a part of one UTF-8 file.
func (p *Project) Read(ctx context.Context, req ReadRequest) (result *ReadResult, err error) {
	env := p.newEnvelope(req.Path)
	defer p.explain(env, &err)
	parsed, err := parseReadPath(req.Path, p.settings)
	if err != nil {
		return nil, err
	}
	limits, err := p.charLimits(req.MaxChars)
	if err != nil {
		return nil, err
	}
	tail := req.TailLines != nil || req.TailBytes != nil
	endLine := 0
	if tail {
		err = checkTail(req)
	} else {
		endLine, err = resolveEndLine(req.StartLine, req.EndLine)
	}
	if err != nil {
		return nil, err
	}
	err = p.readOnly(ctx, env, func(s backend.Session) error {
		env.Path = absolutePath(s, parsed)
		resolved, err := resolveReadPath(ctx, s, parsed, p.settings)
		if err != nil {
			return err
		}
		env.Path = resolved
		if tail {
			content, err := readTail(ctx, s.FS(), resolved, req, limits.MaxChars)
			if err != nil {
				return err
			}
			result = &ReadResult{Text: content.Text, TailRange: &content.TailRange, CharLimits: limits, Envelope: env}
			return nil
		}
		content, err := readLines(ctx, s.FS(), resolved, req.StartLine, endLine, limits.MaxChars)
		if err != nil {
			return err
		}
		result = &ReadResult{Text: content.Text, LineRange: &content.LineRange, CharLimits: limits, Envelope: env}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func checkTail(req ReadRequest) error {
	switch {
	case req.TailLines != nil && req.TailBytes != nil:
		return invalidArgument("tail_lines and tail_bytes are mutually exclusive")
	case req.StartLine != 1 || req.EndLine != nil:
		return invalidArgument("tail_lines and tail_bytes cannot be combined with start_line or end_line")
	case req.TailLines != nil && (*req.TailLines < 1 || *req.TailLines > maxTailLines):
		return invalidArgument(fmt.Sprintf("Expected 1 <= tail_lines <= %d", maxTailLines))
	case req.TailBytes != nil && (*req.TailBytes < 1 || *req.TailBytes > maxTailBytes):
		return invalidArgument(fmt.Sprintf("Expected 1 <= tail_bytes <= %d", maxTailBytes))
	}
	return nil
}

func resolveEndLine(start int, end *int) (int, error) {
	last := min(start, math.MaxInt-defaultLines) + defaultLines - 1
	if end != nil {
		last = *end
	}
	if start < 1 || last < start {
		return 0, invalidArgument("Expected 1 <= start_line <= end_line")
	}
	return last, nil
}

// statRegular returns the attributes of a regular file, and an error for anything else.
func statRegular(ctx context.Context, fs backend.FileSystem, resolved string) (backend.FileAttrs, error) {
	attrs, err := fs.Stat(ctx, resolved)
	switch {
	case err != nil:
		return attrs, err
	case attrs.Type == backend.Directory:
		return attrs, errs.New(errs.IsADirectory, "Path is a directory, not a regular file (use ls)")
	case attrs.Type != backend.Regular:
		return attrs, errs.New(errs.PathNotFound, "Path must be a regular file")
	}
	return attrs, nil
}

func errTooLarge(size int64) error {
	return errs.New(errs.FileTooLarge, fmt.Sprintf("File size (%d bytes) exceeds the 32 MiB read limit; "+
		"use --tail-lines/--tail-bytes or exec with head/tail/sed", size))
}

func errBinary() error {
	return errs.New(errs.BinaryFile, "File appears to be binary (contains NUL byte)")
}

func readLines(ctx context.Context, fs backend.FileSystem, resolved string, start, end, limit int) (*fileContent, error) {
	attrs, err := statRegular(ctx, fs, resolved)
	if err != nil {
		return nil, err
	}
	if attrs.HasSize && attrs.Size > maxFileBytes {
		return nil, errTooLarge(attrs.Size)
	}
	return withFile(ctx, fs, resolved, func(file backend.File) (*fileContent, error) {
		return scanLines(file, start, end, limit, fileChunkSize)
	})
}

// FileRange selects lines of one file in a ReadFiles request. nil bounds mean the defaults of Read.
type FileRange struct {
	Path      string
	StartLine *int
	EndLine   *int
}

// FilesResult holds the files of a ReadFiles request in the order of the request.
type FilesResult struct {
	Files      []any `json:"files"` // Of type fileSuccess or fileFailure.
	TotalFiles int   `json:"total_files"`
	Succeeded  int   `json:"succeeded"`
	Failed     int   `json:"failed"`
	TotalChars int   `json:"total_chars"`
	CharLimits
	Truncated bool `json:"truncated"`
	*Envelope
}

type fileSuccess struct {
	OK            bool   `json:"ok"` // Always true.
	Path          string `json:"path"`
	RequestedPath string `json:"requested_path"`
	*fileContent
	BudgetExhausted bool `json:"budget_exhausted,omitempty"`
}

type fileFailure struct {
	OK            bool   `json:"ok"` // Always false.
	Path          string `json:"path"`
	RequestedPath string `json:"requested_path"`
	ErrorCode     string `json:"error_code"`
	Message       string `json:"message"`
}

// fileSpec is a validated FileRange.
type fileSpec struct {
	requested, parsed string
	start, end        int
}

// ReadFiles reads several files that share one character budget. A file that cannot be read does not
// affect the others, but losing the connection fails the whole request.
func (p *Project) ReadFiles(ctx context.Context, files []FileRange, maxChars *int) (result *FilesResult, err error) {
	requested := "."
	if len(files) > 0 {
		requested = files[0].Path
	}
	env := p.newEnvelope(requested)
	defer p.explain(env, &err)
	if len(files) < 1 || len(files) > MaxReadFiles {
		return nil, invalidArgument(fmt.Sprintf("Expected between 1 and %d files to read", MaxReadFiles), "files")
	}
	limits, err := p.charLimits(maxChars)
	if err != nil {
		return nil, err
	}
	specs := make([]fileSpec, 0, len(files))
	for _, file := range files {
		env.Path = file.Path
		parsed, err := parseReadPath(file.Path, p.settings)
		if err != nil {
			return nil, err
		}
		start := 1
		if file.StartLine != nil {
			start = *file.StartLine
		}
		end, err := resolveEndLine(start, file.EndLine)
		if err != nil {
			return nil, invalidArgument(err.Error(), "files")
		}
		specs = append(specs, fileSpec{file.Path, parsed, start, end})
	}
	env.Path = requested
	err = p.readOnly(ctx, env, func(s backend.Session) error {
		items, err := p.readBatch(ctx, s, specs, limits.MaxChars)
		if err != nil {
			return err
		}
		result = &FilesResult{Files: items, TotalFiles: len(items), CharLimits: limits, Envelope: env}
		result.applyBudget(limits.MaxChars)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// readBatch reads all files, a few at a time. The items are of type *fileSuccess or *fileFailure.
func (p *Project) readBatch(ctx context.Context, s backend.Session, specs []fileSpec, budget int) ([]any, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	items := make([]any, len(specs))
	slots := make(chan struct{}, readFilesSlots)
	var wg sync.WaitGroup
	for i, spec := range specs {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			item, err := p.readItem(ctx, s, spec, budget)
			if err != nil {
				cancel(err) // Only the first error counts; it makes the other files fail as well.
			}
			items[i] = item
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return items, nil
}

// readItem returns an error only if it concerns the whole batch.
func (p *Project) readItem(ctx context.Context, s backend.Session, spec fileSpec, budget int) (any, error) {
	current := absolutePath(s, spec.parsed)
	resolved, err := resolveReadPath(ctx, s, spec.parsed, p.settings)
	if err == nil {
		current = resolved
		var content *fileContent
		// One character more than the budget shows whether a line break is cut in half at its end.
		content, err = readLines(ctx, s.FS(), resolved, spec.start, spec.end, budget+1)
		if err == nil {
			return &fileSuccess{OK: true, Path: current, RequestedPath: spec.requested, fileContent: content}, nil
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	for _, kind := range []error{backend.ErrConnectionLost, backend.ErrChannelOpen, backend.ErrTimeout, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, kind) {
			return nil, err
		}
	}
	public := backend.ToGhosthandError(err, s.Conn().EnvInfo().Transport)
	return &fileFailure{Path: current, RequestedPath: spec.requested, ErrorCode: public.ErrorCode, Message: public.Message}, nil
}

// applyBudget distributes the characters in the order of the files, so that the result does not depend on
// which file was read first. Metadata stays even for files whose content is dropped.
func (r *FilesResult) applyBudget(budget int) {
	left := budget
	for i, item := range r.Files {
		file, ok := item.(*fileSuccess)
		if !ok {
			r.Failed++
			if i == 0 {
				r.Path = item.(*fileFailure).Path
			}
			continue
		}
		r.Succeeded++
		if i == 0 {
			r.Path = file.Path
		}
		size := utf8.RuneCountInString(file.Content)
		if size > 0 && (size > left || file.ContentTruncated) {
			file.Content = alignBatchSlice(file.Content, left, r.TotalChars == 0)
			file.ContentTruncated, file.BudgetExhausted = true, true
			file.EndLine = nil
			if file.Content != "" {
				last := file.StartLine + countLines(file.Content) - 1
				file.EndLine = &last
			}
			left = 0 // Later files get nothing, even if a few characters are left.
			size = utf8.RuneCountInString(file.Content)
		} else {
			left -= size
		}
		r.TotalChars += size
		r.Truncated = r.Truncated || file.ContentTruncated
	}
}
