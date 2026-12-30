package daemon

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/wsltest"
)

// TestRealWSLOverIPC runs a daemon with isolated state against the distribution named by GHOSTHAND_TEST_WSL.
func TestRealWSLOverIPC(t *testing.T) {
	distro := wsltest.Distro(t)
	root := wsltest.Dir(t, distro) // Also starts the distribution, before the harness changes the environment.
	user := wsltest.Run(t, distro, "id -un")

	h := newHarness(t, func(d *Daemon) { d.pool.factory = newProjectSession })
	writeFile(t, filepath.Join(h.project, ".ghosthand.env"), "WSL_DISTRO="+distro+"\nREMOTE_PROJECT_ROOT="+root+"\n")
	target := "wsl:" + user + "@" + distro
	for _, tc := range []struct {
		action string
		params obj
		want   []string // Parts of the result.
	}{
		{"info", obj{}, []string{`"transport":"wsl"`, `"wsl_distro":"` + distro + `"`, `"root":"` + root + `"`, `"root_writable":true`}},
		{"write", obj{"rel_path": "目录/a.txt", "content": "一\n二\n"}, []string{`"bytes_written":8`}},
		{"read", obj{"rel_path": "目录/a.txt", "start_line": 2}, []string{`"content":"二\n"`}},
		{"exec", obj{"command": "cat a.txt; exit 4", "cwd": "目录"}, []string{`"exit_code":4,"stdout":"一\n二\n"`}},
	} {
		got := h.request(tc.action, tc.params, nil)
		if got.code() != "" || !strings.Contains(string(got.Result), `"target":"`+target+`"`) {
			t.Errorf("%s: %+v, %s", tc.action, got.Error, got.Result)
		}
		for _, want := range tc.want {
			if !strings.Contains(string(got.Result), want) {
				t.Errorf("%s: no %s in %s", tc.action, want, got.Result)
			}
		}
	}
	if got := h.request("read", obj{"rel_path": "missing"}, nil); got.code() != errs.PathNotFound || got.Error.Details["target"] != target {
		t.Errorf("missing file: %+v", got.Error)
	}
	if sessions := h.status().Sessions; len(sessions) != 1 || sessions[0].Target != target || !sessions[0].Connected || sessions[0].ProjectDir != h.project {
		t.Errorf("status: %+v", sessions)
	}

	agent := findAgent(h, distro, root)
	running := func() bool {
		return wsltest.Run(t, distro, `[ "$1 $(cut -d ' ' -f 22 "/proc/$1/stat" 2>/dev/null)" = "$1 $2" ] && echo yes || echo no`, agent...) == "yes"
	}
	if !running() {
		t.Error("the agent must keep running until the daemon stops")
	}
	var reply struct{ Stopping bool }
	if got := h.request("daemon.stop", nil, nil); got.code() != "" || json.Unmarshal(got.Result, &reply) != nil || !reply.Stopping {
		t.Errorf("stop: %+v, %s", got.Error, got.Result)
	}
	h.waitStopped()
	eventually(t, "the agent to end", func() bool { return !running() })
}

// findAgent returns the process ID and the start time of the file agent that belongs to the daemon. Other
// tests and programs have agents too, but only this one has the temporary file of an upload to root open.
func findAgent(h *harness, distro, root string) []string {
	h.t.Helper()
	source := filepath.Join(h.t.TempDir(), "source")
	writeFile(h.t, source, strings.Repeat("x", 32<<20)) // Takes much longer than one round of the search.
	type outcome struct {
		agent string
		err   error
	}
	found := make(chan outcome, 1)
	go func() {
		// root has no special characters, so it is safe in a pattern.
		agent, err := wsltest.Output(distro, `for round in $(seq 1000); do
	fd=$(find /proc/[0-9]*/fd -lname "$1/.ssh-mcp-*.tmp" 2>/dev/null | head -n 1)
	pid=${fd#/proc/}; pid=${pid%%/*}
	if [ -n "$pid" ] && tr '\0' ' ' <"/proc/$pid/cmdline" | grep -q 'wsl_fs\.py'; then
		echo "$pid $(cut -d ' ' -f 22 "/proc/$pid/stat")"
		exit
	fi
	sleep 0.01
done
exit 1`, root)
		found <- outcome{agent, err}
	}()
	for {
		select {
		case got := <-found:
			agent := strings.Fields(got.agent)
			if got.err != nil || len(agent) != 2 {
				h.t.Fatalf("no agent found: %q, %v", got.agent, got.err)
			}
			return agent
		default:
			if got := h.request("push", obj{"local_path": source, "rel_path": "big"}, nil); got.code() != "" {
				h.t.Errorf("push: %+v", got.Error)
				time.Sleep(time.Second)
			}
		}
	}
}
