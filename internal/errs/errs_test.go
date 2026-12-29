package errs

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func TestErrorEncodingAndMatching(t *testing.T) {
	plain := New(InvalidArgument, "bad <value>")
	wrapped := fmt.Errorf("context: %w", WithDetails(Timeout, "slow", map[string]any{"path": "a"}))
	if got, ok := As(wrapped); !ok || got.Details["path"] != "a" {
		t.Errorf("As(%v) = %v, %v", wrapped, got, ok)
	}
	if !IsCode(wrapped, Timeout) || IsCode(wrapped, IOError) || IsCode(errors.New("x"), Timeout) || IsCode(nil, Timeout) {
		t.Error("IsCode mismatch")
	}
	data, err := json.Marshal(plain)
	if err != nil || string(data) != `{"error_code":"INVALID_ARGUMENT","message":"bad \u003cvalue\u003e","details":{}}` {
		// json.Marshal re-escapes HTML; encoders with SetEscapeHTML(false) keep the raw text.
		t.Errorf("Marshal = %s, %v", data, err)
	}
}
