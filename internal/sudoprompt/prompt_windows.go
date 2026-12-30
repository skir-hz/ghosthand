package sudoprompt

import (
	"fmt"
	"io"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	windowTitle = "Ghosthand — sudo approval"
	className   = "GhosthandSudoPrompt"

	tickInterval           = 100 * time.Millisecond
	topmostRefreshInterval = 3 * time.Second
	passwordInputLimit     = 512 // UTF-16 units; more than can be valid, so nothing is cut off silently.

	redText = 0x002018b0 // 0x00BBGGRR
)

// Control IDs. IDOK (1) is not used on purpose: Windows sends it for the Enter key.
const (
	idCancel  = 2 // IDCANCEL, which Windows also sends for Esc.
	idApprove = 100 + iota
	idPassword
	idCommand
	idError
	idCountdown
	idTarget
	idCWD
)

type options struct {
	DialogTimeout time.Duration
	// OnCreated is called on the window thread once the dialog is visible. It must not block.
	OnCreated func(hwnd windows.Handle)
}

// Run shows the review that it reads from stdin and returns the exit code. It writes an approved password
// to stdout, which must be unbuffered, and never anything else.
func Run(stdin io.Reader, stdout io.Writer) int {
	return runWithOptions(stdin, stdout, options{DialogTimeout: DefaultDialogTimeout})
}

func runWithOptions(stdin io.Reader, stdout io.Writer, opts options) int {
	if !interactiveDesktop() {
		return ExitUnavailable
	}
	payload, err := io.ReadAll(stdin)
	if err != nil {
		return ExitError
	}
	return showDialog(ParsePayload(payload), stdout, opts)
}

// dialog is the state of the open window. Only the window thread uses it.
type dialog struct {
	review Review
	stdout io.Writer
	result int
	closed bool // The result is final and the window is gone.
	inLoop bool // WM_QUIT is only posted while loop is there to receive it.

	hwnd     uintptr
	dpi      int
	fonts    struct{ body, bold, title, mono uintptr }
	heading  uintptr
	subtitle uintptr
	rows     []detailRow
	command  uintptr
	notice   uintptr // Label of the password, or the text that explains why there is none.
	password uintptr // 0 without a password.
	errLabel uintptr
	hint     uintptr
	clock    uintptr
	cancel   uintptr
	approve  uintptr
	focus    uintptr // Control that gets the focus back when the window is activated.

	deadline  time.Time
	nextRaise time.Time
	flashed   bool
	clockText string
}

type detailRow struct{ label, value uintptr }

var (
	dialogMu sync.Mutex // One dialog per process; Windows calls wndProc without any context.
	active   *dialog

	registerClass = sync.OnceValue(func() bool {
		cursor := call(procLoadCursor, 0, idcArrow)
		class := wndClassEx{
			style: csHRedraw | csVRedraw,
			// Callbacks are never freed, so there may only be one.
			wndProc:    syscall.NewCallback(wndProc),
			instance:   moduleInstance(),
			cursor:     cursor,
			background: colorWindow + 1,
			className:  utf16Text(className),
		}
		class.size = uint32(unsafe.Sizeof(class))
		atom, _, _ := procRegisterClassEx.Call(uintptr(unsafe.Pointer(&class)))
		return atom != 0
	})
)

func moduleInstance() uintptr {
	var module windows.Handle
	_ = windows.GetModuleHandleEx(windows.GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT, nil, &module)
	return uintptr(module)
}

func showDialog(review Review, stdout io.Writer, opts options) int {
	// A window belongs to the thread that created it, and only that thread receives its messages.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dialogMu.Lock()
	defer dialogMu.Unlock()

	enableDPIAwareness()
	if !registerClass() {
		return ExitError
	}
	d := &dialog{review: review, stdout: stdout, result: ExitError}
	active = d
	defer func() { active = nil }()
	defer d.deleteFonts()
	if !d.create() {
		return ExitError
	}
	d.deadline = time.Now().Add(opts.DialogTimeout)
	if call(procSetTimer, d.hwnd, 1, uintptr(tickInterval.Milliseconds()), 0) == 0 {
		// Without the timer the dialog would never expire.
		d.finish(ExitError)
		return ExitError
	}
	d.tick()
	if !d.closed {
		d.show()
	}
	if !d.closed && opts.OnCreated != nil {
		opts.OnCreated(windows.Handle(d.hwnd))
	}
	if d.closed { // Expired or closed already, so loop would wait forever.
		return d.result
	}
	return d.loop()
}

