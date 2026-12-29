package cli

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

// result is a decoded daemon payload; numbers stay json.Number so they print exactly as received.
type result map[string]any

func asResult(value any) result {
	object, _ := value.(map[string]any)
	return object
}

// text prints a value the way the text output contract does; null is "None".
func text(value any) string {
	switch v := value.(type) {
	case nil:
		return "None"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case string:
		return v
	case json.Number:
		return v.String()
	}
	return strings.TrimSpace(string(encodeJSON(value)))
}

func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case json.Number:
		number, _ := v.Float64()
		return number != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

func (r result) str(name string) string { return text(r[name]) }

func (r result) list(name string) []any {
	items, _ := r[name].([]any)
	return items
}

func (r result) has(name string) bool {
	_, ok := r[name]
	return ok
}

// orDash returns the sanitized value, or "-" when it is empty.
func (r result) orDash(name string) string {
	if !truthy(r[name]) {
		return "-"
	}
	return sanitize(r.str(name))
}

func intOf(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := number.Int64()
	return parsed, err == nil
}

func floatOf(value any) (float64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := number.Float64()
	return parsed, err == nil
}

func (r result) count(name string) int64 {
	n, _ := intOf(r[name])
	return n
}

func dashIfNull(value any) string {
	if value == nil {
		return "-"
	}
	return text(value)
}

var (
	ansiRE    = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\))")
	controlRE = regexp.MustCompile(`[\x00-\x1f\x7f-\x{9f}]`)
	safeArgRE = regexp.MustCompile(`^[A-Za-z0-9._/:\\+=@-]+$`)
)

// sanitize strips ANSI sequences and escapes control characters, so remote names cannot forge
// output lines or drive the terminal.
func sanitize(s string) string {
	return controlRE.ReplaceAllStringFunc(ansiRE.ReplaceAllString(s, ""), func(match string) string {
		switch match {
		case "\n":
			return `\n`
		case "\r":
			return `\r`
		case "\t":
			return `\t`
		}
		return fmt.Sprintf(`\x%02x`, []rune(match)[0])
	})
}

// quoteArg quotes value for a suggested command line in the user's local shell. It returns false when
// no safe quoting exists.
func quoteArg(value string) (string, bool) { return quoteArgFor(runtime.GOOS == "windows", value) }

