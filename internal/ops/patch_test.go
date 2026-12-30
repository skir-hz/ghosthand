package ops

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshtest"
	"github.com/skir-hz/ghosthand/internal/unifieddiff"
)

func edits(texts ...string) (out []unifieddiff.Edit) {
	for i := 0; i < len(texts); i += 2 {
		out = append(out, unifieddiff.Edit{OldText: texts[i], NewText: texts[i+1]})
	}
	return out
}

func TestGoldenApplyPatch(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden", "unified_diff.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Cases struct {
			ApplyPatch []struct {
				Name, Path string
				Limit      int
				Original   []byte `json:"original_b64"`
				Edits      []unifieddiff.Edit
				Data       []byte `json:"data_b64"`
				Diff       string
				Truncated  bool `json:"diff_truncated"`
				Error      *struct {
					ErrorCode string `json:"error_code"`
					Message   string
					Details   map[string]any
				}
			} `json:"apply_patch"`
		}
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	if count := len(golden.Cases.ApplyPatch); count < 20 {
		t.Fatalf("%d golden cases", count)
	}
	for _, tc := range golden.Cases.ApplyPatch {
		t.Run(tc.Name, func(t *testing.T) {
			got, diff, truncated, err := applyPatch(tc.Original, tc.Edits, tc.Path, tc.Limit)
			if tc.Error != nil {
				public, ok := errs.As(err)
				if !ok || public.ErrorCode != tc.Error.ErrorCode || public.Message != tc.Error.Message ||
					len(public.Details)+len(tc.Error.Details) > 0 && toJSON(public.Details) != toJSON(tc.Error.Details) {
					t.Errorf("got %s, want %+v", toJSON(err), *tc.Error)
				}
				return
			}
			if err != nil || string(got) != string(tc.Data) || diff != tc.Diff || truncated != tc.Truncated {
				t.Errorf("got %q, %q, %v, %v\nwant %q, %q, %v", got, diff, truncated, err, tc.Data, tc.Diff, tc.Truncated)
			}
		})
	}
}

func TestApplyPatchEdges(t *testing.T) {
	// The limit counts characters, and a second byte order mark is content.
	got, diff, truncated, err := applyPatch([]byte("\ufeff\ufeff中\n"), edits("中", "文文"), "f", 32)
	if err != nil || string(got) != "\ufeff\ufeff文文\n" || diff != "--- a/f\n+++ b/f\n@@ -1 +1 @@\n-\ufeff中\n" || !truncated {
		t.Errorf("%q, %q, %v, %v", got, diff, truncated, err)
	}
	if _, _, _, err := applyPatch([]byte("a"), edits("a", "\xff"), "f", 100); !errs.IsCode(err, errs.InvalidArgument) {
		t.Errorf("invalid replacement: %v", err)
	}
	// Edits may hold secrets.
	for _, original := range []string{"x", "secret secret", "secret\r\nx"} {
		_, _, _, err := applyPatch([]byte(original), edits("secret\nx", "token"), "f", 100)
		if original == "secret secret" {
			_, _, _, err = applyPatch([]byte(original), edits("secret", "token"), "f", 100)
		}
		if text := toJSON(err); !errs.IsCode(err, errs.PatchMatchFailed) || strings.Contains(text, "secret") || strings.Contains(text, "token") {
			t.Errorf("%q: %s", original, text)
		}
	}
}

func TestPatch(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.Add("/srv/app/a.txt", sshtest.Node{Mode: 0o750, Data: []byte("\ufeffone\r\ntwo\r\n"), UID: 7, GID: 8})
	digest := digestOf("\ufeffone\r\ntwo\r\n")
	got, err := r.Patch(t.Context(), "./a.txt", edits("two", "2", "one", "1"), strings.ToUpper(digest))
	if err != nil {
		t.Fatal(err)
	}
	wantKeys(t, got, "bytes_written", "sha256", "atomic_method", "diff", "diff_truncated")
	node := r.FS.Get("/srv/app/a.txt")
	if string(node.Data) != "\ufeff1\r\n2\r\n" || node.Mode != 0o750 || node.UID != 7 || node.GID != 8 {
		t.Errorf("file: %+v", node)
	}
	if got.SHA256 != digestOf("\ufeff1\r\n2\r\n") || got.BytesWritten != 9 || got.AtomicMethod != "posix_rename" || got.DiffTruncated ||
		got.Path != "/srv/app/a.txt" || got.Diff != "--- a/a.txt\n+++ b/a.txt\n@@ -1,2 +1,2 @@\n-one\r\n-two\r\n+1\r\n+2\r\n" {
		t.Errorf("result: %s", toJSON(got))
	}

	r.FS.File("/srv/app/bin", "a\x00")
	r.FS.File("/srv/app/latin", "a\xff")
	r.FS.Dir("/srv/app/dir")
	r.FS.Symlink("/srv/app/link", "a.txt")
	size := int64(maxFileBytes + 1)
	r.FS.Add("/srv/app/big", sshtest.Node{Mode: 0o644, Data: []byte("a"), Size: &size})
	r.FS.File("/srv/app/grown", strings.Repeat("a", maxFileBytes+1))
	small := int64(1)
	grown := r.FS.Get("/srv/app/grown")
	grown.Size = &small
	r.FS.Add("/srv/app/grown", *grown)
	before := len(r.FS.Changes())
	opened := len(r.FS.Opened())
	for _, tc := range []struct{ name, digest, old, code, current string }{
		{"a.txt", digest, "1", errs.SHA256Conflict, `"` + digestOf("\ufeff1\r\n2\r\n") + `"`},
		{"gone", digest, "1", errs.SHA256Conflict, "null"},
		{"missing/a", digest, "1", errs.PathNotFound, ""}, // The parent is missing.
		{"missing/dir/a", digest, "1", errs.PathNotFound, ""},
		{"dir", digest, "1", errs.InvalidArgument, ""},
		{"link", digest, "1", errs.InvalidArgument, ""},
		{"big", digest, "1", errs.FileTooLarge, ""},
		{"grown", digest, "1", errs.FileTooLarge, ""},
		{"bin", digestOf("a\x00"), "a", errs.BinaryFile, ""},
		{"latin", digestOf("a\xff"), "a", errs.NonUTF8File, ""},
		{"a.txt", digestOf("\ufeff1\r\n2\r\n"), "3", errs.PatchMatchFailed, ""},
	} {
		_, err := r.Patch(t.Context(), tc.name, edits(tc.old, "x"), tc.digest)
		wantError(t, tc.name, err, tc.code, "/srv/app/"+tc.name)
		if public, _ := errs.As(err); tc.current != "" && toJSON(public.Details["current_sha256"]) != tc.current {
			t.Errorf("%s: %s", tc.name, toJSON(err))
		} else if _, given := public.Details["current_sha256"]; given != (tc.current != "") {
			t.Errorf("%s: %s", tc.name, toJSON(err))
		}
		if tc.name == "big" && len(r.FS.Opened()) != opened+1 { // Only a.txt so far.
			t.Error("a file that is too large was read")
		}
	}
	if changes := r.FS.Changes()[before:]; len(changes) != 0 {
		t.Errorf("a failed patch changed something: %q", changes)
	}
}
