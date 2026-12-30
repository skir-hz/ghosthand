package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

// newRemoteHarness runs a daemon with real sessions whose project is on an in-process SSH server. exec
// answers all commands.
func newRemoteHarness(t *testing.T, exec func(cmd *sshtest.Command) int) (*harness, *sshtest.Server) {
	server := sshtest.Start(t)
	server.Exec = exec
	server.FS.File("/srv/app/a.txt", "one\ntwo\n")
	server.FS.File("/srv/app/sub/b.txt", "three\n")
	h := newHarness(t, func(d *Daemon) { d.pool.factory = newProjectSession })
	writeFile(t, filepath.Join(h.project, ".ghosthand.env"), server.DotEnv("/srv/app"))
	return h, server
}

func TestReadOnlyActionsOverSSH(t *testing.T) {
	h, server := newRemoteHarness(t, func(cmd *sshtest.Command) int {
		output := "GH_USER=dev\nGH_GROUP=\n" + strings.Repeat("0", 64) + "  -\n"
		switch {
		case strings.Contains(cmd.Line, "root_exists="):
			output = ""
			for _, key := range []string{"hostname", "user", "uid", "gid", "os_pretty", "kernel", "shell", "root_exists",
				"root_writable", "tool_rg", "tool_git", "tool_grep", "tool_python3", "tool_sudo"} {
				output += key + "=1\x00"
			}
		case strings.Contains(cmd.Line, "GHOSTHAND_PATTERN"):
			if !cmd.Handshake() {
				return 125
			}
			output = "a.txt\x001:one\n"
		}
		_, _ = io.WriteString(cmd.Stdout, output)
		return 0
	})
	for _, tc := range []struct {
		action string
		params obj
		want   string // Part of the result.
	}{
		{"info", obj{}, `"transport":"ssh"`},
		{"ls", obj{}, `"entries":[{"path":"sub","type":"directory","size":0},{"path":"a.txt","type":"file","size":8}]`},
		{"stat", obj{"rel_path": "a.txt", "include_sha256": true}, `"user":"dev","group":null`},
		{"search", obj{"pattern": "one", "paths": []string{"a.txt"}}, `"matches":[{"path":"a.txt","line":1,"text":"one"}]`},
		{"read", obj{"rel_path": "a.txt", "start_line": 2, "end_line": 2}, `"content":"two\n"`},
		{"read", obj{"rel_path": "a.txt", "tail_lines": 1}, `"byte_offset":4`},
		{"read_files", obj{"files": []obj{{"path": "a.txt", "start_line": 2}, {"path": "gone"}}, "max_chars": 100}, `"succeeded":1,"failed":1`},
	} {
		got := h.request(tc.action, tc.params, nil)
		var envelope struct {
			RequestID string `json:"request_id"`
			Target    string
			Path      string
		}
		_ = json.Unmarshal(got.Result, &envelope)
		if got.code() != "" || !strings.Contains(string(got.Result), tc.want) || len(envelope.RequestID) != 12 ||
			!strings.HasPrefix(envelope.Target, "dev@127.0.0.1") || !strings.HasPrefix(envelope.Path, "/srv/app") {
			t.Errorf("%s %v: %q, %s", tc.action, tc.params, got.code(), got.Result)
		}
	}
	got := h.request("read", obj{"rel_path": "gone"}, nil)
	if got.code() != errs.PathNotFound || got.Error.Details["path"] != "/srv/app/gone" || got.Error.Details["request_id"] == nil {
		t.Errorf("missing file: %+v", got.Error)
	}
	if server.Accepted() != 1 {
		t.Errorf("%d connections, want a shared one", server.Accepted())
	}
	for action, params := range validParams {
		var want string
		switch action {
		case "info", "ls", "stat", "search", "read", "read_files", "write", "patch", "push", "pull",
			"exec", "job_start", "job_list", "job_prune":
			continue
		case "output":
			want = errs.OutputNotFound
		case "job_status", "job_kill", "sync": // Invalid job ID or local directory.
			want = errs.InvalidArgument
		case "sudo":
			want = errs.SudoDisabled
		}
		if got := h.request(action, params, nil); got.code() != want {
			t.Errorf("%s: %q, want %s", action, got.code(), want)
		}
	}
}