func quoteArgFor(windows bool, value string) (string, bool) {
	switch {
	case value == "" || controlRE.MatchString(value):
		return "", false
	case !strings.HasPrefix(value, "@") && safeArgRE.MatchString(value):
		return value, true
	case !windows:
		if !strings.Contains(value, "'") {
			return "'" + value + "'", true
		}
		return pytext.ShellQuote(value), true
	// Windows PowerShell 5.1 cannot pass embedded '"', or whitespace plus a trailing '\', to native programs.
	case strings.Contains(value, `"`), strings.HasSuffix(value, `\`) && strings.ContainsFunc(value, unicode.IsSpace):
		return "", false
	}
	return "'" + strings.ReplaceAll(value, "'", "''") + "'", true
}

// hints builds follow-up command suggestions that select the same project as the current command.
type hints struct {
	prefix string // Such as " -C dir", or empty.
	ok     bool   // False when the project path cannot be quoted.
	flag   string
}

func (a *app) hints() hints {
	build := func(value, flag, longFlag string) hints {
		quoted, ok := quoteArg(value)
		if strings.HasPrefix(value, "-") {
			return hints{" " + longFlag + "=" + quoted, ok, flag}
		}
		return hints{" " + flag + " " + quoted, ok, flag}
	}
	switch {
	case a.envFile.isSet():
		return build(*a.envFile.value, "--env-file", "--env-file")
	case a.projectDir.isSet():
		return build(*a.projectDir.value, "-C", "--project-dir")
	}
	return hints{"", true, "-C"}
}

func (h hints) execCommand() string {
	if h.ok {
		return "ghosthand" + h.prefix + " exec"
	}
	return "ghosthand exec (with same " + h.flag + ")"
}

// canRaise reports whether suggesting a larger --max-chars could reveal more.
func canRaise(maxChars, clampedFrom, hardCap any) bool {
	if clampedFrom != nil {
		return false
	}
	limit, ok := intOf(maxChars)
	if !ok {
		return true
	}
	ceiling, _ := intOf(hardCap)
	return limit < max(ceiling, config.MaxOutputOverrideChars)
}

func formatMTime(value any) string {
	number, ok := value.(json.Number)
	if !ok {
		return "-"
	}
	if _, isInt := intOf(number); isInt {
		return number.String()
	}
	seconds, err := number.Float64()
	if err != nil {
		return "-"
	}
	return strings.TrimRight(strings.TrimRight(strconv.FormatFloat(seconds, 'f', 3, 64), "0"), ".")
}

func formatOwner(id, name any) string {
	label, _ := name.(string)
	switch {
	case id != nil && label != "":
		return sanitize(text(id)) + "(" + sanitize(label) + ")"
	case id != nil:
		return sanitize(text(id))
	case label != "":
		return sanitize(label)
	}
	return "-"
}

func formatAge(created any, at time.Time) string {
	start, ok := floatOf(created)
	if !ok {
		return "-"
	}
	seconds := max(0, int64(float64(at.UnixMicro())/1e6-start))
	switch {
	case seconds < 60:
		return fmt.Sprintf("%ds ago", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%dm ago", seconds/60)
	case seconds < 86400:
		return fmt.Sprintf("%dh ago", seconds/3600)
	}
	return fmt.Sprintf("%dd ago", seconds/86400)
}

func formatDuration(value any) string {
	number, ok := floatOf(value)
	if !ok {
		return "-"
	}
	ms := max(0, int64(number))
	seconds := ms / 1000
	switch {
	case ms < 1000:
		return fmt.Sprintf("%dms", ms)
	case seconds < 60:
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	case seconds < 3600:
		return fmt.Sprintf("%dm%02ds", seconds/60, seconds%60)
	}
	return fmt.Sprintf("%dh%02dm", seconds/3600, seconds/60%60)
}

const (
	kib = 1024
	mib = 1024 * kib
	gib = 1024 * mib
)

// roundsBelow1024 checks the one-decimal display, so "1024.0 KiB" is shown as "1.0 MiB" instead.
func roundsBelow1024(value float64) bool {
	rounded, _ := strconv.ParseFloat(strconv.FormatFloat(value, 'f', 1, 64), 64)
	return rounded < 1024
}

func formatBytes(value any) string {
	size, ok := intOf(value)
	if !ok || size < 0 {
		return "-"
	}
	n := float64(size)
	switch {
	case size < kib:
		return fmt.Sprintf("%dB", size)
	case size < mib:
		if rounded := math.RoundToEven(n / kib); rounded < 1024 {
			return fmt.Sprintf("%.0fKiB", rounded)
		}
		return "1.0MiB"
	case size < gib:
		if roundsBelow1024(n / mib) {
			return fmt.Sprintf("%.1fMiB", n/mib)
		}
		return "1.0GiB"
	}
	return fmt.Sprintf("%.1fGiB", n/gib)
}

func iecUnit(value float64) (unit string, divisor float64) {
	switch {
	case value < kib:
		return "B", 1
	case value < mib && roundsBelow1024(value/kib):
		return "KiB", kib
	case value < gib && roundsBelow1024(value/mib):
		return "MiB", mib
	}
	return "GiB", gib
}

// errorDetails renders the details worth showing below the ERROR line.
func errorDetails(err *errs.Error) []string {
	details, message := err.Details, err.Message
	var meta []string
	if current, ok := details["current_sha256"]; ok {
		if current == nil {
			current = "missing"
		}
		meta = append(meta, "current_sha256="+text(current))
	}
	var fields []string
	switch list := details["fields"].(type) { // Local errors carry []string, daemon errors []any.
	case []string:
		fields = list
	case []any:
		for _, field := range list {
			fields = append(fields, text(field))
		}
	}
	if len(fields) > 0 {
		meta = append(meta, "fields="+strings.Join(fields, ","))
	}
	addNew := func(name string) {
		if value, _ := details[name].(string); value != "" && !strings.Contains(message, value) {
			meta = append(meta, name+"="+value)
		}
	}
	addNew("path")
	addNew("cwd")
	switch err.ErrorCode {
	case errs.ConnectionFailed, errs.AuthFailed, errs.HostKeyFailed, errs.Timeout:
		addNew("target")
	}
	if state, _ := details["process_state"].(string); state != "" {
		meta = append(meta, "process_state="+state)
	}
	var lines []string
	if len(meta) > 0 {
		lines = append(lines, "["+strings.Join(meta, " ")+"]")
	}
	for _, stream := range []string{"stdout", "stderr"} {
		if partial, _ := details[stream].(string); partial != "" {
			lines = append(lines, "--- partial "+stream+" ---", strings.TrimRight(partial, "\r\n"))
		}
	}
	if recovery, _ := details["recovery"].(string); recovery != "" && !strings.Contains(message, recovery) {
		lines = append(lines, "Recovery: "+recovery)
	}
	return lines
}
