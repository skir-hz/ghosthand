package sudoprompt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/skir-hz/ghosthand/internal/pytext"
)

const (
	wmSetText = 0x000c
	bmClick   = 0x00f5
)

var procPostMessage = user32.NewProc("PostMessageW")

const (
	rootPayload     = `{"wsl_distro":"Test","user":"root","run_as":"root","cwd":"/srv","argv":["/usr/bin/id","-u"],"timeout_seconds":30,"require_password":false}`
	passwordPayload = `{"host":"::1","port":22,"user":"dev","run_as":"root","cwd":"/srv/a & b","argv":["/bin/echo","a b","x\u202ey\n"],"timeout_seconds":30}`
)

// ask runs the dialog and lets act play the user on another thread.
func ask(t *testing.T, payload string, stdout io.Writer, timeout time.Duration, act func(ui user)) int {
	t.Helper()
	if !interactiveDesktop() {
		t.Skip("needs an interactive desktop")
	}
	acted := make(chan struct{})
	created, visible := false, false
	code := runWithOptions(strings.NewReader(payload), stdout, options{DialogTimeout: timeout, OnCreated: func(hwnd windows.Handle) {
		created, visible = true, hwnd != 0 && windows.IsWindowVisible(windows.HWND(hwnd))
		go func() {
			defer close(acted)
			act(user{t, uintptr(hwnd)})
		}()
	}})
	if created {
		<-acted
	}
	if !visible {
		t.Fatalf("no visible window, exit code %d", code)
	}
	return code
}

type user struct {
	t    *testing.T
	hwnd uintptr
}

func (u user) alive() bool { return windows.IsWindow(windows.HWND(u.hwnd)) }

func (u user) item(id int) uintptr {
	u.t.Helper()
	hwnd := call(user32.NewProc("GetDlgItem"), u.hwnd, uintptr(id))
	if hwnd == 0 {
		u.t.Errorf("control %d is missing", id)
	}
	return hwnd
}

func (u user) focus() uintptr {
	thread, _ := windows.GetWindowThreadProcessId(windows.HWND(u.hwnd), nil)
	info := windows.GUIThreadInfo{Size: uint32(unsafe.Sizeof(windows.GUIThreadInfo{}))}
	_ = windows.GetGUIThreadInfo(thread, &info)
	return uintptr(info.Focus)
}

// press posts a key to the focused control.
func (u user) press(key uintptr) { call(procPostMessage, u.focus(), wmKeyDown, key, 0) }

func (u user) waitFor(what string, condition func() bool) {
	u.t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !condition(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			u.t.Errorf("timed out waiting for %s", what)
			return
		}
	}
}

func (u user) text(id int) string {
	hwnd := u.item(id)
	units := make([]uint16, call(procGetWindowTextLength, hwnd)+1)
	_, _, _ = procGetWindowText.Call(hwnd, uintptr(unsafe.Pointer(&units[0])), uintptr(len(units)))
	return windows.UTF16ToString(units)
}

func (u user) enter(id int, units []uint16) {
	units = append(units, 0)
	_, _, _ = procSendMessage.Call(u.item(id), wmSetText, 0, uintptr(unsafe.Pointer(&units[0])))
}

func encode(text string) []uint16 {
	return windows.StringToUTF16(text)[:len(windows.StringToUTF16(text))-1]
}

func TestDialogTimeout(t *testing.T) {
	var out bytes.Buffer
	started := time.Now()
	code := ask(t, passwordPayload, &out, 250*time.Millisecond, func(user) {})
	if elapsed := time.Since(started); code != ExitTimeout || out.Len() != 0 || elapsed < 250*time.Millisecond {
		t.Errorf("exit code %d after %v, output %q", code, elapsed, out.String())
	}
}

func TestDialogCancel(t *testing.T) {
	for name, act := range map[string]func(u user){
		"close button":  func(u user) { call(procPostMessage, u.hwnd, wmClose, 0, 0) },
		"Esc":           func(u user) { u.press(vkEscape) },
		"cancel button": func(u user) { call(procSendMessage, u.item(idCancel), bmClick, 0, 0) },
		"Enter on cancel": func(u user) {
			u.press(vkTab)
			u.waitFor("focus on Show", func() bool { return u.focus() == u.item(idReveal) })
			u.press(vkTab)
			u.waitFor("focus on Cancel", func() bool { return u.focus() == u.item(idCancel) })
			u.press(vkReturn)
		},
	} {
		var out bytes.Buffer
		code := ask(t, passwordPayload, &out, 10*time.Second, func(u user) {
			u.enter(idPassword, encode("typed but not sent"))
			act(u)
		})
		if code != ExitCancelled || out.Len() != 0 {
			t.Errorf("%s: exit code %d, output %q", name, code, out.String())
		}
	}
}