// loop handles messages until the window is destroyed.
func (d *dialog) loop() int {
	d.inLoop = true
	var msg message
	for {
		got, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		switch int32(got) {
		case 0: // WM_QUIT.
			return d.result
		case -1:
			d.inLoop = false
			d.finish(ExitError)
			return ExitError
		}
		if msg.message == wmKeyDown && d.handleKey(msg.wParam) {
			continue
		}
		if handled, _, _ := procIsDialogMessage.Call(d.hwnd, uintptr(unsafe.Pointer(&msg))); handled != 0 {
			continue
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessage.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

// handleKey reports whether it consumed the key; IsDialogMessage takes care of all others.
func (d *dialog) handleKey(key uintptr) bool {
	switch key {
	case vkReturn, vkExecute:
		// Without a password, a stray Enter typed for another window must never approve anything.
		if d.password != 0 {
			if call(procGetFocus) == d.cancel {
				d.finish(ExitCancelled)
			} else {
				d.tryApprove()
			}
		}
		return true
	case vkEscape:
		d.finish(ExitCancelled)
		return true
	case vkTab:
		// A multi-line edit control claims the Tab key for itself.
		if focus := call(procGetFocus); d.isDetail(focus) {
			backwards := call(procGetKeyState, vkShift) & 0x8000 >> 15
			call(procSetFocus, call(procGetNextDlgTabItem, d.hwnd, focus, backwards))
			return true
		}
	}
	return false
}

func (d *dialog) isDetail(hwnd uintptr) bool {
	if hwnd == d.command {
		return true
	}
	for _, row := range d.rows {
		if hwnd == row.value {
			return true
		}
	}
	return false
}

func wndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	d := active
	if d == nil || d.hwnd != 0 && d.hwnd != hwnd {
		return call(procDefWindowProc, hwnd, msg, wParam, lParam)
	}
	switch msg {
	case wmCommand:
		id, code := wParam&0xffff, wParam>>16&0xffff
		switch {
		case id == idCancel && code == bnClicked:
			d.finish(ExitCancelled)
		case lParam != 0 && lParam == d.approve && code == bnClicked:
			d.tryApprove()
		case lParam != 0 && lParam == d.password && code == enChange && d.errLabel != 0:
			setText(d.errLabel, "")
		}
		return 0
	case wmClose:
		d.finish(ExitCancelled)
		return 0
	case wmTimer:
		d.tick()
		return 0
	case wmDestroy:
		d.closed = true
		d.wipePassword()
		// Without a loop the message would stay on the thread and end the next dialog there.
		if d.inLoop {
			call(procPostQuitMessage, 0)
		}
		return 0
	case wmActivate:
		if focus := call(procGetFocus); wParam&0xffff != 0 {
			d.flashed = false
		} else if call(procIsChild, hwnd, focus) != 0 {
			d.focus = focus
		}
	case wmSetFocus:
		call(procSetFocus, d.focus)
		return 0
	case wmCtlColorStatic: // Also sent for read-only edit controls.
		if lParam == d.errLabel || lParam == d.clock && time.Until(d.deadline) <= 10*time.Second {
			call(procSetTextColor, wParam, redText)
		}
		call(procSetBkMode, wParam, transparent)
		return call(procGetSysColorBrush, colorWindow)
	case wmDpiChanged:
		// Any program can send this message, so it may lack the resolution or the suggested position.
		if dpi := int(wParam & 0xffff); dpi > 0 && lParam != 0 {
			suggested := *(**windows.Rect)(unsafe.Pointer(&lParam))
			x, y := suggested.Left, suggested.Top
			d.layout(dpi)
			call(procSetWindowPos, hwnd, 0, uintptr(x), uintptr(y), 0, 0, swpNoSize|swpNoZOrder|swpNoActivate)
		}
		return 0
	}
	return call(procDefWindowProc, hwnd, msg, wParam, lParam)
}

// control creates a child window. text must already be free of control characters.
func (d *dialog) control(class, text string, style, id uintptr) uintptr {
	classPtr, textPtr := utf16Text(class), utf16Text(text)
	hwnd, _, _ := procCreateWindowEx.Call(0, uintptr(unsafe.Pointer(classPtr)), uintptr(unsafe.Pointer(textPtr)),
		wsChild|wsVisible|style, 0, 0, 0, 0, d.hwnd, id, moduleInstance(), 0)
	return hwnd
}

// setDetail fills a read-only edit control. It reports whether the control has taken the whole text, since
// nobody may approve a request of which a part is missing.
func setDetail(hwnd uintptr, text string) bool {
	call(procSendMessage, hwnd, emSetLimitText, 0, 0) // As much as possible, instead of 32 KiB.
	setText(hwnd, text)
	units := 0
	for _, r := range text {
		units += utf16.RuneLen(r)
	}
	return call(procGetWindowTextLength, hwnd) == uintptr(units)
}

func (d *dialog) create() bool {
	class, title := utf16Text(className), utf16Text(windowTitle)
	hwnd, _, _ := procCreateWindowEx.Call(wsExTopmost|wsExAppWindow, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)),
		windowStyle, 0, 0, 0, 0, 0, 0, moduleInstance(), 0)
	if hwnd == 0 {
		return false
	}
	d.hwnd = hwnd

	d.heading = d.control("STATIC", "Authorize root execution", ssNoPrefix, 0)
	d.clock = d.control("STATIC", "", ssNoPrefix|ssRight, idCountdown)
	d.subtitle = d.control("STATIC", "Review target host and command before granting one-time sudo access.", ssNoPrefix, 0)
	complete := true
	for _, row := range []struct {
		label, value string
		id           uintptr
	}{
		{"TARGET", d.review.Target, idTarget},
		{"RUN AS", d.review.RunAs, 0},
		{"EXEC TIMEOUT", d.review.ExecTimeout, 0},
		{"CWD", d.review.CWD, idCWD},
	} {
		value := VisibleLine(row.value)
		// An edit control wraps text at any character and can be scrolled, so no part of a long value is
		// out of reach. The scroll bar is only useful for values that exceed detailMaxLines.
		style := uintptr(esMultiline | esReadOnly | esAutoVScroll)
		if len(value) > detailScrollLength {
			style |= wsVScroll | wsTabStop
		}
		control := detailRow{d.control("STATIC", row.label, ssNoPrefix, 0), d.control("EDIT", "", style, row.id)}
		d.rows = append(d.rows, control)
		complete = setDetail(control.value, value) && complete
	}
	d.command = d.control("EDIT", "",
		esMultiline|esReadOnly|esAutoVScroll|wsVScroll|wsBorder|wsTabStop, idCommand)
	hint := "Click Approve, or press Esc to cancel"
	if d.review.RequirePassword {
		d.notice = d.control("STATIC", "Sudo password", ssNoPrefix, 0)
		d.errLabel = d.control("STATIC", "", ssNoPrefix|ssRight, idError)
		d.password = d.control("EDIT", "", esPassword|esAutoHScroll|wsBorder|wsTabStop, idPassword)
		call(procSendMessage, d.password, emSetLimitText, passwordInputLimit, 0)
		hint = "Enter approves, Esc cancels"
	} else {
		d.notice = d.control("STATIC", "The target user is already root; no sudo password is required.", ssNoPrefix, 0)
	}
	d.hint = d.control("STATIC", hint, ssNoPrefix, 0)
	d.cancel = d.control("BUTTON", "Cancel", bsPushButton|wsTabStop, idCancel)
	d.approve = d.control("BUTTON", "Approve && Run Once", bsPushButton|wsTabStop, idApprove) // "&&" shows as "&".
	complete = complete && !slices.Contains(d.controls(), 0)
	if complete {
		d.layout(windowDPI(d.hwnd))
		// Only now, because wrapping a long command again for each change of font and size takes seconds.
		complete = setDetail(d.command, strings.ReplaceAll(d.review.commandText(), "\n", "\r\n"))
	}
	if !complete {
		call(procDestroyWindow, d.hwnd)
		return false
	}
	d.center()
	d.focus = d.cancel
	if d.password != 0 {
		d.focus = d.password
	}
	return true
}