func TestRemoteSessionLifecycle(t *testing.T) {
	h, server := newRemoteHarness(t, nil)
	wantStatus := func(when string, connected bool) {
		t.Helper()
		eventually(t, when, func() bool {
			sessions := h.status().Sessions
			return len(sessions) == 1 && sessions[0].Connected == connected
		})
	}
	// Reading old output needs a session but no connection.
	h.request("output", validParams["output"], nil)
	if wantStatus("an unused session", false); server.Accepted() != 0 {
		t.Fatal("creating a session connected")
	}
	list := func(when string, connections int) {
		t.Helper()
		if got := h.request("ls", obj{}, nil); got.code() != "" || server.Accepted() != connections {
			t.Errorf("%s: %q after %d connections, want %d", when, got.code(), server.Accepted(), connections)
		}
		wantStatus(when, true)
	}
	list("first use", 1)
	server.Drop()
	wantStatus("a lost connection", false)
	list("reconnect", 2)
	if got := h.request("daemon.reload", nil, nil); got.code() != "" {
		t.Errorf("reload: %+v", got.Error)
	}
	list("after a reload", 3)
	writeFile(t, filepath.Join(h.project, ".ghosthand.env"), server.DotEnv("/srv/app/sub"))
	list("after an edit", 4)
	if got := h.request("ls", obj{}, nil); !strings.Contains(string(got.Result), `"path":"b.txt"`) {
		t.Errorf("the new root is not used: %s", got.Result)
	}
}

func TestDisconnectCancelsRemoteCommand(t *testing.T) {
	started, ended := make(chan struct{}), make(chan struct{})
	h, server := newRemoteHarness(t, func(cmd *sshtest.Command) int {
		started <- struct{}{}
		<-cmd.Closed
		ended <- struct{}{}
		return sshtest.NoStatus
	})
	c := h.start("info", obj{}, nil)
	<-started
	_ = c.conn.Close()
	<-ended // The channel was closed without waiting for the command.
	eventually(t, "the request to end", func() bool { return h.status().ActiveRequests == 0 })
	if got := h.request("ls", obj{}, nil); got.code() != "" || server.Accepted() != 1 {
		t.Errorf("the connection must stay usable: %q, %d connections", got.code(), server.Accepted())
	}
}

func TestFileChangesOverSSH(t *testing.T) {
	h, server := newRemoteHarness(t, func(*sshtest.Command) int { return 1 })
	local := t.TempDir()
	source, dest := filepath.Join(local, "source"), filepath.Join(local, "dest")
	content := strings.Repeat("0123456789abcdef", 100_000)
	writeFile(t, source, content)
	digest := func(text string) string {
		sum := sha256.Sum256([]byte(text))
		return hex.EncodeToString(sum[:])
	}
	remote := func(name string) string {
		if node := server.FS.Get("/srv/app/" + name); node != nil {
			return string(node.Data)
		}
		return "(missing)"
	}
	for _, tc := range []struct {
		action string
		params obj
		want   string // Start of the result, or an error code.
	}{
		{"write", obj{"rel_path": "new/c.txt", "content": "1\n"}, `{"bytes_written":2,"sha256":"` + digest("1\n") + `","atomic_method":"rename","request_id":"`},
		{"write", obj{"rel_path": "new/c.txt", "content": "2\n", "create_only": true}, errs.TargetExists},
		{"write", obj{"rel_path": "new/c.txt", "content": "2\n", "expected_sha256": digest("2\n")}, errs.SHA256Conflict},
		{"write", obj{"rel_path": "new/c.txt", "content": "2\n", "expected_sha256": digest("1\n")}, `{"bytes_written":2,"sha256":"` + digest("2\n") + `","atomic_method":"posix_rename",`},
		{"patch", obj{"rel_path": "a.txt", "edits": []obj{{"old_text": "one", "new_text": "<1>"}}, "expected_sha256": digest("one\ntwo\n")},
			`{"bytes_written":8,"sha256":"` + digest("<1>\ntwo\n") + `","atomic_method":"posix_rename","diff":"--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-one\n+<1>\n","diff_truncated":false,"request_id":"`},
		{"patch", obj{"rel_path": "a.txt", "edits": []obj{{"old_text": "one", "new_text": "1"}}, "expected_sha256": digest("<1>\ntwo\n")}, errs.PatchMatchFailed},
		{"push", obj{"local_path": source, "rel_path": "big", "mode": 0o600}, `{"local_path":` + pytext.JSONString(source) + `,"bytes_transferred":1600000,"sha256":"` + digest(content) + `","atomic_method":"rename",`},
		{"push", obj{"local_path": source, "rel_path": "big", "create_only": true}, errs.TargetExists},
		{"pull", obj{"rel_path": "big", "local_path": dest}, `{"local_path":` + pytext.JSONString(dest) + `,"bytes_transferred":1600000,"sha256":"` + digest(content) + `","request_id":"`},
		{"pull", obj{"rel_path": "a.txt", "local_path": dest}, errs.TargetExists},
		{"pull", obj{"rel_path": "a.txt", "local_path": dest, "force": true}, `{"local_path":` + pytext.JSONString(dest) + `,"bytes_transferred":8,`},
	} {
		got := h.request(tc.action, tc.params, nil) // Without opting in, there must be no events.
		if got.Event != "" || got.code() != tc.want && !(got.code() == "" && strings.HasPrefix(string(got.Result), tc.want)) {
			t.Errorf("%s %v: %q, %s\nwant %s", tc.action, tc.params["rel_path"], got.code(), got.Result, tc.want)
		}
		if got.code() != "" && (got.Error.Details["request_id"] == nil || got.Error.Details["path"] == nil) {
			t.Errorf("%s: %+v", tc.action, got.Error)
		}
	}
	pulled, _ := os.ReadFile(dest)
	if remote("new/c.txt") != "2\n" || remote("a.txt") != "<1>\ntwo\n" || remote("big") != content || string(pulled) != "<1>\ntwo\n" {
		t.Errorf("c.txt %q, a.txt %q, pulled %q", remote("new/c.txt"), remote("a.txt"), pulled)
	}
	if mode := server.FS.Get("/srv/app/big").Mode; mode != 0o600 {
		t.Errorf("mode %v", mode)
	}
}