func TestDialogWithoutPassword(t *testing.T) {
	var out bytes.Buffer
	code := ask(t, rootPayload, &out, 20*time.Second, func(u user) {
		cancel, approve := u.item(idCancel), u.item(idApprove)
		if u.focus() != cancel {
			t.Error("Cancel must have the initial focus")
		}
		// Posted keys are handled in order, so a focus change proves that the Enter before it had no effect.
		for _, next := range []uintptr{approve, u.item(idParsed), u.item(idRaw), u.item(idCommand), cancel, approve} {
			for _, key := range []uintptr{vkReturn, vkExecute, vkReturn} {
				u.press(key)
			}
			call(procPostMessage, u.hwnd, wmKeyDown, vkReturn, 0)
			u.press(vkTab)
			u.waitFor("the next control", func() bool { return u.focus() == next })
		}
		if !u.alive() {
			t.Error("Enter closed the dialog")
			return
		}
		// Windows sends IDOK without a control for some confirmation keys.
		call(procSendMessage, u.hwnd, wmCommand, 1, 0)
		call(procSendMessage, u.hwnd, wmCommand, idApprove, 0)
		if !u.alive() || out.Len() != 0 {
			t.Error("only the button itself may approve")
			return
		}
		call(procSendMessage, approve, bmClick, 0, 0)
	})
	if code != ExitApproved || out.Len() != 0 {
		t.Errorf("exit code %d, output %q", code, out.String())
	}
}

func TestDialogPassword(t *testing.T) {
	const password = " pä密😀\ufffd "
	for name, approve := range map[string]func(u user){
		"Enter": func(u user) { u.press(vkReturn) },
		"click": func(u user) { call(procSendMessage, u.item(idApprove), bmClick, 0, 0) },
	} {
		var out bytes.Buffer
		code := ask(t, passwordPayload, &out, 20*time.Second, func(u user) {
			if u.focus() != u.item(idPassword) {
				t.Error("the password must have the initial focus")
			}
			if char := call(procSendMessage, u.item(idPassword), 0x00d2 /* EM_GETPASSWORDCHAR */, 0, 0); char == 0 {
				t.Error("the password must be masked")
			}
			for _, invalid := range [][]uint16{nil, encode(strings.Repeat("x", 128)), encode(strings.Repeat("密", 43)), {'a', 0xd83d}} {
				u.enter(idPassword, invalid)
				u.waitFor("no error", func() bool { return u.text(idError) == "" })
				approve(u)
				u.waitFor("an error", func() bool { return u.text(idError) == passwordError })
			}
			u.enter(idPassword, encode(password))
			u.waitFor("the error to disappear", func() bool { return u.text(idError) == "" })
			approve(u)
		})
		if code != ExitApproved || out.String() != password {
			t.Errorf("%s: exit code %d, output %q", name, code, out.String())
		}
	}
}

func TestDialogShowsTheWholeRequest(t *testing.T) {
	long := strings.Repeat("0123456789", 5000) + "&end"
	payload := `{"host":"h","user":"a\tb","cwd":"/srv/x & y\u202e/` + strings.Repeat("d", 300) + `","argv":["/bin/sh","-c","` + long + `"]}`
	ask(t, payload, io.Discard, 10*time.Second, func(u user) {
		for id, want := range map[int]string{
			idTarget: `a\tb@h`, idCWD: `/srv/x & y\u202e/` + strings.Repeat("d", 300), idCommand: "/bin/sh -c '" + long + "'",
			idCountdown: "00:10",
		} {
			if got := u.text(id); got != want {
				t.Errorf("control %d shows %.80q, %d characters", id, got, len(got))
			}
		}
		call(procPostMessage, u.hwnd, wmClose, 0, 0)
	})
	ask(t, "not json\n\x00\x1b", io.Discard, 10*time.Second, func(u user) {
		if got := u.text(idCommand); got != "not json\r\n\\x00\\x1b" {
			t.Errorf("raw text %q", got)
		}
		_ = u.item(idPassword)
		call(procPostMessage, u.hwnd, wmClose, 0, 0)
	})
}

