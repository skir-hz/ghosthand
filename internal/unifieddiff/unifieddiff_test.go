package unifieddiff

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
)

func TestGoldenParse(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden", "unified_diff.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Cases struct {
			Parse []struct {
				Name  string
				Input string
				Edits []Edit
				Error *struct {
					ErrorCode string `json:"error_code"`
					Message   string
				}
			} `json:"parse_unified_diff"`
		}
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	if len(golden.Cases.Parse) == 0 {
		t.Fatal("no golden cases")
	}
	for _, tc := range golden.Cases.Parse {
		t.Run(tc.Name, func(t *testing.T) {
			edits, err := Parse(tc.Input)
			if tc.Error != nil {
				if got, ok := errs.As(err); !ok || got.ErrorCode != tc.Error.ErrorCode || got.Message != tc.Error.Message {
					t.Errorf("got %v, want %+v", err, *tc.Error)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(edits, tc.Edits) {
				t.Errorf("got %q, %v\nwant %q", edits, err, tc.Edits)
			}
		})
	}
}

func TestBareHeaderVariants(t *testing.T) {
	for line, want := range map[string]bool{
		"@@": true, "@@  ": true, "@@ func @@": true, "@@ func @@ tail": true, "@@ -x @@": true,
		"@@ -1,2 @@": false, "@@ +1 @@": false, "@@x@@": false, "@@ open": false,
		"@@  -1 @@": true, // Two spaces bypass the range check in the baseline regex as well.
	} {
		if got := isBareHeader(line); got != want {
			t.Errorf("isBareHeader(%q) = %v, want %v", line, got, want)
		}
	}
}
