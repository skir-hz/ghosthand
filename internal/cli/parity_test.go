package cli

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/ipc"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/cli_requests.json from the Python CLI")

const goldenRequests = "testdata/cli_requests.json"

// recorded is one request as the daemon saw it, without the token and protocol fields.
type recorded struct {
	Action     string         `json:"action"`
	Params     map[string]any `json:"params"`
	ProjectDir string         `json:"project_dir,omitempty"`
	EnvFile    string         `json:"env_file,omitempty"`
	Events     bool           `json:"events,omitempty"`
}

// contract is what both CLIs must agree on for one command line.
type contract struct {
	Exit     int        `json:"exit"`
	Requests []recorded `json:"requests"`
}

// fakeDaemon answers every request with a canned reply while holding a real daemon.lock.
type fakeDaemon struct {
	mu       sync.Mutex
	requests []recorded
	bad      []string
}

func startFakeDaemon(t *testing.T, stateDir string, c parityCase) *fakeDaemon {
	t.Helper()
	const token = "fake-token"
	lock, err := ipc.TryLock(filepath.Join(stateDir, ipc.LockFile))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	state, _ := json.Marshal(ipc.State{
		PID: os.Getpid(), Port: listener.Addr().(*net.TCPAddr).Port, Token: token, StartedAt: 1, Version: "9.9.9",
	})
	if err := os.WriteFile(filepath.Join(stateDir, ipc.StateFile), state, 0o600); err != nil {
		t.Fatal(err)
	}
	d := &fakeDaemon{}
	var handlers sync.WaitGroup
	handlers.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			handlers.Go(func() { d.serve(conn, token, c) })
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		handlers.Wait()
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	})
	return d
}

func (d *fakeDaemon) serve(conn net.Conn, token string, c parityCase) {
	defer func() { _ = conn.Close() }()
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return // Liveness probes connect without sending anything.
	}
	var request struct {
		recorded
		Token string `json:"token"`
	}
	err = json.Unmarshal(line, &request)
	d.mu.Lock()
	if err != nil || request.Token != token {
		d.bad = append(d.bad, string(line))
	}
	d.requests = append(d.requests, request.recorded)
	d.mu.Unlock()
	// Frames are single lines, while the canned payloads are written over several.
	frame := func(prefix, payload, suffix string) {
		line := bytes.NewBufferString(prefix)
		if err := json.Compact(line, []byte(payload)); err != nil {
			d.mu.Lock()
			d.bad = append(d.bad, fmt.Sprintf("canned payload for %s: %v: %q", request.Action, err, payload))
			d.mu.Unlock()
		}
		line.WriteString(suffix + "\n")
		_, _ = conn.Write(line.Bytes())
	}
	if request.Events {
		for _, event := range c.events {
			frame("", event, "")
		}
	}
	switch {
	case c.failure != "":
		frame(`{"ok":false,"error":`, c.failure, "}")
	case c.result != "":
		frame(`{"ok":true,"result":`, c.result, "}")
	default:
		frame(`{"ok":true,"result":`, cannedResults[request.Action], "}")
	}
}

const sha = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// threeDaysAgo sits half a day away from both neighbouring "Nd ago" labels, so no run can flip it.
var threeDaysAgo = fmt.Sprint(time.Now().Add(-84 * time.Hour).Unix())