func TestDialogSwitchesToRawRequest(t *testing.T) {
	const parsed, raw = `/bin/echo 'a b' 'x\u202ey\n'`, `"x\u202ey\n"`
	var out bytes.Buffer
	code := ask(t, passwordPayload, &out, 10*time.Second, func(u user) {
		check := func(when string, wantRaw bool) {
			if got := u.text(idCommand); wantRaw != strings.Contains(got, raw) || !wantRaw && got != parsed {
				t.Errorf("%s: the command is %q", when, got)
			}
		}
		check("at first", false)
		call(procSendMessage, u.item(idRaw), bmClick, 0, 0)
		check("after a click on Raw JSON", true)
		call(procSendMessage, u.item(idParsed), bmClick, 0, 0)
		check("after a click on Parsed", false)
		// Enter presses the focused button here; it must not send the password.
		u.enter(idPassword, encode("secret"))
		for range 5 { // Show, Cancel, Approve, Parsed, Raw JSON.
			u.press(vkTab)
		}
		u.waitFor("focus on Raw JSON", func() bool { return u.focus() == u.item(idRaw) })
		u.press(vkReturn)
		u.waitFor("the raw request", func() bool { return strings.Contains(u.text(idCommand), raw) })
		call(procPostMessage, u.hwnd, wmClose, 0, 0)
	})
	if code != ExitCancelled || out.Len() != 0 {
		t.Errorf("exit code %d, output %q", code, out.String())
	}
}

func TestDialogRevealsPassword(t *testing.T) {
	var out bytes.Buffer
	code := ask(t, passwordPayload, &out, 10*time.Second, func(u user) {
		u.enter(idPassword, encode("secret"))
		// An owner-drawn button reports every second fast click in a different way.
		for i, notification := range []uintptr{bnClicked, bnDoubleClicked, bnClicked, bnDoubleClicked} {
			call(procSendMessage, u.hwnd, wmCommand, idReveal|notification<<16, u.item(idReveal))
			masked := call(procSendMessage, u.item(idPassword), 0x00d2 /* EM_GETPASSWORDCHAR */, 0, 0) != 0
			if masked != (i%2 == 1) || u.focus() != u.item(idPassword) {
				t.Errorf("click %d: masked %v, or the password lost the focus", i+1, masked)
			}
		}
		u.press(vkReturn)
	})
	if code != ExitApproved || out.String() != "secret" {
		t.Errorf("exit code %d, output %q", code, out.String())
	}
}

// A rich edit control may parse text with this prefix, which could show something else than the request.
func TestDialogShowsRichTextAsItIs(t *testing.T) {
	const payload = `{\rtf1 shown{\v hidden}}`
	ask(t, payload, io.Discard, 10*time.Second, func(u user) {
		if got := u.text(idCommand); got != payload {
			t.Errorf("the command is %q", got)
		}
		call(procPostMessage, u.hwnd, wmClose, 0, 0)
	})
}

func TestChoosePalette(t *testing.T) {
	if choosePalette("light") != lightPalette || choosePalette("dark") != darkPalette {
		t.Error("the environment variable must decide")
	}
	if got := choosePalette("other"); got != choosePalette("") {
		t.Errorf("an unknown theme must count as none, got %+v", got)
	}
	if got := colorRef(0x123456); got != 0x563412 {
		t.Errorf("color %#x", got)
	}
}