func TestTransferEventsOverIPC(t *testing.T) {
	h, server := newRemoteHarness(t, nil)
	source := filepath.Join(t.TempDir(), "source")
	writeFile(t, source, strings.Repeat("x", 1_000_000))
	server.FS.File("/srv/app/slow", strings.Repeat("y", 1_000_000))
	var once sync.Once
	server.FS.OnRead = func(string, int64) error {
		once.Do(func() { time.Sleep(1600 * time.Millisecond) }) // More than the interval between two events.
		return nil
	}
	for action, tc := range map[string]struct {
		params obj
		events int
	}{
		"push": {obj{"local_path": source, "rel_path": "x"}, 1},
		"pull": {obj{"rel_path": "slow", "local_path": source + "2"}, 2},
	} {
		c := h.start(action, tc.params, obj{"events": true})
		count := 0
		for {
			_ = c.conn.SetReadDeadline(time.Now().Add(testTimeout))
			line, err := c.reader.ReadBytes('\n')
			if err != nil {
				t.Fatal(err)
			}
			var event struct {
				OK          *bool
				Event, Op   string
				Transferred int64  `json:"bytes_transferred"`
				Total       *int64 `json:"total_bytes"`
				Elapsed     *int64 `json:"elapsed_ms"`
				Final       bool
			}
			if err := json.Unmarshal(line, &event); err != nil {
				t.Fatal(err)
			}
			if event.OK != nil {
				if !*event.OK {
					t.Errorf("%s: %s", action, line)
				}
				break
			}
			count++
			if final := count == tc.events; event.Event != "transfer_progress" || event.Op != action || event.Total == nil || *event.Total != 1_000_000 ||
				event.Elapsed == nil || event.Final != final || final && event.Transferred != 1_000_000 || event.Transferred == 0 {
				t.Errorf("%s, event %d: %s", action, count, line)
			}
		}
		if count != tc.events {
			t.Errorf("%s: %d events, want %d", action, count, tc.events)
		}
	}
}

