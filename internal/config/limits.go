package config

import (
	"fmt"

	"github.com/skir-hz/ghosthand/internal/errs"
)

const (
	// DefaultOutputLimit is the default SSH_MAX_OUTPUT_CHARS, counted in Unicode code points.
	DefaultOutputLimit = 12_000
	// MaxOutputOverrideChars caps explicit per-call overrides unless the configured default is larger.
	MaxOutputOverrideChars = 200_000
)

// ResolveOutputLimit returns the effective character limit. clampedFrom is non-nil only when the
// request exceeded max(defaultLimit, MaxOutputOverrideChars).
func ResolveOutputLimit(defaultLimit int, requested *int, minValue int, paramName string) (limit int, clampedFrom *int, err error) {
	if requested == nil {
		return defaultLimit, nil, nil
	}
	if *requested < minValue {
		return 0, nil, errs.WithDetails(errs.InvalidArgument,
			fmt.Sprintf("%s must be an integer >= %d", paramName, minValue),
			map[string]any{"fields": []string{paramName}})
	}
	if hardCap := max(defaultLimit, MaxOutputOverrideChars); *requested > hardCap {
		return hardCap, requested, nil
	}
	return *requested, nil, nil
}