// A value may only exceed its visible lines if there is a scroll bar to reach the rest.
func TestDialogHidesNoLineWithoutScrollBar(t *testing.T) {
	if !interactiveDesktop() {
		t.Skip("needs an interactive desktop")
	}
	for _, length := range []int{20, 22, 64, 120} {
		for _, word := range []int{7, 12, 19, 34, 64, 1000} {
			value := ""
			for len(value) < length {
				value += strings.Repeat("a", min(word, length-len(value)))
				if len(value) < length {
					value += "-" // Text wraps here before the line is full.
				}
			}
			d := newDialog(Review{Target: value, RunAs: value, ExecTimeout: value, CWD: value}, io.Discard, time.Minute)
			func() {
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				dialogMu.Lock()
				defer dialogMu.Unlock()
				registerClass()
				startGDIPlus()
				_ = msftedit.Load()
				active = d
				defer func() { active = nil }()
				defer d.deleteFonts()
				if !d.create() {
					t.Fatal("cannot create the dialog")
				}
				defer call(procDestroyWindow, d.hwnd)
				for _, dpi := range []int{96, 120, 144, 192} {
					d.layout(dpi)
					for i, row := range d.rows {
						lines := call(procSendMessage, row.value, emGetLineCount, 0, 0)
						style, _, _ := user32.NewProc("GetWindowLongW").Call(row.value, ^uintptr(15)) // GWL_STYLE
						if lines > detailMaxLines && style&wsVScroll == 0 {
							t.Errorf("row %d hides some of %d lines of %q at %d DPI", i, lines, value, dpi)
						}
					}
				}
			}()
		}
	}
}

func TestDialogNeverCutsText(t *testing.T) {
	// More than 64 KiB, and more characters than an edit control takes by default.
	argument := strings.Repeat("0123456789", 20_000) + "中😀&end"
	cwd := "/srv/" + strings.Repeat("目录/", 25_000) + "end"
	payload := `{"host":"h","cwd":` + pytext.ASCIIJSONString(cwd) + `,"argv":["/bin/echo",` + pytext.ASCIIJSONString(argument) + `]}`
	code := ask(t, payload, io.Discard, 60*time.Second, func(u user) {
		if got := u.text(idCommand); got != "/bin/echo '"+argument+"'" {
			t.Errorf("the command has %d bytes, want %d", len(got), len(argument)+12)
		}
		if got := u.text(idCWD); got != cwd {
			t.Errorf("the directory has %d bytes, want %d", len(got), len(cwd))
		}
		for _, id := range []int{idCommand, idCWD, idTarget} {
			if limit := call(procSendMessage, u.item(id), 0x00d5 /* EM_GETLIMITTEXT */, 0, 0); limit < 1<<30 {
				t.Errorf("control %d is limited to %d characters", id, limit)
			}
		}
		call(procPostMessage, u.hwnd, wmClose, 0, 0)
	})
	if code != ExitCancelled {
		t.Errorf("exit code %d", code)
	}
}

// hasQuitMessage reports whether WM_QUIT is waiting on this thread, and removes it.
func hasQuitMessage() bool {
	const wmQuit, pmRemove = 0x0012, 1
	var msg message
	found, _, _ := user32.NewProc("PeekMessageW").Call(uintptr(unsafe.Pointer(&msg)), 0, wmQuit, wmQuit, pmRemove)
	return found != 0
}

