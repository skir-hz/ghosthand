package ops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/unifieddiff"
)

// PatchResult describes a patched file.
type PatchResult struct {
	Written
	Diff          string `json:"diff"` // Without context lines; empty if nothing changed.
	DiffTruncated bool   `json:"diff_truncated"`
	*Envelope
}

// Patch replaces unique pieces of text in a UTF-8 file, one after the other. The file must still have the
// digest expectedSHA256.
func (p *Project) Patch(ctx context.Context, relPath string, edits []unifieddiff.Edit, expectedSHA256 string) (result *PatchResult, err error) {
	env := p.newEnvelope(relPath)
	defer p.explain(env, &err)
	parsed, err := parseWriteFile(relPath, p.settings)
	if err != nil {
		return nil, err
	}
	guard := writeGuard{expected: &expectedSHA256}
	if err := guard.check(); err != nil {
		return nil, err
	}
	if len(edits) == 0 {
		return nil, invalidArgument("Expected non-empty edits and old_text")
	}
	for _, edit := range edits {
		if edit.OldText == "" {
			return nil, invalidArgument("Expected non-empty edits and old_text")
		}
	}
	err = p.mutate(ctx, env, func(s backend.Session) error {
		target, err := p.findTarget(ctx, s, env, parsed, false, false)
		if err != nil {
			return err
		}
		var original []byte
		var current *string
		if target.existing != nil {
			if original, err = readForPatch(ctx, s.FS(), target); err != nil {
				return err
			}
			current = contentDigest(original)
		}
		if err := guard.verify(current); err != nil {
			return err
		}
		data, diff, truncated, err := applyPatch(original, edits, parsed, p.settings.OutputLimit)
		if err != nil {
			return err
		}
		written, err := writeContent(ctx, s.FS(), target, data, false)
		result = &PatchResult{Written: written, Diff: diff, DiffTruncated: truncated, Envelope: env}
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func contentDigest(data []byte) *string {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	return &digest
}

// readForPatch returns the whole file, which is limited because it has to fit into memory.
func readForPatch(ctx context.Context, fs backend.FileSystem, target *writeTarget) ([]byte, error) {
	check := func(size int64) error {
		if size > maxFileBytes {
			return errs.New(errs.FileTooLarge, fmt.Sprintf("File size (%d bytes) exceeds the 32 MiB patch limit", size))
		}
		return nil
	}
	if target.existing.HasSize {
		if err := check(target.existing.Size); err != nil {
			return nil, err
		}
	}
	return withFile(ctx, fs, target.path, func(file backend.File) ([]byte, error) {
		var data []byte
		buffer := make([]byte, fileChunkSize)
		for {
			n, err := file.Read(buffer)
			data = append(data, buffer[:n]...)
			if tooLarge := check(int64(len(data))); tooLarge != nil {
				return nil, tooLarge
			}
			if errors.Is(err, io.EOF) {
				return data, nil
			}
			if err != nil {
				return nil, err
			}
		}
	})
}

// applyPatch returns the new content and a preview of the change with at most limit characters. A byte
// order mark at the start is kept, but not visible to the edits. Errors do not quote the edits, as these
// may contain secrets.
func applyPatch(original []byte, edits []unifieddiff.Edit, parsed string, limit int) (data []byte, diff string, truncated bool, err error) {
	if bytes.IndexByte(original, 0) >= 0 {
		return nil, "", false, errs.New(errs.BinaryFile, "Destination appears to be binary (contains NUL byte)")
	}
	if !utf8.Valid(original) {
		return nil, "", false, errs.New(errs.NonUTF8File, "Destination is not valid UTF-8")
	}
	before, hasBOM := strings.CutPrefix(string(original), utf8BOM)
	after := before
	for i, edit := range edits {
		start := strings.Index(after, edit.OldText)
		if start < 0 {
			return nil, "", false, errNoMatch(i+1, after, edit.OldText)
		}
		if count := 1 + countOverlapping(after[start+1:], edit.OldText); count > 1 {
			return nil, "", false, errs.WithDetails(errs.PatchMatchFailed, fmt.Sprintf("Edit %d matched %d times (expected 1)", i+1, count),
				map[string]any{"edit_index": i + 1, "match_count": count})
		}
		after = after[:start] + edit.NewText + after[start+len(edit.OldText):]
	}
	if !utf8.ValidString(after) {
		return nil, "", false, invalidArgument("Replacement must be valid UTF-8")
	}
	diff, truncated = previewDiff(before, after, strings.TrimLeft(parsed, "/"), limit)
	if hasBOM {
		after = utf8BOM + after
	}
	return []byte(after), diff, truncated, nil
}

func errNoMatch(index int, text, old string) error {
	details := map[string]any{"edit_index": index, "match_count": 0}
	reason := ""
	if strings.Contains(strings.ReplaceAll(text, "\r\n", "\n"), strings.ReplaceAll(old, "\r\n", "\n")) {
		reason = "; line-ending mismatch between file and old_text"
		details["eol_mismatch"] = true
	}
	return errs.WithDetails(errs.PatchMatchFailed, fmt.Sprintf("Edit %d matched 0 times (expected 1%s)", index, reason), details)
}

// countOverlapping counts all positions where part occurs, unlike strings.Count.
func countOverlapping(text, part string) (count int) {
	for {
		start := strings.Index(text, part)
		if start < 0 {
			return count
		}
		count++
		text = text[start+1:]
	}
}

func previewDiff(before, after, label string, limit int) (string, bool) {
	var out strings.Builder
	for line := range unifieddiff.Generate("a/"+label, "b/"+label, splitLines(before), splitLines(after)) {
		piece := firstRunes(line, limit)
		out.WriteString(piece)
		if len(piece) < len(line) {
			return out.String(), true
		}
		limit -= utf8.RuneCountInString(piece)
	}
	return out.String(), false
}

// splitLines splits text after each line break, which is one of those firstLine knows.
func splitLines(text string) (lines []string) {
	for text != "" {
		size, _ := firstLine(text)
		lines, text = append(lines, text[:size]), text[size:]
	}
	return lines
}
