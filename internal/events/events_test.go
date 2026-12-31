package events

import (
	"context"
	"reflect"
	"testing"
)

func TestEventPayloads(t *testing.T) {
	var got []map[string]any
	ctx := WithSink(context.Background(), func(event map[string]any) { got = append(got, event) })
	total := int64(10)
	EmitSudoApprovalWaiting(ctx, 60)
	EmitSudoApproved(ctx)
	EmitSudoProgress(ctx, SudoActivity{ElapsedMS: 5000, IdleMS: 5000})
	EmitSudoProgress(ctx, SudoActivity{ElapsedMS: 15000, IdleMS: 20, OutputBytes: 7, LastLine: "a"})
	EmitProgress(ctx, Progress{Op: "pull", BytesTransferred: 5, ElapsedMS: 7})
	EmitProgress(ctx, Progress{Op: "sync", BytesTransferred: 5, TotalBytes: &total, Files: &SyncFiles{Done: 1, Total: 2, Current: "a"}})
	EmitProgress(ctx, Progress{Op: "sync", BytesTransferred: 10, TotalBytes: &total, Files: &SyncFiles{Done: 2, Total: 2}, Final: true})
	want := []map[string]any{
		{"event": "sudo_approval_waiting", "timeout_seconds": 60},
		{"event": "sudo_approved"},
		{"event": "sudo_progress", "elapsed_ms": int64(5000), "idle_ms": int64(5000), "output_bytes": int64(0)},
		{"event": "sudo_progress", "elapsed_ms": int64(15000), "idle_ms": int64(20), "output_bytes": int64(7), "last_line": "a"},
		{"event": "transfer_progress", "op": "pull", "bytes_transferred": int64(5), "total_bytes": nil, "elapsed_ms": int64(7)},
		{"event": "transfer_progress", "op": "sync", "bytes_transferred": int64(5), "total_bytes": int64(10), "elapsed_ms": int64(0),
			"files_done": 1, "files_total": 2, "current_file": "a"},
		{"event": "transfer_progress", "op": "sync", "bytes_transferred": int64(10), "total_bytes": int64(10), "elapsed_ms": int64(0),
			"files_done": 2, "files_total": 2, "final": true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

func TestEmitWithoutSink(t *testing.T) {
	EmitSudoApproved(context.Background())
	outer := WithSink(context.Background(), func(map[string]any) { t.Error("a nil sink must disable events") })
	EmitSudoApproved(WithSink(outer, nil))
}