func TestDialogEndsBeforeItsLoop(t *testing.T) {
	if !interactiveDesktop() {
		t.Skip("needs an interactive desktop")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var out bytes.Buffer
	code := runWithOptions(strings.NewReader(rootPayload), &out, options{OnCreated: func(windows.Handle) {
		t.Error("an expired dialog must not be shown")
	}})
	if code != ExitTimeout || out.Len() != 0 || hasQuitMessage() {
		t.Errorf("expired at once: exit code %d, output %q, or a message is left", code, out.String())
	}
	code = runWithOptions(strings.NewReader(rootPayload), &out, options{DialogTimeout: 10 * time.Second, OnCreated: func(hwnd windows.Handle) {
		call(procSendMessage, uintptr(hwnd), wmClose, 0, 0) // Handled right here, before the loop.
	}})
	if code != ExitCancelled || out.Len() != 0 || hasQuitMessage() {
		t.Errorf("closed at once: exit code %d, output %q, or a message is left", code, out.String())
	}

	// Like showDialog when it gives up after creating the window.
	dialogMu.Lock()
	defer dialogMu.Unlock()
	d := newDialog(ParsePayload([]byte(passwordPayload)), &out, time.Minute)
	active = d
	defer func() { active = nil }()
	defer d.deleteFonts()
	if !d.create() {
		t.Fatal("cannot create the dialog")
	}
	call(procDestroyWindow, d.hwnd)
	if !d.closed || d.result != ExitError || hasQuitMessage() {
		t.Errorf("destroyed: closed %v, result %d, or a message is left", d.closed, d.result)
	}
}

func TestDialogIgnoresMalformedDPIChanges(t *testing.T) {
	size := func(u user) (r windows.Rect) {
		_, _, _ = procGetWindowRect.Call(u.hwnd, uintptr(unsafe.Pointer(&r)))
		return r
	}
	code := ask(t, rootPayload, io.Discard, 10*time.Second, func(u user) {
		before := size(u)
		position := before
		call(procSendMessage, u.hwnd, wmDpiChanged, 0, 0)
		call(procSendMessage, u.hwnd, wmDpiChanged, 192|192<<16, 0)
		_, _, _ = procSendMessage.Call(u.hwnd, wmDpiChanged, 0, uintptr(unsafe.Pointer(&position)))
		if after := size(u); after != before {
			t.Errorf("the window changed from %+v to %+v", before, after)
		}
		_, _, _ = procSendMessage.Call(u.hwnd, wmDpiChanged, 192|192<<16, uintptr(unsafe.Pointer(&position)))
		_, _, _ = procSendMessage.Call(u.hwnd, wmDpiChanged, 96|96<<16, uintptr(unsafe.Pointer(&position)))
		if after := size(u); after.Left != before.Left || after.Top != before.Top || after.Right <= after.Left {
			t.Errorf("the window moved from %+v to %+v", before, after)
		}
		call(procPostMessage, u.hwnd, wmClose, 0, 0)
	})
	if code != ExitCancelled {
		t.Errorf("exit code %d", code)
	}
}

type brokenPipe struct{}

func (brokenPipe) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }
func (brokenPipe) Read([]byte) (int, error)  { return 0, errors.New("broken pipe") }

func TestDialogPipeErrors(t *testing.T) {
	code := ask(t, passwordPayload, brokenPipe{}, 10*time.Second, func(u user) {
		u.enter(idPassword, encode("secret"))
		u.press(vkReturn)
	})
	if code != ExitError {
		t.Errorf("a password that was not delivered must not count as approval: exit code %d", code)
	}
	if code := Run(brokenPipe{}, io.Discard); code != ExitError {
		t.Errorf("unreadable request: exit code %d", code)
	}
}

// TestSubprocess runs the real binary the way the daemon does.
func TestSubprocess(t *testing.T) {
	if !interactiveDesktop() {
		t.Skip("needs an interactive desktop")
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("the go command is not installed")
	}
	binary := filepath.Join(t.TempDir(), "ghosthand.exe")
	build := exec.Command(goTool, "build", "-o", binary, "github.com/skir-hz/ghosthand/cmd/ghosthand")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var exit *exec.ExitError
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second) // It must not open a dialog and wait.
	defer cancel()
	out, err := exec.CommandContext(ctx, binary, "__sudo-prompt", "--timeout=1").Output()
	if !errors.As(err, &exit) || exit.ExitCode() != ExitError || len(out) != 0 {
		t.Errorf("extra argument: %v, output %q", err, out)
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), binary, "__sudo-prompt")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(passwordPayload), &stdout, &stderr
	// HideWindow asks the child to hide its first window; the dialog must ignore that.
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var hwnd windows.HWND
	find := syscall.NewCallback(func(candidate windows.HWND, _ uintptr) uintptr {
		var pid uint32
		var name [64]uint16
		_, _ = windows.GetWindowThreadProcessId(candidate, &pid)
		_, _ = windows.GetClassName(candidate, &name[0], int32(len(name)))
		if pid == uint32(cmd.Process.Pid) && windows.UTF16ToString(name[:]) == className && windows.IsWindowVisible(candidate) {
			hwnd = candidate
			return 0
		}
		return 1
	})
	for deadline := time.Now().Add(15 * time.Second); hwnd == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		_ = windows.EnumWindows(find, nil)
	}
	if hwnd == 0 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("the dialog did not appear; stderr %q", stderr.String())
	}
	call(procPostMessage, uintptr(hwnd), wmClose, 0, 0)
	err = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != ExitCancelled || stdout.Len() != 0 || stderr.Len() != 0 {
		t.Errorf("exit code %d (%v), stdout %q, stderr %q", code, err, stdout.String(), stderr.String())
	}
}