// controls returns every control that this dialog must have.
func (d *dialog) controls() []uintptr {
	list := []uintptr{d.heading, d.subtitle, d.clock, d.command, d.notice, d.hint, d.cancel, d.approve}
	for _, row := range d.rows {
		list = append(list, row.label, row.value)
	}
	if d.review.RequirePassword {
		list = append(list, d.password, d.errLabel)
	}
	return list
}

const (
	windowStyle = wsOverlapped | wsCaption | wsSysMenu | wsMinimizeBox

	detailMaxLines     = 3
	detailScrollLength = 100
	commandLines       = 9
)

// layout sizes the window and its controls for a screen resolution.
func (d *dialog) layout(dpi int) {
	d.dpi = dpi
	old := d.fonts
	d.fonts.body = newFont(9, dpi, 400, "Segoe UI")
	d.fonts.bold = newFont(9, dpi, 600, "Segoe UI")
	d.fonts.title = newFont(15, dpi, 600, "Segoe UI")
	d.fonts.mono = newFont(10, dpi, 400, "Consolas")
	px := func(v int) int { return v * dpi / 96 }
	setFont := func(font uintptr, controls ...uintptr) {
		for _, control := range controls {
			call(procSendMessage, control, wmSetFont, font, 1)
		}
	}
	setFont(d.fonts.body, d.subtitle, d.notice, d.password, d.errLabel, d.hint)
	setFont(d.fonts.bold, d.cancel, d.approve)
	setFont(d.fonts.title, d.heading, d.clock)
	setFont(d.fonts.mono, d.command)
	for _, row := range d.rows {
		setFont(d.fonts.bold, row.label)
		setFont(d.fonts.mono, row.value)
	}
	for _, font := range []uintptr{old.body, old.bold, old.title, old.mono} {
		call(procDeleteObject, font)
	}

	place := func(control uintptr, x, y, w, h int) {
		call(procSetWindowPos, control, 0, uintptr(x), uintptr(y), uintptr(w), uintptr(h), swpNoZOrder|swpNoActivate)
	}
	body, mono, title := fontHeight(d.fonts.body, dpi), fontHeight(d.fonts.mono, dpi), fontHeight(d.fonts.title, dpi)
	margin, width := px(20), px(600)
	inner := width - 2*margin
	y := px(16)
	place(d.heading, margin, y, inner-px(90), title)
	place(d.clock, width-margin-px(90), y, px(90), title)
	y += title + px(4)
	place(d.subtitle, margin, y, inner, body)
	y += body + px(14)
	labelWidth := px(104)
	for _, row := range d.rows {
		place(row.label, margin, y, labelWidth, body)
		place(row.value, margin+labelWidth, y, inner-labelWidth, mono)
		// The control only knows its line count once it has its width.
		lines := min(int(call(procSendMessage, row.value, emGetLineCount, 0, 0)), detailMaxLines)
		place(row.value, margin+labelWidth, y, inner-labelWidth, lines*mono)
		y += max(lines*mono, body) + px(6)
	}
	y += px(6)
	commandHeight := commandLines*mono + px(8)
	place(d.command, margin, y, inner, commandHeight)
	y += commandHeight + px(14)
	if d.password != 0 {
		noticeWidth := px(120)
		place(d.notice, margin, y, noticeWidth, body)
		place(d.errLabel, margin+noticeWidth, y, inner-noticeWidth, body)
		y += body + px(4)
		place(d.password, margin, y, inner, body+px(8))
		y += body + px(8)
	} else {
		place(d.notice, margin, y, inner, body)
		y += body
	}
	y += px(18)
	buttonHeight, cancelWidth, approveWidth := body+px(14), px(90), px(160)
	place(d.approve, width-margin-approveWidth, y, approveWidth, buttonHeight)
	place(d.cancel, width-margin-approveWidth-px(8)-cancelWidth, y, cancelWidth, buttonHeight)
	place(d.hint, margin, y+(buttonHeight-body)/2, inner-approveWidth-cancelWidth-px(16), body)
	y += buttonHeight + px(16)

	frame := windows.Rect{Right: int32(width), Bottom: int32(y)}
	if procAdjustWindowRectExForDpi.Find() == nil {
		_, _, _ = procAdjustWindowRectExForDpi.Call(uintptr(unsafe.Pointer(&frame)), windowStyle, 0, wsExTopmost|wsExAppWindow, uintptr(dpi))
	} else {
		_, _, _ = procAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&frame)), windowStyle, 0, wsExTopmost|wsExAppWindow)
	}
	call(procSetWindowPos, d.hwnd, 0, 0, 0, uintptr(frame.Right-frame.Left), uintptr(frame.Bottom-frame.Top),
		swpNoMove|swpNoZOrder|swpNoActivate)
}

