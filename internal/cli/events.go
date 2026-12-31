package cli

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"

	"github.com/skir-hz/ghosthand/internal/events"
)

func (a *app) printSudoEvent(event map[string]any) {
	switch event["event"] {
	case events.SudoApprovalWaiting:
		if timeout, ok := intOf(event["timeout_seconds"]); ok && timeout > 0 {
			a.eprintf("[ghosthand] waiting for Windows sudo approval (timeout %ds)...\n", timeout)
		} else {
			a.eprintf("[ghosthand] waiting for Windows sudo approval...\n")
		}
	case events.SudoApproved:
		a.eprintf("[ghosthand] sudo approved; running remote command...\n")
	case events.SudoProgress:
		a.eprintf("[ghosthand] sudo running%s\n", sudoProgress(event))
	}
}

// sudoIdleMS is how long a command must have been silent for a heartbeat to mention it.
const sudoIdleMS = 10_000

// sudoProgress describes a sudo_progress event in one line. It leaves out what is missing or malformed.
func sudoProgress(event map[string]any) string {
	line := ""
	if elapsed, ok := intOf(event["elapsed_ms"]); ok && elapsed >= 0 {
		line = " " + wholeSeconds(elapsed)
	}
	size, sized := intOf(event["output_bytes"])
	if sized && size == 0 {
		return line + ", no output yet"
	}
	if sized && size > 0 {
		line += ", " + sizePart(size, 0) + " output"
	}
	if idle, ok := intOf(event["idle_ms"]); ok && idle >= sudoIdleMS {
		line += ", no output for " + wholeSeconds(idle)
	}
	if last, _ := event["last_line"].(string); last != "" {
		line += "; last: " + sanitize(last)
	}
	return line
}

// wholeSeconds is formatDuration without fractions, which would only be noise in a heartbeat.
func wholeSeconds(ms int64) string {
	if ms < 60_000 {
		return fmt.Sprintf("%ds", ms/1000)
	}
	return formatDuration(json.Number(strconv.FormatInt(ms, 10)))
}

const (
	progressMinElapsedMS = 2000
	progressMinBytes     = 5 * mib
)

// progress flags of pull, push, and sync.
type progressFlags struct{ always, never bool }

// transferEvents returns the stderr progress printer, or nil when progress is off so the daemon does
// not stream events at all. Without --progress, short transfers stay silent.
func (a *app) transferEvents(flags *progressFlags) func(map[string]any) {
	if a.json || flags.never {
		return nil
	}
	shown, lastKey := false, ""
	return func(event map[string]any) {
		if event["event"] != events.TransferProgress {
			return
		}
		transferred, ok := intOf(event["bytes_transferred"])
		if !ok || transferred < 0 {
			return
		}
		total, hasTotal := intOf(event["total_bytes"])
		hasTotal = hasTotal && total >= 0
		elapsed, _ := floatOf(event["elapsed_ms"])
		elapsed = max(0, elapsed)
		final := event["final"] == true
		if !flags.always {
			if final && !shown {
				return // A closing 100% line only makes sense after an earlier heartbeat.
			}
			if !final && elapsed < progressMinElapsedMS && (!hasTotal || total < progressMinBytes) {
				return
			}
		}
		op := "transfer"
		if truthy(event["op"]) {
			op = text(event["op"])
		}
		files := ""
		if op == "sync" {
			done, doneOK := intOf(event["files_done"])
			count, countOK := intOf(event["files_total"])
			if doneOK && countOK {
				files = fmt.Sprintf("%d/%d files, ", done, count)
			}
		}
		key := fmt.Sprint(op, files, transferred, total, hasTotal)
		if final && shown && key == lastKey {
			return
		}
		a.eprintf("[ghosthand] %s: %s%s%s\n", op, files, sizePart(transferred, total), speedPart(transferred, elapsed))
		shown, lastKey = true, key
	}
}

// sizePart shows progress in one shared unit; a non-positive total means the size is unknown.
func sizePart(transferred, total int64) string {
	if total <= 0 {
		unit, divisor := iecUnit(float64(transferred))
		if divisor == 1 {
			return fmt.Sprintf("%d B", transferred)
		}
		return fmt.Sprintf("%.1f %s", float64(transferred)/divisor, unit)
	}
	percent := min(100, int(math.RoundToEven(float64(transferred)*100/float64(total))))
	unit, divisor := iecUnit(float64(total))
	if divisor == 1 {
		return fmt.Sprintf("%d/%d B (%d%%)", transferred, total, percent)
	}
	return fmt.Sprintf("%.1f/%.1f %s (%d%%)", float64(transferred)/divisor, float64(total)/divisor, unit, percent)
}

func speedPart(transferred int64, elapsedMS float64) string {
	if elapsedMS <= 0 || transferred <= 0 {
		return ""
	}
	rate := float64(transferred) / (elapsedMS / 1000)
	unit, divisor := iecUnit(rate)
	if divisor == 1 {
		return fmt.Sprintf(" %.0f B/s", rate)
	}
	return fmt.Sprintf(" %.1f %s/s", rate/divisor, unit)
}