// TestDisconnectDuringFileChange checks that only a pull ends when nobody waits for it anymore.
func TestDisconnectDuringFileChange(t *testing.T) {
	h, server := newRemoteHarness(t, nil)
	local := t.TempDir()
	source := filepath.Join(local, "source")
	writeFile(t, source, "new")
	started := make(chan struct{}, 100)
	var gate atomic.Pointer[chan struct{}] // Holds up requests to the server if set.
	hold := func() (release func()) {
		for len(started) > 0 {
			<-started // Left over from before.
		}
		current := make(chan struct{})
		gate.Store(&current)
		return func() { gate.Store(nil); close(current) }
	}
	block := func() {
		if current := gate.Load(); current != nil {
			started <- struct{}{}
			<-*current
		}
	}
	server.FS.OnRead = func(string, int64) error { block(); return nil }
	server.FS.OnChange = func(kind, _ string) error {
		if kind == sshtest.Write {
			block()
		}
		return nil
	}
	release := hold()

	pull := h.start("pull", obj{"rel_path": "a.txt", "local_path": filepath.Join(local, "in", "a.txt")}, nil)
	<-started
	_ = pull.conn.Close()
	eventually(t, "the pull to end", func() bool { return h.status().ActiveRequests == 0 }) // The server still blocks.
	if left, _ := os.ReadDir(filepath.Join(local, "in")); len(left) != 0 {
		t.Errorf("%v is left", left)
	}
	release()

	sum := sha256.Sum256([]byte("one\ntwo\n"))
	for action, params := range map[string]obj{
		"write": {"rel_path": "write", "content": "new"},
		"push":  {"rel_path": "push", "local_path": source},
		"patch": {"rel_path": "a.txt", "edits": []obj{{"old_text": "one\ntwo\n", "new_text": "new"}}, "expected_sha256": hex.EncodeToString(sum[:])},
	} {
		release := hold()
		c := h.start(action, params, nil)
		<-started
		_ = c.conn.Close()
		time.Sleep(50 * time.Millisecond) // Enough to notice the disconnect.
		if h.status().ActiveRequests != 1 {
			t.Errorf("%s ended early", action)
		}
		release()
		eventually(t, action+" to end", func() bool { return h.status().ActiveRequests == 0 })
		if node := server.FS.Get("/srv/app/" + params["rel_path"].(string)); node == nil || string(node.Data) != "new" {
			t.Errorf("%s was not completed: %+v", action, node)
		}
	}
}

const testJobID = "0123456789abcdef0123456789abcdef"

func TestCommandsAndJobsOverSSH(t *testing.T) {
	var stdin string
	h, server := newRemoteHarness(t, func(cmd *sshtest.Command) int {
		if !strings.Contains(cmd.Line, "GH_JOB_ERR") {
			if !cmd.Handshake() {
				return 125
			}
			_, _ = io.WriteString(cmd.Stdout, strings.Repeat("line\n", 1000))
			return 4
		}
		data, _ := io.ReadAll(cmd.Stdin)
		stdin = string(data[bytes.LastIndexByte(data, '\n')+1:])
		answer := `{"state":"running","exit_code":null,"duration_ms":null,"log_path":"/log","log_size":6}`
		switch {
		case strings.Contains(stdin, `"action":"list"`):
			answer = `{"jobs":[],"truncated":false,"total_jobs":0}`
		case strings.Contains(stdin, `"action":"prune"`):
			answer = `{"pruned_job_ids":[],"pruned_count":0,"kept_count":0,"running_count":1,"freed_bytes":0}`
		}
		_, _ = io.WriteString(cmd.Stdout, answer)
		return 0
	})
	server.FS.File("/log", "a\nb\nc\n")
	var executed struct {
		OutputID string `json:"output_id"`
	}
	for _, tc := range []struct {
		action string
		params obj
		want   []string // Parts of the result.
		sent   []string // Parts of the request to the job helper.
	}{
		{"exec", obj{"command": "make", "cwd": "sub", "timeout": 5, "max_output_chars": 200, "merge_stderr": true},
			[]string{`{"exit_code":4,"stdout":"line\n`, `"output_limit":200,`, `"cwd":"/srv/app/sub"}`}, nil},
		{"output", obj{"offset": 5, "length": 6}, []string{`"stream":"stdout","offset":5,"content":"line\n","next_offset":10,`, `"page_limit":6`}, nil},
		{"output", obj{"omitted_only": true}, []string{`"omitted_only":true`}, nil},
		{"output", obj{"stream": "stderr"}, []string{`"stream":"stderr"`, `"content":"",`}, nil},
		{"job_start", obj{"command": "make", "cwd": "sub"}, []string{`"state":"running"`, `"cwd":"/srv/app/sub"`}, []string{`"command":"make","cwd":"/srv/app/sub"`}},
		{"job_status", obj{"job_id": testJobID, "offset": 2, "length": 3}, []string{`"content":"b\n","offset":2,"next_offset":4,`, `"page_limit":3`}, nil},
		{"job_status", obj{"job_id": testJobID, "tail_lines": 2}, []string{`"content":"b\nc\n","offset":2,`}, nil},
		{"job_kill", obj{"job_id": testJobID}, []string{`"state":"running"`}, []string{`"action":"kill","job_id":"` + testJobID}},
		{"job_list", obj{"max_results": 7, "state": "finished"}, []string{`"cwd":"/srv/app","jobs":[],`}, []string{`"max_results":7,"root":"/srv/app","state":"finished"`}},
		{"job_prune", obj{"keep": 0, "older_than_days": 1.5}, []string{`"pruned_job_ids":[],`}, []string{`"keep":0,"older_than_days":1.5,"prune_all":false`}},
		{"job_prune", obj{"older_than_days": 7}, nil, []string{`"keep":null,"older_than_days":7,`}},
		{"job_prune", obj{"prune_all": true}, nil, []string{`"keep":null,"older_than_days":null,"prune_all":true`}},
	} {
		if tc.action == "output" {
			tc.params["output_id"] = executed.OutputID
		}
		got := h.request(tc.action, tc.params, nil)
		if tc.action == "exec" {
			_ = json.Unmarshal(got.Result, &executed)
		}
		if got.code() != "" || !strings.Contains(string(got.Result), `"target":"dev@127.0.0.1`) {
			t.Errorf("%s: %+v", tc.action, got.Error)
		}
		for _, want := range tc.want {
			if !strings.Contains(string(got.Result), want) {
				t.Errorf("%s %v: no %s in %s", tc.action, tc.params, want, got.Result)
			}
		}
		for _, want := range tc.sent {
			if !strings.Contains(stdin, want) {
				t.Errorf("%s %v: no %s in %s", tc.action, tc.params, want, stdin)
			}
		}
	}
	connections := server.Accepted()
	if got := h.request("daemon.reload", nil, nil); got.code() != "" {
		t.Fatal(got.Error)
	}
	got := h.request("output", obj{"output_id": executed.OutputID}, nil)
	if got.code() != "" || server.Accepted() != connections {
		t.Errorf("a new session must find the output on disk: %+v, %d connections", got.Error, server.Accepted())
	}
}