var cannedResults = map[string]string{
	"info": `{"target": "dev@host:22", "transport": "ssh", "mode": "remote-workspace", "root": "/srv/app", "configured_root": "/srv/link",
		"root_exists": true, "root_writable": true, "sudo_enabled": false, "hostname": "box", "user": "dev", "uid": 1000, "os": "Linux 6.1",
		"shell": "/bin/bash", "tools": {"rg": true, "git": true, "grep": true, "python3": false, "sudo": true}, "restrict_to_root": true,
		"readonly_roots": ["/var/log", "/etc/\u001b[31mx"], "writable_roots": [], "output_limit": 12000, "hint": "install rg"}`,
	"ls": `{"entries": [{"path": "src", "type": "directory", "size": 4096}, {"path": "中文.txt", "type": "file", "size": 12},
		{"path": "sock", "type": "other", "size": null}], "truncated": true, "skipped_entries": 2}`,
	"stat": `{"path": "a\nb", "type": "file", "size": 5, "mode": "0644", "uid": 1000, "user": "dev", "gid": 1000, "group": null,
		"mtime": 1700000000.1234, "sha256": "` + sha + `", "symlink_target": "t", "target_type": "file"}`,
	"search": `{"matches": [{"path": "a.py", "line": 3, "text": "héllo <b>&"}], "truncated": true, "output_truncated": false, "exit_code": 0}`,
	"read": `{"path": "a.txt", "content": "第一行\nsecond", "start_line": 1, "end_line": 2, "total_lines": 2, "sha256": "` + sha + `",
		"eol": "lf", "content_truncated": false, "max_chars": 12000}`,
	"read_files": `{"files": [{"ok": true, "path": "a.txt", "content": "x\r\n", "start_line": 1, "end_line": 1, "total_lines": 1, "sha256": "` + sha + `",
		"eol": "crlf", "content_truncated": false}, {"ok": true, "path": "b.txt", "requested_path": "b c.txt", "content": "", "start_line": 1,
		"end_line": null, "total_lines": 9, "sha256": "` + sha + `", "eol": "lf", "content_truncated": true, "budget_exhausted": true}],
		"succeeded": 2, "failed": 0, "max_chars": 200000, "max_chars_clamped_from": 900000, "max_chars_cap": 200000}`,
	"write": `{"path": "a.txt", "bytes_written": 3, "sha256": "` + sha + `", "atomic_method": "posix-rename"}`,
	"patch": `{"path": "a.txt", "bytes_written": 3, "sha256": "` + sha + `", "atomic_method": "posix-rename", "diff": "-a\n+b", "diff_truncated": true}`,
	"pull":  `{"path": "a.bin", "local_path": "C:\\out\\a.bin", "bytes_transferred": 7, "sha256": "` + sha + `"}`,
	"push":  `{"path": "a.bin", "local_path": "C:\\in\\a.bin", "bytes_transferred": 7, "sha256": "` + sha + `", "atomic_method": "posix-rename"}`,
	"sync": `{"path": "dist", "created": ["n1", "n2"], "updated": ["u"], "deleted": ["d"], "deleted_dirs": ["old"], "unchanged_count": 12,
		"skipped_symlinks": 1, "bytes_transferred": 1572864, "duration_ms": 61500, "dry_run": false}`,
	"exec":      `{"exit_code": 0, "stdout": "输出 <ok>\n", "stderr": "警告", "duration_ms": 12, "process_state": "exited", "timed_out": false}`,
	"sudo":      `{"exit_code": 0, "stdout": "root\n", "stderr": "", "duration_ms": 12, "process_state": "exited", "timed_out": false}`,
	"output":    `{"stream": "stdout", "offset": 0, "next_offset": 5, "cached_chars": 9, "total_chars": 20, "content": "hello"}`,
	"job_start": `{"job_id": "0123456789abcdef0123456789abcdef", "state": "running", "cwd": "/srv/app"}`,
	"job_status": `{"job_id": "0123456789abcdef0123456789abcdef", "state": "finished", "exit_code": 3, "next_offset": 4, "available_chars": 4,
		"log_truncated": true, "content": "done"}`,
	"job_kill": `{"job_id": "0123456789abcdef0123456789abcdef", "state": "killed", "exit_code": null}`,
	"job_list": `{"jobs": [{"job_id": "0123456789abcdef0123456789abcdef", "state": "running", "exit_code": null, "duration_ms": 3700000,
		"log_size": 1048575, "created_at": ` + threeDaysAgo + `, "command": "sleep\n 1 ` + strings.Repeat("长", 90) + `"}], "truncated": true, "total_jobs": 7}`,
	"job_prune": `{"pruned_count": 1, "kept_count": 2, "running_count": 3, "freed_bytes": 4096}`,
	"daemon.status": `{"pid": 1, "port": 2, "version": "9.9.9", "git_commit": "abc", "uptime_seconds": 3, "idle_seconds": 1, "idle_timeout_seconds": 1200,
		"config_path": "/c.toml", "config_error": "bad", "sessions": [{"project_dir": "/p", "env_file": "/e", "target": "dev@host", "sudo_enabled": true, "connected": false}]}`,
	"daemon.stop":   `{"stopping": true}`,
	"daemon.reload": `{"closed_sessions": 2}`,
}

type parityCase struct {
	args    []string
	note    string
	stdin   string
	result  string
	failure string
	events  []string
	// differs explains why the printed output is intentionally not compared with Python.
	differs string
}

func run1(args ...string) parityCase { return parityCase{args: args} }

func (c parityCase) in(note, stdin string) parityCase { c.note, c.stdin = note, stdin; return c }
func (c parityCase) reply(note, result string) parityCase {
	c.note, c.result = note, result
	return c
}
func (c parityCase) fails(note, failure string) parityCase {
	c.note, c.failure = note, failure
	return c
}
func (c parityCase) streams(note string, events ...string) parityCase {
	c.note, c.events = note, events
	return c
}
func (c parityCase) outputDiffers(why string) parityCase { c.differs = why; return c }

func (c parityCase) name() string {
	name := strings.Join(c.args, " ")
	if c.note != "" {
		name += " # " + c.note
	}
	return name
}

func b64(text string) string { return base64.StdEncoding.EncodeToString([]byte(text)) }

const (
	job     = "0123456789abcdef0123456789abcdef"
	bom     = "\ufeff"
	edits   = `[{"old_text": "旧 <a>", "new_text": "new\r\n"}]`
	unified = "--- a/f.txt\r\n+++ b/f.txt\r\n@@ -1,2 +1,2 @@\r\n ctx\r\n-旧\r\n+新\r\n"
)

// localFiles is the fixture tree that the matrix refers to; commands run inside "work".
var localFiles = map[string]string{
	"work/in.txt": bom + "内容 $x\r\n第二行\n", "work/edits.json": bom + edits, "work/change.diff": unified, "work/bad.bin": "\xff\xfe\x00",
	"work/cmd.sh": bom + "echo 你好\r\nexit 3\r\n", "work/src/a.txt": "a", "other/.keep": "", "other/my.env": "", "work/empty.txt": "",
}

