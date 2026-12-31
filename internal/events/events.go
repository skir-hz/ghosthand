// Package events carries a per-request streaming callback for progress and sudo lifecycle notices.
package events

import "context"

// Callback receives one event frame. The payload always has a string "event" key and never an "ok" key.
type Callback func(map[string]any)

type sinkKey struct{}

// WithSink binds cb to the returned context; a nil cb disables events below this context.
func WithSink(ctx context.Context, cb Callback) context.Context {
	return context.WithValue(ctx, sinkKey{}, cb)
}

// SinkFrom returns the active callback, or nil when events are disabled.
func SinkFrom(ctx context.Context) Callback {
	cb, _ := ctx.Value(sinkKey{}).(Callback)
	return cb
}

// Emit sends payload to the active callback and is a no-op without one.
func Emit(ctx context.Context, payload map[string]any) {
	if cb := SinkFrom(ctx); cb != nil {
		cb(payload)
	}
}

// Event names used on the wire.
const (
	SudoApprovalWaiting = "sudo_approval_waiting"
	SudoApproved        = "sudo_approved"
	SudoProgress        = "sudo_progress"
	TransferProgress    = "transfer_progress"
)

// EmitSudoApprovalWaiting reports that the desktop approval dialog is open.
func EmitSudoApprovalWaiting(ctx context.Context, timeoutSeconds int) {
	Emit(ctx, map[string]any{"event": SudoApprovalWaiting, "timeout_seconds": timeoutSeconds})
}

// EmitSudoApproved reports that the user approved the reviewed command.
func EmitSudoApproved(ctx context.Context) {
	Emit(ctx, map[string]any{"event": SudoApproved})
}

// SudoActivity is one sudo_progress frame: what is known about an approved command that is still running.
type SudoActivity struct {
	ElapsedMS int64 // Since the command was released.
	IdleMS    int64 // Since the last output, or ElapsedMS if there was none.
	// OutputBytes counts stdout and stderr as received, before any filtering.
	OutputBytes int64
	// LastLine is redacted, printable text; the key is omitted if it is empty.
	LastLine string
}

// EmitSudoProgress sends a sudo_progress frame.
func EmitSudoProgress(ctx context.Context, a SudoActivity) {
	payload := map[string]any{
		"event": SudoProgress, "elapsed_ms": a.ElapsedMS, "idle_ms": a.IdleMS, "output_bytes": a.OutputBytes,
	}
	if a.LastLine != "" {
		payload["last_line"] = a.LastLine
	}
	Emit(ctx, payload)
}

// SyncFiles holds the file counters that only sync progress frames carry.
type SyncFiles struct {
	Done, Total int
	// Current is the path being transferred; the final frame leaves it empty and omits the key.
	Current string
}

// Progress is one transfer_progress frame for pull, push, or sync.
type Progress struct {
	Op               string
	BytesTransferred int64
	// TotalBytes is nil when the size is unknown and is then sent as null.
	TotalBytes *int64
	ElapsedMS  int64
	Files      *SyncFiles
	Final      bool
}

// EmitProgress sends a transfer_progress frame.
func EmitProgress(ctx context.Context, p Progress) {
	payload := map[string]any{
		"event":             TransferProgress,
		"op":                p.Op,
		"bytes_transferred": p.BytesTransferred,
		"total_bytes":       nil,
		"elapsed_ms":        p.ElapsedMS,
	}
	if p.TotalBytes != nil {
		payload["total_bytes"] = *p.TotalBytes
	}
	if p.Files != nil {
		payload["files_done"] = p.Files.Done
		payload["files_total"] = p.Files.Total
		if p.Files.Current != "" {
			payload["current_file"] = p.Files.Current
		}
	}
	if p.Final {
		payload["final"] = true
	}
	Emit(ctx, payload)
}
