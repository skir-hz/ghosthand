package daemon

import (
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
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
		want := errs.NotImplemented
		switch action {
		case "info", "ls", "stat", "search", "read", "read_files":
			continue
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
	// An action that is not implemented creates the session, which must not connect by itself.
	h.request("write", validParams["write"], nil)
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