var parityMatrix = []parityCase{
	// Global options before and after the command.
	run1("info"), run1("--json", "info"), run1("info", "--json"), run1("-C", "../other", "info"), run1("info", "-C", "../other"),
	run1("-C../other", "info"), run1("--project-dir=../other", "info"), run1("info", "--project-dir", "../other", "--json"),
	run1("--env-file", "../other/my.env", "info"), run1("info", "--env-file=../other/my.env"), run1("--env-file", "missing.env", "info"),
	run1("-C", ".", "info", "-C", "../other"), run1("-C", "../other", "--env-file", "x.env", "info"), run1("--env-file", "x.env", "info", "-C", "../other"),
	run1("-C", "missing", "info"), run1("-C", "in.txt", "info"), run1("-C", "", "info"), run1("--env-file", "", "info"), run1("--env-file", " ", "info"),
	run1("info", "-C"), run1("info", "--env-file"), run1("-C", "--json", "info"), run1("info", "extra"), run1("--bogus", "info"),
	run1("bogus"), run1("-1"), run1("--", "info"), run1("--", "bogus"), run1("--"), run1("-hx"), run1("ls", "-hx"), run1("search", "-hE").outputDiffers("help wording"), run1("search", "-E中", "a"), run1("-中"), run1(), run1("--json"), run1("-C", ".", "daemon", "status"), run1("daemon", "status", "-C", "."),
	run1("--env-file", "x", "version"), run1("version", "--env-file", "x"), run1("-C", ".", "--env-file", "x", "config", "path"),
	run1("-C", ".", "update"), run1("-C", ".", "skill", "status"), run1("-C", ".", "install"), run1("-C", ".", "uninstall"),
	run1("--json", "init", "ssh"), run1("-C", ".", "init", "wsl"), run1("init", "ssh", "--json"),
	run1("-V").outputDiffers("version number"), run1("--version").outputDiffers("version number"),
	run1("-V", "--json").outputDiffers("version number"), run1("--json", "--version").outputDiffers("version number"), run1("-V", "extra"), run1("-C", ".", "-V"),
	run1("-V", "--env-file", "x"), run1("--env-file", "x", "-C", ".", "--version"),

	run1("ls"), run1("ls", "src", "--max-entries", "5"), run1("--json", "ls", "/var/log"), run1("ls", "--max-entries=2", "中文 目录"),
	run1("ls", "--max-entries"), run1("ls", "--max-entries", "x"), run1("ls", "--max-entries", "010"), run1("ls", "--max-entries", "-1"),
	run1("ls", "a", "b"), run1("ls", "--", "-dash"), run1("ls", "-dash"),
	run1("ls").reply("empty", `{"entries": [], "truncated": false}`),

	run1("stat", "a.txt"), run1("stat", "--no-sha256", "a.txt"), run1("stat", "a.txt", "--json"), run1("stat"), run1("stat", "a", "b"),
	run1("stat", "x").reply("directory", `{"path": "x", "type": "directory", "size": null, "mode": null, "uid": 0, "user": null, "gid": null, "group": "wheel", "mtime": 1700000000}`),
	run1("stat", "x").fails("not found", `{"error_code": "PATH_NOT_FOUND", "message": "No such file", "details": {"path": "/srv/app/x"}}`),
	run1("stat", "x", "--json").fails("not found", `{"error_code": "PATH_NOT_FOUND", "message": "No such 文件 <x>", "details": {"path": "/srv/app/x"}}`),
	run1("stat", "x").fails("auth", `{"error_code": "AUTH_FAILED", "message": "denied", "details": {"target": "dev@host", "recovery": "check the key"}}`),

	run1("search", "needle"), run1("search", "needle", "src"), run1("search", "needle", "src", "docs"), run1("search", "-e", "-needle", "src"),
	run1("search", "-e", "--needle", "src", "docs"), run1("search", "--pattern=-C", "src"), run1("search", "-e", "x"), run1("search", "-e"),
	run1("search", "-e", "--json"), run1("search", "-e", "-C"), run1("search", "-e", "-Cfoo"), run1("search"), run1("search", "a", "-g", "*.py", "-g", "!*_test.py"),
	run1("search", "a", "-g", "-x*"), run1("search", "a", "--glob=*.go"), run1("search", "-Ei", "a|b", "src"),
	run1("search", "-iE", "a|b"), run1("search", "-Eie", "a|b", "src"), run1("search", "-ie", "x"), run1("search", "-eneedle"), run1("search", "-g*.py", "x"),
	run1("search", "a", "--regex", "--ignore-case", "--include-hidden", "--max-results", "7"), run1("search", "--json", "a"),
	run1("search", "a", "--max-results"), run1("search", "a", "--max-results", "1.5"), run1("search", "-Ex", "a"), run1("search", "--", "-a", "-b"),
	run1("search", ""), run1("search", "-e", "", "src"),
	run1("search", "a").reply("none", `{"matches": [], "truncated": false, "exit_code": 1}`),
	run1("search", "a").reply("failed", `{"matches": [], "truncated": false, "exit_code": 2, "stderr": "bad regex"}`),
	run1("search", "a", "--json").reply("failed", `{"matches": [], "truncated": false, "exit_code": 2, "stderr": "bad regex"}`),
	run1("search", "a").reply("timeout", `{"matches": [], "truncated": false, "exit_code": null, "timed_out": true, "duration_ms": 30000, "process_state": "terminated"}`),
	run1("search", "a").reply("no exit code", `{"matches": [], "truncated": false, "exit_code": 5}`),
	run1("search", "a").reply("output limit", `{"matches": [], "truncated": true, "output_truncated": true, "exit_code": 0}`),

	run1("read", "a.txt"), run1("read", "a.txt", "-n"), run1("read", "a.txt", "--start-line", "10", "--end-line", "20"), run1("read", "--json", "a.txt"),
	run1("read", "a.txt", "--max-chars", "500"), run1("read", "a.txt", "--max-chars", "99"), run1("read", "a.txt", "--start-line", "-5"),
	run1("read", "a.txt", "--start-line", "0"), run1("read"), run1("read", "a.txt", "--start-line"), run1("read", "a.txt", "--end-line", "--json"),
	run1("read", "a.txt", "b c.txt"), run1("read", "a.txt", "b c.txt", "-n", "--start-line", "3", "--end-line", "9", "--max-chars", "1000"),
	run1("-C", "../other", "read", "a.txt", "b.txt"), run1("--env-file", "../other/my.env", "read", "a.txt", "b.txt"), run1("read", "a", "b", "--json"),
	run1("read", "a", "b").reply("one failed", `{"files": [{"ok": false, "path": "a", "error_code": "PATH_NOT_FOUND", "message": "No such file"}, {"ok": true, "path": "b", "content": "1\n2\n",
		"start_line": 1, "end_line": 2, "total_lines": 5, "sha256": "x", "content_truncated": true, "budget_exhausted": true}], "succeeded": 1, "failed": 1, "max_chars": 100}`),
	run1("read", "a", "b", "--json").reply("one failed", `{"files": [], "succeeded": 1, "failed": 1}`),
	run1("read", "a.log", "--tail-lines", "20").reply("tail", `{"path": "a.log", "mode": "tail", "lines_returned": 2, "byte_offset": 90, "file_size": 100, "content": "x\ny\n", "eol": "mixed", "content_truncated": true, "max_chars": 12000}`),
	run1("read", "a.log", "--tail-bytes", "4096", "--max-chars", "200").reply("tail", `{"path": "a.log", "mode": "tail", "lines_returned": 1, "byte_offset": 0, "file_size": 1, "content": "x", "eol": "lf", "content_truncated": false}`),
	run1("read", "a.log", "--tail-lines", "5", "--tail-bytes", "5"), run1("read", "a.log", "--tail-lines", "5", "-n"), run1("read", "a.log", "--tail-lines", "5", "--start-line", "1"),
	run1("read", "a.log", "--tail-bytes", "5", "--end-line", "1"), run1("read", "a", "b", "--tail-lines", "5"), run1("read", "a.log", "--tail-lines", "0"),
	run1("read", "a.log", "--tail-bytes", "0"), run1("read", "a.log", "--tail-lines", "-3"),
	run1("read", "a.txt", "-n", "--start-line", "9").reply("truncated", `{"path": "a.txt", "content": "a\r\nb\nc", "start_line": 9, "end_line": 11, "total_lines": 50, "sha256": "x", "eol": "mixed", "content_truncated": true, "max_chars": 12000}`),
	run1("read", "a.txt").reply("long line", `{"path": "a.txt", "content": "aaa", "start_line": 1, "end_line": 1, "total_lines": 50, "sha256": "x", "content_truncated": true, "max_chars": 200000, "max_chars_cap": 200000}`),
	run1("read", "a.txt", "--start-line", "9").reply("past end", `{"path": "a.txt", "content": "", "start_line": 9, "end_line": null, "total_lines": 2, "sha256": "x", "content_truncated": false}`),

	run1("write", "a.txt", "--content", "你好 <b>\n"), run1("write", "a.txt", "--content", ""), run1("write", "a.txt", "--content", "-x"), run1("write", "a.txt", "--content", "--flag"),
	run1("write", "a.txt", "--content", "--sha256"), run1("write", "a.txt", "--content", "--json"), run1("write", "a.txt", "--content=--json"), run1("write", "a.txt", "--content"),
	run1("write", "a.txt", "--content", "--"),
	run1("write", "a.txt", "--stdin").in("BOM and CRLF", bom+"一\r\n二\n"), run1("write", "a.txt", "--stdin").in("invalid UTF-8", "\xff\xfe"),
	run1("write", "a.txt", "--stdin").in("empty", ""), run1("write", "a.txt", "--stdin-b64").in("exact", b64(bom+"一\r\n")+"\r\n"),
	run1("write", "a.txt", "--stdin-b64").in("BOM before payload", bom+b64("x")), run1("write", "a.txt", "--stdin-b64").in("wrapped", "aGVs\r\nbG8="),
	run1("write", "a.txt", "--stdin-b64").in("invalid", "@@@"), run1("write", "a.txt", "--stdin-b64").in("not ASCII", "中"), run1("write", "a.txt", "--stdin-b64").in("not UTF-8", "/w=="),
	run1("write", "a.txt", "--stdin-b64").in("no padding", "aGVsbG8"), run1("write", "a.txt", "--stdin-b64").in("empty", "\r\n"),
	run1("write", "a.txt", "--from-file", "in.txt"), run1("write", "a.txt", "--from-file", "missing.txt").outputDiffers("operating system error text"),
	run1("write", "a.txt", "--from-file", "bad.bin"), run1("write", "a.txt", "--from-file"), run1("write", "a.txt", "--from-file", "--create-only"),
	run1("write", "a.txt", "--content", "x", "--sha256", sha), run1("write", "a.txt", "--content", "x", "--create-only", "--json"),
	run1("write", "a.txt", "--content", "x", "--create-only", "--sha256", sha), run1("write", "a.txt", "--content", "x", "--stdin"), run1("write", "a.txt"),
	run1("write", "--content", "x"), run1("write", "a.txt", "--content-b64", "eA=="), run1("write", "a.txt", "--content", "x", "--overwrite"),
	run1("write", "a.txt", "--content", "x").fails("conflict", `{"error_code": "SHA256_MISMATCH", "message": "changed", "details": {"current_sha256": null, "expected_sha256": "y"}}`),

	run1("patch", "a.txt", "--sha256", sha, "--old", "a", "--new", "b"), run1("patch", "a.txt", "--sha256", sha, "--old", "-a", "--new", "--b"),
	run1("patch", "a.txt", "--sha256", sha, "--old", "a", "--new", "--delete"), run1("patch", "a.txt", "--sha256", sha, "--old=--new", "--new=--old"),
	run1("patch", "a.txt", "--sha256", sha, "--old", "a", "--delete"), run1("patch", "a.txt", "--sha256", sha, "--old-b64", b64("旧\r\n"), "--new-b64", b64("新")),
	run1("patch", "a.txt", "--sha256", sha, "--old-b64", b64("x"), "--new", ""), run1("patch", "a.txt", "--sha256", sha, "--old", "x", "--new-b64", "!!"),
	run1("patch", "a.txt", "--sha256", sha, "--old-b64", "é", "--delete"), run1("patch", "a.txt", "--sha256", sha, "--old", "a"),
	run1("patch", "a.txt", "--sha256", sha, "--old", "a", "--old-b64", "YQ==", "--delete"), run1("patch", "a.txt", "--sha256", sha, "--old", "a", "--new", "b", "--delete"),
	run1("patch", "a.txt", "--sha256", sha, "--new", "b"), run1("patch", "a.txt", "--sha256", sha, "--stdin", "--new", "b"), run1("patch", "a.txt", "--sha256", sha, "--stdin", "--new-b64", "Yg=="),
	run1("patch", "a.txt", "--sha256", sha, "--stdin", "--delete"), run1("patch", "a.txt", "--old", "a", "--new", "b"), run1("patch", "a.txt", "--sha256", sha),
	run1("patch", "a.txt", "--sha256", sha, "--stdin").in("JSON with BOM", bom+edits), run1("patch", "a.txt", "--sha256", sha, "--stdin-b64").in("JSON", b64(bom+edits)),
	run1("patch", "a.txt", "--sha256", sha, "--stdin").in("object", `{"old_text": "a"}`), run1("patch", "a.txt", "--sha256", sha, "--stdin").in("not JSON", `nope`),
	run1("patch", "a.txt", "--sha256", sha, "--stdin").in("null", `null`), run1("patch", "a.txt", "--sha256", sha, "--stdin").in("empty array", `[]`),
	run1("patch", "a.txt", "--sha256", sha, "--edits-file", "edits.json", "--json"), run1("patch", "a.txt", "--sha256", sha, "--edits-file", "change.diff", "--unified"),
	run1("patch", "a.txt", "--sha256", sha, "--unified", "--stdin").in("diff", bom+unified), run1("patch", "a.txt", "--sha256", sha, "--unified", "--stdin-b64").in("diff", b64(unified)),
	run1("patch", "a.txt", "--sha256", sha, "--unified", "--stdin").in("not a diff", "hello\n"), run1("patch", "a.txt", "--sha256", sha, "--unified", "--old", "a", "--new", "b"),
	run1("patch", "a.txt", "--sha256", sha, "--unified"), run1("patch", "a.txt", "--sha256", sha, "--edits-b64", "W10="), run1("patch", "a.txt", "--sha256", "--old", "a", "--delete"),

	run1("pull", "a.bin"), run1("pull", "a.bin", "out.bin"), run1("pull", "a.bin", "src", "--force"), run1("pull", "--no-progress", "a.bin"), run1("pull", "a.bin", "--json"),
	run1("pull", "a.bin", "--progress"), run1("pull", "a.bin", "--json", "--progress"), run1("pull", "a.bin", "--progress", "--no-progress"), run1("pull"),
	run1("pull", "a.bin", ""), run1("pull", "a", "b", "c"),
	run1("pull", "a.bin", "--progress").streams("progress", `{"event": "transfer_progress", "op": "pull", "bytes_transferred": 1048576, "total_bytes": 4194304, "elapsed_ms": 500}`,
		`{"event": "unknown_event"}`, `{"event": "transfer_progress", "op": "pull", "bytes_transferred": 4194304, "total_bytes": 4194304, "elapsed_ms": 1000, "final": true}`),
	run1("pull", "a.bin").streams("quiet for short transfers", `{"event": "transfer_progress", "op": "pull", "bytes_transferred": 10, "total_bytes": 10, "elapsed_ms": 500}`,
		`{"event": "transfer_progress", "op": "pull", "bytes_transferred": 10, "total_bytes": 10, "elapsed_ms": 600, "final": true}`),

	run1("push", "in.txt", "r.txt"), run1("push", "in.txt", "r.txt", "--mode", "0644"), run1("push", "in.txt", "r.txt", "--mode", "755", "--force"),
	run1("push", "in.txt", "r.txt", "--mode", "0o600"), run1("push", "in.txt", "r.txt", "--mode", "888"), run1("push", "in.txt", "r.txt", "--mode", "77777"),
	run1("push", "in.txt", "r.txt", "--mode", ""), run1("push", "in.txt", "r.txt", "--mode"), run1("push", "in.txt", "r.txt", "--mode", "-1"),
	run1("push", "in.txt", "r.txt", "--sha256", sha), run1("push", "in.txt", "r.txt", "--create-only"), run1("push", "in.txt", "r.txt", "--force", "--create-only"),
	run1("push", "in.txt", "r.txt", "--force", "--sha256", sha), run1("push", "in.txt", "r.txt", "--no-progress"), run1("push", "in.txt", "r.txt", "--json"),
	run1("push", "in.txt"), run1("push", "", "r.txt"), run1("push", "missing.txt", "r.txt"), run1("push", "in.txt", "r.txt", "--overwrite"),

	run1("sync", "src", "dist"), run1("sync", "src", "dist", "--delete", "--dry-run", "--exclude", "*.map", "--exclude", "node_modules", "--chown", "www:www",
		"--mode", "644", "--concurrency", "8", "--no-progress", "--json"),
	run1("sync", "src", "dist", "--dry-run").reply("dry run", `{"path": "dist", "created": [], "updated": [], "deleted": [], "deleted_dirs": [], "unchanged_count": 0, "bytes_transferred": 0, "duration_ms": 12, "dry_run": true}`),
	run1("sync", "src", "dist", "--exclude=-x"), run1("sync", "src", "dist", "--exclude", "-x"), run1("sync", "src", "dist", "--chown", ":web"), run1("sync", "src", "dist", "--chown"),
	run1("sync", "src", "dist", "--concurrency", "0"), run1("sync", "src", "dist", "--concurrency", "17"), run1("sync", "src", "dist", "--concurrency", "x"),
	run1("sync", "src", "dist", "--mode", "9"), run1("sync", "src"), run1("sync", " ", "dist"), run1("sync", "src", "dist", "--progress", "--no-progress"),
	run1("sync", "src", "dist", "--progress").streams("files", `{"event": "transfer_progress", "op": "sync", "bytes_transferred": 0, "total_bytes": 0, "elapsed_ms": 0, "files_done": 0, "files_total": 3}`,
		`{"event": "transfer_progress", "op": "sync", "bytes_transferred": 1500, "total_bytes": 3000, "elapsed_ms": 2000, "files_done": 1, "files_total": 3}`),

	run1("exec", "uname -a"), run1("exec", "echo", "a b", "$HOME", "it's"), run1("exec", "--", "ls", "-la"), run1("exec", "--", "ls -la | wc"), run1("exec", "ls", "-la", "--json"),
	run1("--json", "exec", "ls"), run1("exec", "--json", "ls"), run1("exec", "--argv", "one word"), run1("exec", "--argv", "--", "echo", "中文 *", ""), run1("exec", "--shell", "echo", "$HOME", "|", "cat"),
	run1("exec", "--shell", "--", "echo", "a;b"), run1("exec", "--argv", "--shell", "x"), run1("exec", "--argv"), run1("exec"), run1("exec", "--"), run1("exec", ""),
	run1("exec", "--timeout", "5", "--max-output-chars", "500", "--cwd", "sub dir", "--merge-stderr", "make"), run1("exec", "make", "--timeout", "5"), run1("exec", "--timeout"),
	run1("exec", "--timeout", "1.5", "x"), run1("exec", "--cwd", "--json", "x"), run1("exec", "--bogus", "x"), run1("exec", "-x"), run1("exec", "-1"), run1("exec", "--", "--", "x"), run1("exec", "a", "--", "b"),
	run1("exec", "--stdin").in("CRLF", "echo 你好 \"q\"\r\nexit 0\r\n"), run1("exec", "--stdin").in("BOM", bom+"ls"), run1("exec", "--stdin").in("empty", ""),
	run1("exec", "--stdin-b64").in("command", b64(bom+"echo 你好\r\n")), run1("exec", "--stdin", "x").in("with words", "ls"), run1("exec", "--stdin", "--").in("with dash", "ls"),
	run1("exec", "--command-b64", b64("echo '中文' && ls\r\n")), run1("exec", "--command-b64", "%%"), run1("exec", "--command-b64", "eA==", "x"), run1("exec", "--command-b64"),
	run1("exec", "--from-file", "cmd.sh"), run1("exec", "--from-file", "bad.bin"), run1("exec", "--from-file", "cmd.sh", "x"), run1("exec", "--from-file", "empty.txt"), run1("exec", "--script-file", "cmd.sh"),
	run1("exec", "--stdin", "--stdin-b64"), run1("exec", "--from-file", "cmd.sh", "--shell"),
	run1("exec", "--input", "data", "cat"), run1("exec", "--input", "-x", "cat"), run1("exec", "--input", "--unknown", "cat"), run1("exec", "--input", "--json", "cat"), run1("exec", "--input", "", "cat"), run1("exec", "--input"),
	run1("exec", "--input-stdin", "cat").in("BOM and CRLF", bom+"一\r\n"), run1("exec", "--input-stdin-b64", "--", "python3", "-").in("exact", b64(bom+"一\r\n")), run1("exec", "--input-stdin-b64", "cat").in("invalid", "*"),
	run1("exec", "--input-file", "in.txt", "cat"), run1("exec", "--input-file", "missing", "cat").outputDiffers("operating system error text"), run1("exec", "--input-file", "in.txt", "--from-file", "cmd.sh"),
	run1("exec", "--stdin", "--input-stdin"), run1("exec", "--stdin-b64", "--input-stdin-b64"), run1("exec", "--stdin", "--input", "x").in("both", "cat"),
	run1("exec", "--input", "a", "--input-stdin", "cat"), run1("exec", "--input-file", "a", "--input-stdin-b64", "cat"),
	run1("exec", "false").reply("exit 7", `{"exit_code": 7, "stdout": "no newline", "stderr": "", "duration_ms": 5, "process_state": "exited", "timed_out": false}`),
	run1("exec", "false", "--json").reply("exit 255", `{"exit_code": 255, "stdout": "", "stderr": "", "duration_ms": 5, "process_state": "exited"}`),
	run1("--json", "exec", "false").reply("exit 255", `{"exit_code": 255, "stdout": "", "stderr": "", "duration_ms": 5, "process_state": "exited"}`),
	run1("exec", "x").reply("timed out", `{"exit_code": null, "stdout": "part", "stderr": "e\n", "duration_ms": 30000, "process_state": "terminated", "timed_out": true}`),
	run1("exec", "x").reply("signal", `{"exit_code": -9, "stdout": "", "stderr": "", "duration_ms": 1, "process_state": "exited"}`),
	run1("exec", "x").reply("structured error", `{"exit_code": 0, "stdout": "", "stderr": "", "duration_ms": 1, "process_state": "exited", "error_code": "OUTPUT_CACHE_FAILED"}`),
	run1("exec", "x").reply("clamped", `{"exit_code": 0, "stdout": "x\n", "stderr": "", "duration_ms": 1, "process_state": "exited", "output_limit": 200000, "output_limit_clamped_from": 900000}`),
	run1("exec", "x").reply("truncated", truncatedExec).outputDiffers("one-page hint"), run1("-C", "../other", "exec", "x").reply("truncated", truncatedExec).outputDiffers("one-page hint"), run1("--env-file", "../other/my.env", "exec", "x").reply("truncated", truncatedExec).outputDiffers("one-page hint"),
	run1("exec", "x").fails("timeout", `{"error_code": "TIMEOUT", "message": "took too long", "details": {"target": "dev@host", "process_state": "unknown", "stdout": "partial\n", "stderr": "err", "cwd": "/srv"}}`),

	run1("output", "abc"), run1("output", "abc", "--stream", "stderr", "--offset", "10", "--length", "50"), run1("output", "abc", "--omitted-only"), run1("output", "abc", "--json"),
	run1("output", "abc", "--stream", "both"), run1("output"), run1("output", "abc", "--offset", "-1"),
	run1("output", "abc", "--omitted-only").reply("page", `{"stream": "stderr", "offset": 5, "next_offset": null, "cached_chars": 9, "total_chars": 9, "content": "x\n", "omitted_start": 5, "omitted_end": 7, "page_limit": 200000, "length_clamped_from": 900000}`),

	run1("job", "start", "make all"), run1("job", "start", "--cwd", "sub", "--", "make", "-j4"), run1("job", "start", "--stdin").in("CRLF", "a\r\nb\r\n"), run1("job", "start", "--command-b64", b64("sleep 1")),
	run1("job", "start", "--from-file", "cmd.sh"), run1("job", "start", "--stdin", "x").in("with words", "ls"), run1("job", "start"), run1("job", "start", "--argv", "a b"), run1("job", "start", "--shell", "a", "&&", "b"),
	run1("job", "start", "--timeout", "3", "x"), run1("--json", "job", "start", "x"), run1("job", "--json", "start", "x"), run1("job", "-C", "../other", "start", "x"), run1("job", "start", "-C", "../other", "x"),
	run1("--env-file", "../other/my.env", "job", "start", "x"),
	run1("job", "status", job), run1("job", "status", job, "--offset", "5", "--length", "100"), run1("job", "status", job, "--tail-lines", "50"), run1("job", "status", job, "--tail-lines", "0"),
	run1("job", "status", job, "--tail-lines", "-1"), run1("job", "status", job, "--tail-lines", "5", "--offset", "0"), run1("job", "status", job, "--tail-lines", "5", "--length", "9"), run1("job", "status"),
	run1("job", "status", job, "--json"), run1("job", "kill", job), run1("job", "kill"), run1("job", "kill", job, "--json"),
	run1("job", "list"), run1("job", "list", "--state", "running", "--max-results", "5", "--json"), run1("job", "list", "--state", "bad"), run1("job", "list").reply("empty", `{"jobs": [], "truncated": false}`),
	run1("job", "prune"), run1("job", "prune", "--keep", "3"), run1("job", "prune", "--older-than-days", "7.5"), run1("job", "prune", "--older-than-days", "7", "--keep", "0"), run1("job", "prune", "--all"),
	run1("job", "prune", "--all", "--keep", "3"), run1("job", "prune", "--all", "--older-than-days", "1"), run1("job", "prune", "--older-than-days", "x"), run1("job"), run1("job", "bogus"),

	run1("sudo", "--", "/usr/bin/id", "-u"), run1("sudo", "/usr/bin/id", "-u"), run1("sudo", "--cwd", "/etc", "--timeout", "60", "--", "/bin/ls", "a b"), run1("--json", "sudo", "--", "/usr/bin/id"),
	run1("sudo", "--json", "--", "/usr/bin/id").streams("JSON has no events", `{"event": "sudo_approval_waiting", "timeout_seconds": 60}`, `{"event": "sudo_approved"}`),
	run1("sudo"), run1("sudo", "--"), run1("sudo", "--timeout", "x", "/bin/id"), run1("sudo", "--shell", "id"),
	run1("sudo", "--", "/bin/false").streams("approval", `{"event": "sudo_approval_waiting", "timeout_seconds": 60}`, `{"event": "sudo_approved"}`),
	run1("sudo", "--", "/bin/false").reply("exit 4", `{"exit_code": 4, "stdout": "", "stderr": "no\n", "duration_ms": 5, "process_state": "exited"}`),
	run1("sudo", "--", "/bin/id").fails("disabled", `{"error_code": "SUDO_DISABLED", "message": "sudo is disabled", "details": {}}`),

	run1("daemon"), run1("daemon", "bogus"), run1("daemon", "status"), run1("daemon", "status", "--json"), run1("--json", "daemon", "status"), run1("daemon", "start"), run1("daemon", "stop"), run1("daemon", "stop", "--json"),
	run1("daemon", "reload"), run1("daemon", "reload", "--json"),
	run1("version").outputDiffers("build details"), run1("version", "--json").outputDiffers("build details"), run1("config", "path"), run1("config", "path", "--json"), run1("config"), run1("config", "bogus"),
	run1("skill"), run1("skill", "install", "-g", "--project"), run1("skill", "status", "--project", "a", "--dir", "b"), run1("skill", "status", "--force"),
	run1("update", "--with-skill", "--no-skill"), run1("update", "--force", "--check"), run1("update", "--force", "--no-skill"), run1("install", "--bogus"), run1("uninstall", "x"),
	run1("init"), run1("init", "bogus"), run1("init", "ssh", "--host", "a", "--alias", "b"), run1("init", "wsl", "--host", "a"), run1("init", "ssh", "--force", "--skip-existing"),
	run1("init", "wsl", "--env-only", "--with-skill"), run1("init", "ssh", "--workspace-mode", "bad"), run1("init", "ssh", "a", "b"),
}

