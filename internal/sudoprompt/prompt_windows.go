package sudoprompt

import (
	"fmt"
	"io"
	"math"
	"os"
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
	passwordMask           = '●'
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
	idParsed
	idRaw
	idReveal
)

// Index of each row in dialog.rows.
const (
	rowTarget = iota
	rowRunAs
	rowTimeout
	rowCWD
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

	hwnd         uintptr
	dpi          int
	width        int // Of the client area.
	colors       palette
	monoFace     string
	fonts        struct{ body, bold, title, mono uintptr }
	heading      uintptr
	subtitle     uintptr
	rows         []detailRow
	commandLabel uintptr
	parsed       uintptr
	raw          uintptr
	command      uintptr
	notice       uintptr // Label of the password, or the text that explains why there is none.
	password     uintptr // 0 without a password.
	reveal       uintptr // 0 without a password.
	errLabel     uintptr
	hint         uintptr
	clock        uintptr
	cancel       uintptr
	approve      uintptr
	focus        uintptr // Control that gets the focus back when the window is activated.

	// What paint draws around the controls.
	shapes struct {
		shield, clock, details, divider, badge, command, segments area

		secret     area // Around the password, or around the notice if there is none.
		commandBar int  // Height of the title of the command.
	}
	focused  uintptr // Control that is drawn as focused.
	hovered  uintptr // Button under the pointer.
	showRaw  bool
	revealed bool
	invalid  bool // The error about the password is visible.

	total     time.Duration
	remaining time.Duration
	seconds   int // remaining, rounded up.
	deadline  time.Time
	nextRaise time.Time
	flashed   bool
}

type detailRow struct{ label, value uintptr }