func (d *dialog) center() {
	var area, window windows.Rect
	_, _, _ = procSystemParametersInfo.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&area)), 0)
	_, _, _ = procGetWindowRect.Call(d.hwnd, uintptr(unsafe.Pointer(&window)))
	x := area.Left + max(0, (area.Right-area.Left-(window.Right-window.Left))/2)
	y := area.Top + max(0, (area.Bottom-area.Top-(window.Bottom-window.Top))/2)
	call(procSetWindowPos, d.hwnd, 0, uintptr(x), uintptr(y), 0, 0, swpNoSize|swpNoZOrder|swpNoActivate)
}

// show makes the window visible. The first ShowWindow call of a process obeys its parent, which may have
// asked for hidden windows to avoid a console, so SetWindowPos has to do it.
func (d *dialog) show() {
	call(procSendMessage, d.hwnd, wmChangeUIState, uisClearFocus, 0)
	call(procSetWindowPos, d.hwnd, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpShowWindow)
	call(procSetForegroundWindow, d.hwnd)
	call(procSetFocus, d.focus)
	d.raise(true)
}

// raise keeps the dialog above other windows without taking the focus from them, and flashes its taskbar
// button once each time it loses the foreground.
func (d *dialog) raise(force bool) {
	d.nextRaise = time.Now().Add(topmostRefreshInterval)
	foreground := uintptr(windows.GetForegroundWindow()) == d.hwnd
	if (force || !foreground) && call(procIsIconic, d.hwnd) == 0 {
		call(procSetWindowPos, d.hwnd, hwndTopmost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate)
	}
	if !foreground && !d.flashed {
		info := flashInfo{hwnd: d.hwnd, flags: flashTray | flashTimerNoFG}
		info.size = uint32(unsafe.Sizeof(info))
		_, _, _ = procFlashWindowEx.Call(uintptr(unsafe.Pointer(&info)))
	}
	d.flashed = !foreground
}