const truncatedExec = `{"exit_code": 0, "stdout": "head...tail", "stderr": "", "duration_ms": 9, "process_state": "exited", "timed_out": false,
	"stdout_truncated": true, "stdout_total_chars": 90000, "stdout_cached_chars": 90000, "stdout_omitted_offset": 6000, "stdout_omitted_end": 84000,
	"stderr_truncated": true, "stderr_total_chars": 50000, "stderr_cached_chars": 40000, "stderr_omitted_offset": 6000, "output_id": "abc123",
	"output_limit": 12000, "output_limit_clamped_from": 900000}`

// normalize replaces the temporary fixture root, so contracts compare across machines and systems.
func normalize(value any, root string) any {
	switch v := value.(type) {
	case string:
		if rest, ok := strings.CutPrefix(v, root); ok {
			return "<root>" + strings.ReplaceAll(rest, `\`, "/")
		}
	case []any:
		for i := range v {
			v[i] = normalize(v[i], root)
		}
	case map[string]any:
		for key := range v {
			v[key] = normalize(v[key], root)
		}
	}
	return value
}

type cliRunner struct {
	files  string
	python string
}

// run executes one CLI against its own fake daemon.
func (r cliRunner) run(t *testing.T, c parityCase, usePython bool) (contract, outcome) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	fake := startFakeDaemon(t, stateDir, c)
	name, args, extra := goCLI, c.args, []string(nil)
	if usePython {
		name, args = r.python, append([]string{"-m", "ghosthand.cli"}, c.args...)
		// Without this encoding Python prints to pipes in the ANSI code page.
		extra = []string{"PYTHONDONTWRITEBYTECODE=1", "PYTHONIOENCODING=utf-8"}
	}
	got := execute(t, filepath.Join(r.files, "work"), isolatedEnv(root, extra...), c.stdin, name, args...)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.bad) > 0 {
		t.Errorf("fake daemon problems: %q", fake.bad)
	}
	requests := append([]recorded{}, fake.requests...)
	for i := range requests {
		normalize(requests[i].Params, r.files)
		requests[i].ProjectDir, _ = normalize(requests[i].ProjectDir, r.files).(string)
		requests[i].EnvFile, _ = normalize(requests[i].EnvFile, r.files).(string)
	}
	hide := strings.NewReplacer(root, "<state>", strings.ReplaceAll(root, `\`, `\\`), "<state>")
	if strings.Contains(got.stderr, "DAEMON_ERROR") {
		t.Errorf("the canned reply was not understood: %s", got.stderr)
	}
	got.stdout, got.stderr = hide.Replace(got.stdout), hide.Replace(got.stderr)
	return contract{got.exit, requests}, got
}

// TestCLIParity runs one command matrix through the Go CLI and, when the baseline checkout is
// available, the Python CLI. Requests and exit codes must match each other and the golden file, which
// keeps the check meaningful on machines without the baseline.
func TestCLIParity(t *testing.T) {
	files, err := config.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range localFiles {
		path := filepath.Join(files, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runner := cliRunner{files: files, python: findPython()}
	var golden struct {
		SourceCommit string              `json:"source_commit"`
		Generator    string              `json:"generator"`
		Cases        map[string]contract `json:"cases"`
	}
	if *updateGolden {
		if runner.python == "" {
			t.Fatal("-update needs the Python baseline")
		}
		golden.SourceCommit, golden.Generator = "573afd5", "go test ./internal/cli -run TestCLIParity -update"
		golden.Cases = map[string]contract{}
	} else {
		data, err := os.ReadFile(goldenRequests)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &golden); err != nil {
			t.Fatal(err)
		}
	}
	if runner.python == "" {
		t.Log("Python baseline not found; checking the Go CLI against the golden file only")
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	t.Run("matrix", func(t *testing.T) {
		for _, c := range parityMatrix {
			name := c.name()
			if seen[name] {
				t.Fatalf("duplicate case %q", name)
			}
			seen[name] = true
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				got, goOut := runner.run(t, c, false)
				if runner.python != "" {
					want, pyOut := runner.run(t, c, true)
					if !reflect.DeepEqual(got, want) {
						t.Errorf("contract differs\n    go: %s\npython: %s\n%s%s", encodeJSON(got), encodeJSON(want), goOut.stderr, pyOut.stderr)
					}
					comparePrinted(t, c, goOut, pyOut)
					if *updateGolden {
						mu.Lock()
						golden.Cases[name] = want
						mu.Unlock()
						return
					}
				}
				want, ok := golden.Cases[name]
				if !ok {
					t.Fatal("case is missing in the golden file; run with -update")
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("contract differs\n    go: %s\ngolden: %s\n%s", encodeJSON(got), encodeJSON(want), goOut.stderr)
				}
			})
		}
	})
	if *updateGolden && !t.Failed() {
		if err := os.WriteFile(goldenRequests, []byte(indentJSON(encodeJSON(golden))), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// comparePrinted checks the rendered output too, except for usage errors, whose wording is argparse's.
func comparePrinted(t *testing.T, c parityCase, got, want outcome) {
	t.Helper()
	if want.exit == exitUsage {
		if got.stdout != "" || got.stderr == "" {
			t.Errorf("usage errors belong on stderr only: %+v", got)
		}
		return
	}
	if c.differs != "" {
		return
	}
	same := func(a, b string) bool {
		var left, right any // JSON output only has to be equivalent.
		if json.Unmarshal([]byte(a), &left) == nil && json.Unmarshal([]byte(b), &right) == nil {
			return reflect.DeepEqual(left, right)
		}
		return a == b
	}
	if !same(got.stdout, want.stdout) {
		t.Errorf("stdout differs\n    go: %q\npython: %q", got.stdout, want.stdout)
	}
	if !same(got.stderr, want.stderr) {
		t.Errorf("stderr differs\n    go: %q\npython: %q", got.stderr, want.stderr)
	}
}

// findPython locates the baseline virtual environment in a sibling Python checkout, or returns "".
func findPython() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	base, err := filepath.Abs("../../../ghosthand")
	if err != nil {
		return ""
	}
	if _, err := os.Stat(filepath.Join(base, "ghosthand", "cli.py")); err != nil {
		return ""
	}
	path := filepath.Join(base, ".venv", "Scripts", "python.exe")
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}