var (
	dialogMu sync.Mutex // One dialog per process; Windows calls wndProc without any context.
	active   *dialog

	registerClass = sync.OnceValue(func() bool {
		cursor := call(procLoadCursor, 0, idcArrow)
		class := wndClassEx{
			// Callbacks are never freed, so there may only be one.
			wndProc:   syscall.NewCallback(wndProc),
			instance:  moduleInstance(),
			cursor:    cursor,
			className: utf16Text(className),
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

func newDialog(review Review, stdout io.Writer, timeout time.Duration) *dialog {
	d := &dialog{review: review, stdout: stdout, result: ExitError, total: max(timeout, 1), monoFace: "Consolas"}
	d.colors = choosePalette(os.Getenv(themeEnv))
	// Not Cascadia Code: its ligatures would show != as a single character.
	if hasFont("Cascadia Mono") {
		d.monoFace = "Cascadia Mono"
	}
	return d
}

func showDialog(review Review, stdout io.Writer, opts options) int {
	// A window belongs to the thread that created it, and only that thread receives its messages.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dialogMu.Lock()
	defer dialogMu.Unlock()

	enableDPIAwareness()
	if !registerClass() || !startGDIPlus() || msftedit.Load() != nil {
		return ExitError
	}
	d := newDialog(review, stdout, opts.DialogTimeout)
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
		d.trackFocus()
		got, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		switch int32(got) {
		case 0: // WM_QUIT.
			return d.result
		case -1:
			d.inLoop = false
			d.finish(ExitError)
			return ExitError
		}
		switch {
		case msg.message == wmKeyDown && d.handleKey(msg.wParam):
			continue
		case msg.message == wmMouseMove:
			d.hover(msg.hwnd)
		case msg.message == wmMouseLeave && msg.hwnd == d.hovered:
			d.hover(0)
		}
		if handled, _, _ := procIsDialogMessage.Call(d.hwnd, uintptr(unsafe.Pointer(&msg))); handled != 0 {
			continue
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessage.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

// trackFocus redraws the borders when the focus has moved.
func (d *dialog) trackFocus() {
	if focus := call(procGetFocus); focus != d.focused {
		d.focused = focus
		d.redraw(d.shapes.command)
		d.redraw(d.shapes.secret)
	}
}

// hover highlights the button under the pointer, if hwnd is one.
func (d *dialog) hover(hwnd uintptr) {
	if !d.isButton(hwnd) {
		hwnd = 0
	}
	if hwnd == d.hovered {
		return
	}
	for _, button := range []uintptr{d.hovered, hwnd} {
		if button != 0 {
			call(procInvalidateRect, button, 0, 0)
		}
	}
	d.hovered = hwnd
	if hwnd != 0 {
		track := trackMouse{flags: tmeLeave, hwnd: hwnd}
		track.size = uint32(unsafe.Sizeof(track))
		_, _, _ = procTrackMouseEvent.Call(uintptr(unsafe.Pointer(&track)))
	}
}

func (d *dialog) isButton(hwnd uintptr) bool {
	return hwnd != 0 && slices.Contains([]uintptr{d.cancel, d.approve, d.parsed, d.raw, d.reveal}, hwnd)
}

func (d *dialog) redraw(a area) {
	rect := a.rect()
	_, _, _ = procInvalidateRect.Call(d.hwnd, uintptr(unsafe.Pointer(&rect)), 0)
}

// toggle presses a button that only changes what the dialog shows. It reports whether hwnd is one.
func (d *dialog) toggle(hwnd uintptr) bool {
	switch hwnd {
	case 0:
		return false
	case d.parsed, d.raw:
		if raw := hwnd == d.raw; raw != d.showRaw {
			d.showRaw = raw
			if !d.renderCommand() {
				d.finish(ExitError)
				return true
			}
			call(procInvalidateRect, d.parsed, 0, 0)
			call(procInvalidateRect, d.raw, 0, 0)
		}
		return true
	case d.reveal:
		d.revealed = !d.revealed
		mask, caption := uintptr(passwordMask), "Show"
		if d.revealed {
			mask, caption = 0, "Hide"
		}
		call(procSendMessage, d.password, emSetPasswordChar, mask, 0)
		call(procInvalidateRect, d.password, 0, 1)
		setText(d.reveal, caption)
		call(procInvalidateRect, d.reveal, 0, 0)
		call(procSetFocus, d.password)
		return true
	}
	return false
}

// handleKey reports whether it consumed the key; IsDialogMessage takes care of all others.
func (d *dialog) handleKey(key uintptr) bool {
	switch key {
	case vkReturn, vkExecute:
		if d.toggle(call(procGetFocus)) {
			return true
		}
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
		case (code == bnClicked || code == bnDoubleClicked) && d.toggle(lParam):
		case lParam != 0 && lParam == d.approve && code == bnClicked:
			d.tryApprove()
		case lParam != 0 && lParam == d.password && code == enChange && d.errLabel != 0:
			d.showError("")
		}
		return 0
	case wmPaint:
		d.onPaint()
		return 0
	case wmEraseBkgnd: // paint covers everything.
		return 1
	case wmDrawItem:
		if lParam != 0 {
			d.drawButton(*(**drawItem)(unsafe.Pointer(&lParam)))
		}
		return 1
	case wmSetCursor:
		if d.isButton(wParam) {
			call(procSetCursor, call(procLoadCursor, 0, idcHand))
			return 1
		}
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
	case wmCtlColorStatic, wmCtlColorEdit: // Read-only edit controls send the former.
		text, back := d.controlColors(lParam)
		call(procSetTextColor, wParam, uintptr(colorRef(text)))
		call(procSetBkColor, wParam, uintptr(colorRef(back)))
		call(procSetDCBrushColor, wParam, uintptr(colorRef(back)))
		return call(procGetStockObject, dcBrush)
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

func windowText(hwnd uintptr) string {
	units := make([]uint16, call(procGetWindowTextLength, hwnd)+1)
	n, _, _ := procGetWindowText.Call(hwnd, uintptr(unsafe.Pointer(&units[0])), uintptr(len(units)))
	return string(utf16.Decode(units[:n]))
}

// setDetail fills a read-only edit control. It reports whether the control has taken the text as it is,
// since nobody may approve a request of which a part is missing or, as RTF in a rich edit control, changed.
func setDetail(hwnd uintptr, text string) bool {
	setText(hwnd, text)
	return windowText(hwnd) == text
}

// renderCommand shows the command, or the whole request. It reports whether all of it is there.
func (d *dialog) renderCommand() bool {
	head, rest := d.review.commandText(d.showRaw)
	complete := setDetail(d.command, strings.ReplaceAll(head+rest, "\n", "\r\n"))
	d.colorCommand()
	return complete
}

// colorCommand highlights the executable.
func (d *dialog) colorCommand() {
	paint := func(scope uintptr, color uint32) {
		format := charFormat{mask: cfmColor, color: colorRef(color)}
		format.size = uint32(unsafe.Sizeof(format))
		_, _, _ = procSendMessage.Call(d.command, emSetCharFormat, scope, uintptr(unsafe.Pointer(&format)))
	}
	paint(scfAll, d.colors.text)
	if head, _ := d.review.commandText(d.showRaw); head != "" {
		call(procSendMessage, d.command, emSetSel, 0, uintptr(len(utf16.Encode([]rune(head)))))
		paint(scfSelection, d.colors.accent)
	}
	call(procSendMessage, d.command, emSetSel, 0, 0)
}

func (d *dialog) showError(text string) {
	setText(d.errLabel, text)
	if invalid := text != ""; invalid != d.invalid {
		d.invalid = invalid
		d.redraw(d.shapes.secret)
	}
}

func (d *dialog) create() bool {
	class, title := utf16Text(className), utf16Text(windowTitle)
	hwnd, _, _ := procCreateWindowEx.Call(wsExTopmost|wsExAppWindow, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)),
		windowStyle, 0, 0, 0, 0, 0, 0, moduleInstance(), 0)
	if hwnd == 0 {
		return false
	}
	d.hwnd = hwnd
	d.styleFrame()

	// The Tab key follows the order in which the controls are created.
	d.heading = d.control("STATIC", "Authorize Root Execution", ssNoPrefix, 0)
	d.clock = d.control("STATIC", "", ssNoPrefix|ssCenter, idCountdown)
	d.subtitle = d.control("STATIC", "Review target host and command before granting one-time sudo access.", ssNoPrefix, 0)
	complete := true
	for _, row := range []struct {
		label, value string
		id           uintptr
		// Longer values, in bytes, get a scroll bar because they may exceed detailMaxLines. Text can wrap
		// early, but any two lines hold more than one full line, so this is a bit less than two full lines.
		scrollLength int
	}{
		rowTarget:  {"TARGET HOST", d.review.Target, idTarget, 64},
		rowRunAs:   {"RUN AS", d.review.RunAs, 0, 20},
		rowTimeout: {"EXEC TIMEOUT", d.review.ExecTimeout, 0, 22},
		rowCWD:     {"WORKING DIRECTORY (CWD)", d.review.CWD, idCWD, 120},
	} {
		value := VisibleLine(row.value)
		style := uintptr(esMultiline | esReadOnly | esAutoVScroll)
		if len(value) > row.scrollLength {
			style |= wsVScroll | wsTabStop
		}
		control := detailRow{d.control("STATIC", row.label, ssNoPrefix, 0), d.control("EDIT", "", style, row.id)}
		d.rows = append(d.rows, control)
		call(procSendMessage, control.value, emSetLimitText, 0, 0) // As much as possible, instead of 32 KiB.
		complete = setDetail(control.value, value) && complete
	}
	d.commandLabel = d.control("STATIC", "COMMAND PAYLOAD", ssNoPrefix, 0)
	d.parsed = d.control("BUTTON", "Parsed", bsOwnerDraw|wsTabStop, idParsed)
	d.raw = d.control("BUTTON", "Raw JSON", bsOwnerDraw|wsTabStop, idRaw)
	d.command = d.control(richEditClass, "", esMultiline|esReadOnly|esAutoVScroll|wsVScroll|wsTabStop, idCommand)
	call(procSendMessage, d.command, emExLimitText, 0, math.MaxInt32-1)
	call(procSendMessage, d.command, emSetBkgndColor, 0, uintptr(colorRef(d.colors.input)))
	hint := "Click Approve, or press Esc to cancel"
	if d.review.RequirePassword {
		d.notice = d.control("STATIC", "Sudo Password", ssNoPrefix, 0)
		d.errLabel = d.control("STATIC", "", ssNoPrefix|ssRight, idError)
		d.password = d.control("EDIT", "", esPassword|esAutoHScroll|wsTabStop, idPassword)
		call(procSendMessage, d.password, emSetLimitText, passwordInputLimit, 0)
		call(procSendMessage, d.password, emSetPasswordChar, passwordMask, 0)
		d.reveal = d.control("BUTTON", "Show", bsOwnerDraw|wsTabStop, idReveal)
		hint = "Enter approves, Esc cancels"
	} else {
		d.notice = d.control("STATIC", "The target user is already root; no sudo password is required.", ssNoPrefix, 0)
	}
	d.hint = d.control("STATIC", hint, ssNoPrefix, 0)
	d.cancel = d.control("BUTTON", "Cancel", bsOwnerDraw|wsTabStop, idCancel)
	d.approve = d.control("BUTTON", "Approve && Run Once", bsOwnerDraw|wsTabStop, idApprove) // "&&" shows as "&".
	complete = complete && !slices.Contains(d.controls(), 0)
	if complete {
		if d.colors.dark && procSetWindowTheme.Find() == nil {
			theme := utf16Text("DarkMode_Explorer") // Dark scroll bars.
			for _, control := range []uintptr{d.command, d.rows[rowTarget].value, d.rows[rowRunAs].value, d.rows[rowTimeout].value, d.rows[rowCWD].value} {
				_, _, _ = procSetWindowTheme.Call(control, uintptr(unsafe.Pointer(theme)), 0)
			}
		}
		d.layout(windowDPI(d.hwnd))
		// Only now, because wrapping a long command again for each change of font and size takes seconds.
		complete = d.renderCommand()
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
	list := []uintptr{d.heading, d.subtitle, d.clock, d.commandLabel, d.parsed, d.raw, d.command, d.notice, d.hint, d.cancel, d.approve}
	for _, row := range d.rows {
		list = append(list, row.label, row.value)
	}
	if d.review.RequirePassword {
		list = append(list, d.password, d.reveal, d.errLabel)
	}
	return list
}

const windowStyle = wsOverlapped | wsCaption | wsSysMenu | wsMinimizeBox | wsClipChildren

// Sizes at 100% scaling.
const (
	windowWidth    = 600
	windowMargin   = 24
	progressHeight = 3
	cardRadius     = 8
	cardPadding    = 14
	buttonRadius   = 6
	shieldWidth    = 42
	shieldHeight   = 44

	detailMaxLines  = 3
	commandLines    = 8
	commandMinLines = 3 // On a screen that is too low for commandLines.
)

func (d *dialog) px(v int) int { return v * d.dpi / defaultDPI }

// layout sizes the window and its controls for a screen resolution.
func (d *dialog) layout(dpi int) {
	d.dpi = dpi
	px, shapes := d.px, &d.shapes
	old := d.fonts
	d.fonts.body = newFont(9, dpi, 400, "Segoe UI")
	d.fonts.bold = newFont(9, dpi, 600, "Segoe UI")
	d.fonts.title = newFont(16, dpi, 600, "Segoe UI")
	d.fonts.mono = newFont(10, dpi, 400, d.monoFace)
	setFont := func(font uintptr, controls ...uintptr) {
		for _, control := range controls {
			call(procSendMessage, control, wmSetFont, font, 1)
		}
	}
	setFont(d.fonts.body, d.subtitle, d.notice, d.password, d.errLabel, d.hint)
	setFont(d.fonts.bold, d.commandLabel, d.parsed, d.raw, d.reveal, d.cancel, d.approve)
	if d.password != 0 {
		setFont(d.fonts.bold, d.notice)
	}
	setFont(d.fonts.title, d.heading)
	setFont(d.fonts.mono, d.command, d.clock)
	d.colorCommand() // The font resets the colors.
	for _, row := range d.rows {
		setFont(d.fonts.bold, row.label)
		setFont(d.fonts.mono, row.value)
	}
	for _, font := range []uintptr{old.body, old.bold, old.title, old.mono} {
		call(procDeleteObject, font)
	}

	place := placeControl
	body, mono, title := fontHeight(d.fonts.body, dpi), fontHeight(d.fonts.mono, dpi), fontHeight(d.fonts.title, dpi)
	margin, pad, line := px(windowMargin), px(cardPadding), px(1)
	d.width = px(windowWidth)
	inner := d.width - 2*margin
	y := px(22)

	// Header.
	shapes.shield = area{margin, y, px(shieldWidth), px(shieldHeight)}
	shapes.clock = area{d.width - margin - px(70), y, px(70), px(28)}
	place(d.clock, shapes.clock.x+px(10), y+(px(28)-mono)/2, px(50), mono)
	textX := margin + px(shieldWidth+12)
	textWidthLeft := shapes.clock.x - px(8) - textX
	place(d.heading, textX, y-px(3), textWidthLeft, title)
	place(d.subtitle, textX, y-px(3)+title+px(2), d.width-margin-textX, body)
	y += max(px(shieldHeight), title+body) + px(16)

	// Details. An edit control only knows its line count once it has its width.
	placeValue := func(control uintptr, x, y, w int) int {
		place(control, x, y, w, mono)
		h := min(int(call(procSendMessage, control, emGetLineCount, 0, 0)), detailMaxLines) * mono
		place(control, x, y, w, h)
		return h
	}
	target, runAs, timeout, cwd := d.rows[rowTarget], d.rows[rowRunAs], d.rows[rowTimeout], d.rows[rowCWD]
	shapes.details = area{x: margin, y: y, w: inner}
	column, gap, x := px(104), px(14), margin+pad
	right := margin + inner - pad
	runAsX, timeoutX := right-2*column-gap, right-column
	y += px(11)
	place(target.label, x, y, runAsX-gap-x, body)
	place(runAs.label, runAsX, y, column, body)
	place(timeout.label, timeoutX, y, column, body)
	y += body + px(6)
	badgePad := px(7)
	// One character more, because an edit control wraps text that only just fits.
	badgeWidth := min(textWidth(d.fonts.mono, windowText(runAs.value)+"0"), column-2*badgePad)
	badgeHeight := placeValue(runAs.value, runAsX+badgePad, y, badgeWidth)
	shapes.badge = area{runAsX, y - px(2), badgeWidth + 2*badgePad, badgeHeight + px(4)}
	y += max(placeValue(target.value, x, y, runAsX-gap-x), badgeHeight, placeValue(timeout.value, timeoutX, y, column)) + px(11)
	shapes.divider = area{margin + line, y, inner - 2*line, line}
	y += line + px(9)
	place(cwd.label, x, y, right-x, body)
	y += body + px(4)
	y += placeValue(cwd.value, x, y, right-x) + px(11)
	shapes.details.h = y - shapes.details.y
	y += px(12)

	screen := workArea()
	for lines := commandLines; ; lines-- {
		height := d.layoutLower(y, lines, body, mono)
		frame := windows.Rect{Right: int32(d.width), Bottom: int32(height)}
		if procAdjustWindowRectExForDpi.Find() == nil {
			_, _, _ = procAdjustWindowRectExForDpi.Call(uintptr(unsafe.Pointer(&frame)), windowStyle, 0, wsExTopmost|wsExAppWindow, uintptr(dpi))
		} else {
			_, _, _ = procAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&frame)), windowStyle, 0, wsExTopmost|wsExAppWindow)
		}
		if lines > commandMinLines && frame.Bottom-frame.Top > screen.Bottom-screen.Top {
			continue
		}
		call(procSetWindowPos, d.hwnd, 0, 0, 0, uintptr(frame.Right-frame.Left), uintptr(frame.Bottom-frame.Top),
			swpNoMove|swpNoZOrder|swpNoActivate)
		break
	}
	call(procInvalidateRect, d.hwnd, 0, 0)
}

func placeControl(control uintptr, x, y, w, h int) {
	call(procSetWindowPos, control, 0, uintptr(x), uintptr(y), uintptr(w), uintptr(h), swpNoZOrder|swpNoActivate)
}

// layoutLower places the command, which gets the given number of lines, and all below it. body and mono are
// line heights. It returns the height of the client area.
func (d *dialog) layoutLower(y, lines, body, mono int) int {
	px, shapes, place := d.px, &d.shapes, placeControl
	margin, pad := px(windowMargin), px(cardPadding)
	inner, x := d.width-2*margin, margin+pad

	// Command.
	segment, parsedWidth, rawWidth := body+px(6), px(62), px(74)
	shapes.commandBar = segment + 2*px(2) + 2*px(6)
	shapes.command = area{margin, y, inner, shapes.commandBar + lines*mono + 2*px(9)}
	shapes.segments = area{margin + inner - px(8) - parsedWidth - rawWidth - 2*px(2), y + px(6), parsedWidth + rawWidth + 2*px(2), segment + 2*px(2)}
	place(d.commandLabel, x, y+(shapes.commandBar-body)/2, px(200), body)
	place(d.parsed, shapes.segments.x+px(2), shapes.segments.y+px(2), parsedWidth, segment)
	place(d.raw, shapes.segments.x+px(2)+parsedWidth, shapes.segments.y+px(2), rawWidth, segment)
	place(d.command, x, y+shapes.commandBar+px(9), inner-pad-px(5), lines*mono)
	y += shapes.command.h + px(14)

	// Password, or the reason why there is none.
	if d.password != 0 {
		noticeWidth := px(120)
		place(d.notice, margin, y, noticeWidth, body)
		place(d.errLabel, margin+noticeWidth, y, inner-noticeWidth, body)
		y += body + px(6)
		revealWidth := px(52)
		shapes.secret = area{margin, y, inner, body + px(18)}
		place(d.password, margin+px(12), y+px(9), inner-revealWidth-px(24), body)
		place(d.reveal, margin+inner-revealWidth-px(5), y+px(5), revealWidth, shapes.secret.h-2*px(5))
	} else {
		shapes.secret = area{margin, y, inner, body + px(20)}
		place(d.notice, x, y+px(10), inner-2*pad, body)
	}
	y += shapes.secret.h + px(18)

	// Footer.
	buttonHeight, cancelWidth, approveWidth := body+px(18), px(92), px(168)
	place(d.approve, d.width-margin-approveWidth, y, approveWidth, buttonHeight)
	place(d.cancel, d.width-margin-approveWidth-px(8)-cancelWidth, y, cancelWidth, buttonHeight)
	place(d.hint, margin, y+(buttonHeight-body)/2, inner-approveWidth-cancelWidth-px(16), body)
	return y + buttonHeight + px(20)
}

// workArea is the part of the primary screen that the taskbar leaves free.
func workArea() (area windows.Rect) {
	_, _, _ = procSystemParametersInfo.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&area)), 0)
	return area
}

func (d *dialog) center() {
	area := workArea()
	var window windows.Rect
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
	filled := d.progressWidth()
	d.remaining = remaining
	if seconds := int(math.Ceil(remaining.Seconds())); seconds != d.seconds {
		d.seconds = seconds
		setText(d.clock, fmt.Sprintf("%02d:%02d", seconds/60, seconds%60))
		filled = -1 // The color may have changed as well.
	}
	if filled != d.progressWidth() {
		d.redraw(area{0, 0, d.width, d.px(progressHeight)})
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
			d.showError(passwordError)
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