// TestDisconnectDuringCommand checks which commands end on the target when nobody waits for them anymore.
func TestDisconnectDuringCommand(t *testing.T) {
	started, release, groupEnded := make(chan struct{}, 10), make(chan struct{}), make(chan struct{}, 1)
	var completed atomic.Int32
	h, _ := newRemoteHarness(t, func(cmd *sshtest.Command) int {
		switch {
		case strings.Contains(cmd.Line, "GH_JOB_ERR"):
			_, _ = io.Copy(io.Discard, cmd.Stdin)
		case strings.Contains(cmd.Line, "4321"):
			groupEnded <- struct{}{}
			return 0
		case !cmd.Handshake():
			return 125
		}
		started <- struct{}{}
		select {
		case <-cmd.Closed:
			return sshtest.NoStatus
		case <-release:
			completed.Add(1)
			_, _ = io.WriteString(cmd.Stdout, "{}")
			return 0
		}
	})
	disconnect := func(action string, params obj) {
		c := h.start(action, params, nil)
		<-started
		_ = c.conn.Close()
	}
	for _, action := range []string{"exec", "job_status", "job_list"} {
		params := validParams[action]
		if action == "job_status" {
			params = obj{"job_id": testJobID}
		}
		disconnect(action, params)
		if action == "exec" {
			select {
			case <-groupEnded:
			case <-time.After(testTimeout):
				t.Fatal("the process group was not ended")
			}
		}
		eventually(t, action+" to be cancelled", func() bool { return h.status().ActiveRequests == 0 })
	}
	disconnect("job_start", obj{"command": "make"})
	disconnect("job_kill", obj{"job_id": testJobID})
	disconnect("job_prune", obj{})
	time.Sleep(100 * time.Millisecond) // Enough to notice the disconnects.
	if active := h.status().ActiveRequests; active != 3 {
		t.Errorf("%d requests are still running, want 3", active)
	}
	close(release)
	eventually(t, "the job requests to end", func() bool { return h.status().ActiveRequests == 0 })
	if completed.Load() != 3 {
		t.Errorf("%d helpers completed, want 3", completed.Load())
	}
}