func (d *dialog) tick() {
	remaining := time.Until(d.deadline)
	if remaining <= 0 {
		d.finish(ExitTimeout)
		return
	}
	seconds := int(math.Ceil(remaining.Seconds()))
	if text := fmt.Sprintf("%02d:%02d", seconds/60, seconds%60); text != d.clockText {
		d.clockText = text
		setText(d.clock, text)
	}
	if !d.nextRaise.IsZero() && !time.Now().Before(d.nextRaise) {
		d.raise(false)
	}
}

// finish closes the dialog with the given exit code. Only the first call counts.
func (d *dialog) finish(code int) {
	if d.closed {
		return
	}
	d.closed, d.result = true, code
	d.wipePassword()
	call(procDestroyWindow, d.hwnd)
}

func (d *dialog) tryApprove() {
	if d.closed {
		return
	}
	if !time.Now().Before(d.deadline) {
		d.finish(ExitTimeout)
		return
	}
	if d.review.RequirePassword {
		sent, err := d.sendPassword()
		if err != nil {
			d.finish(ExitError)
			return
		}
		if !sent {
			setText(d.errLabel, passwordError)
			call(procSetFocus, d.password)
			return
		}
	}
	d.finish(ExitApproved)
}

// sendPassword writes the password to stdout if it is valid. Its copies are cleared right away, so it
// must never become a string.
func (d *dialog) sendPassword() (sent bool, err error) {
	units := make([]uint16, call(procGetWindowTextLength, d.password)+1)
	defer func() {
		clear(units)
		runtime.KeepAlive(units)
	}()
	n, _, _ := procGetWindowText.Call(d.password, uintptr(unsafe.Pointer(&units[0])), uintptr(len(units)))
	password, ok := DecodeUTF16Strict(units[:n])
	defer func() {
		clear(password)
		runtime.KeepAlive(password)
	}()
	if !ok || !ValidatePassword(password) {
		return false, nil
	}
	_, err = d.stdout.Write(password)
	return err == nil, err
}

// wipePassword overwrites the text buffer of the edit control before emptying it.
func (d *dialog) wipePassword() {
	if d.password == 0 {
		return
	}
	setText(d.password, strings.Repeat("*", int(call(procGetWindowTextLength, d.password))))
	setText(d.password, "")
	call(procSendMessage, d.password, emEmptyUndo, 0, 0)
}

func (d *dialog) deleteFonts() {
	for _, font := range []uintptr{d.fonts.body, d.fonts.bold, d.fonts.title, d.fonts.mono} {
		call(procDeleteObject, font)
	}
}