func TestSyncOverIPC(t *testing.T) {
	h, server := newRemoteHarness(t, func(*sshtest.Command) int { return 1 })
	local := t.TempDir()
	writeFile(t, filepath.Join(local, "new"), "new")
	writeFile(t, filepath.Join(local, "skip.map"), "x")
	server.FS.File("/srv/app/dist/old", "x")
	params := obj{"local_dir": local, "rel_path": "dist", "delete": true, "dry_run": true, "excludes": []string{"*.map"}, "mode": 0o600, "concurrency": 2}
	const lists = `,"created":["new"],"updated":[],"deleted":["old"],"deleted_dirs":[],"unchanged_count":0,"skipped_symlinks":0,`
	got := h.request("sync", params, nil)
	if got.code() != "" || !strings.Contains(string(got.Result), `"dry_run":true,"delete":true`+lists+`"bytes_transferred":0,"files_transferred":0,"transfer_mode":"none"`) {
		t.Fatalf("dry run: %+v, %s", got.Error, got.Result)
	}
	if len(server.FS.Changes()) != 0 {
		t.Errorf("a dry run changed %q", server.FS.Changes())
	}
	params["dry_run"] = false
	got = h.request("sync", params, nil)
	if got.code() != "" || !strings.Contains(string(got.Result), `"dry_run":false,"delete":true`+lists+`"bytes_transferred":3,"files_transferred":1,"transfer_mode":"sftp"`) {
		t.Fatalf("sync: %+v, %s", got.Error, got.Result)
	}
	if node := server.FS.Get("/srv/app/dist/new"); node == nil || node.Mode != 0o600 || server.FS.Get("/srv/app/dist/old") != nil {
		t.Errorf("%+v", node)
	}
	params["chown"] = "www"
	if got = h.request("sync", params, nil); got.code() != errs.IOError || got.Error.Details["path"] != "/srv/app/dist" {
		t.Errorf("the owner is not used: %+v", got.Error)
	}
}

// TestDisconnectDuringSync checks that only a dry run ends when nobody waits for it anymore.
func TestDisconnectDuringSync(t *testing.T) {
	started, release, closed := make(chan struct{}, 10), make(chan struct{}), make(chan struct{}, 10)
	var manifests atomic.Int32
	h, server := newRemoteHarness(t, func(cmd *sshtest.Command) int {
		if strings.Contains(cmd.Line, "zlib") {
			return 127 // Continue with SFTP.
		}
		manifests.Add(1)
		started <- struct{}{}
		select {
		case <-cmd.Closed:
			closed <- struct{}{}
			return sshtest.NoStatus
		case <-release:
			return 1
		}
	})
	local := t.TempDir()
	writeFile(t, filepath.Join(local, "a"), "a")
	writeFile(t, filepath.Join(local, "b"), "b")
	server.FS.File("/srv/app/dist/old", "x")
	params := obj{"local_dir": local, "rel_path": "dist", "delete": true, "dry_run": true}

	c := h.start("sync", params, nil)
	<-started
	_ = c.conn.Close()
	select {
	case <-closed: // The helper does not go on either.
	case <-time.After(testTimeout):
		t.Fatal("the dry run was not canceled")
	}
	eventually(t, "the dry run to end", func() bool { return h.status().ActiveRequests == 0 })
	if len(server.FS.Changes()) != 0 || manifests.Load() != 1 {
		t.Errorf("%q, %d attempts", server.FS.Changes(), manifests.Load())
	}

	params["dry_run"] = false
	c = h.start("sync", params, nil)
	<-started
	_ = c.conn.Close()
	time.Sleep(100 * time.Millisecond) // Enough to notice the disconnect.
	if h.status().ActiveRequests != 1 || len(closed) != 0 {
		t.Error("the sync ended early")
	}
	close(release)
	eventually(t, "the sync to end", func() bool { return h.status().ActiveRequests == 0 })
	if server.FS.Get("/srv/app/dist/a") == nil || server.FS.Get("/srv/app/dist/b") == nil || server.FS.Get("/srv/app/dist/old") != nil {
		t.Errorf("the sync was not completed: %q", server.FS.Changes())
	}
	if manifests.Load() != 2 || server.Accepted() != 1 {
		t.Errorf("%d attempts on %d connections", manifests.Load(), server.Accepted())
	}
}
