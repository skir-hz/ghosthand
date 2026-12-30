package sudoprompt

import (
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32  = windows.NewLazySystemDLL("user32.dll")
	gdi32   = windows.NewLazySystemDLL("gdi32.dll")
	shcore  = windows.NewLazySystemDLL("shcore.dll")
	dwmapi  = windows.NewLazySystemDLL("dwmapi.dll")
	uxtheme = windows.NewLazySystemDLL("uxtheme.dll")
	// Loading it registers the window class richEditClass.
	msftedit = windows.NewLazySystemDLL("msftedit.dll")

	procAdjustWindowRectEx            = user32.NewProc("AdjustWindowRectEx")
	procAdjustWindowRectExForDpi      = user32.NewProc("AdjustWindowRectExForDpi") // Windows 10 1607.
	procBeginPaint                    = user32.NewProc("BeginPaint")
	procCreateWindowEx                = user32.NewProc("CreateWindowExW")
	procDefWindowProc                 = user32.NewProc("DefWindowProcW")
	procDestroyWindow                 = user32.NewProc("DestroyWindow")
	procDispatchMessage               = user32.NewProc("DispatchMessageW")
	procDrawText                      = user32.NewProc("DrawTextW")
	procEndPaint                      = user32.NewProc("EndPaint")
	procFillRect                      = user32.NewProc("FillRect")
	procFlashWindowEx                 = user32.NewProc("FlashWindowEx")
	procGetClientRect                 = user32.NewProc("GetClientRect")
	procGetDC                         = user32.NewProc("GetDC")
	procGetDpiForWindow               = user32.NewProc("GetDpiForWindow") // Windows 10 1607.
	procGetFocus                      = user32.NewProc("GetFocus")
	procGetMessage                    = user32.NewProc("GetMessageW")
	procGetNextDlgTabItem             = user32.NewProc("GetNextDlgTabItem")
	procGetKeyState                   = user32.NewProc("GetKeyState")
	procGetProcessWindowStation       = user32.NewProc("GetProcessWindowStation")
	procGetSysColor                   = user32.NewProc("GetSysColor")
	procGetUserObjectInformation      = user32.NewProc("GetUserObjectInformationW")
	procGetWindowRect                 = user32.NewProc("GetWindowRect")
	procGetWindowText                 = user32.NewProc("GetWindowTextW")
	procGetWindowTextLength           = user32.NewProc("GetWindowTextLengthW")
	procInvalidateRect                = user32.NewProc("InvalidateRect")
	procIsChild                       = user32.NewProc("IsChild")
	procIsDialogMessage               = user32.NewProc("IsDialogMessageW")
	procIsIconic                      = user32.NewProc("IsIconic")
	procLoadCursor                    = user32.NewProc("LoadCursorW")
	procPostQuitMessage               = user32.NewProc("PostQuitMessage")
	procRegisterClassEx               = user32.NewProc("RegisterClassExW")
	procReleaseDC                     = user32.NewProc("ReleaseDC")
	procSendMessage                   = user32.NewProc("SendMessageW")
	procSetCursor                     = user32.NewProc("SetCursor")
	procSetFocus                      = user32.NewProc("SetFocus")
	procSetForegroundWindow           = user32.NewProc("SetForegroundWindow")
	procSetProcessDPIAware            = user32.NewProc("SetProcessDPIAware")
	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext") // Windows 10 1703.
	procSetTimer                      = user32.NewProc("SetTimer")
	procSetWindowPos                  = user32.NewProc("SetWindowPos")
	procSetWindowText                 = user32.NewProc("SetWindowTextW")
	procSystemParametersInfo          = user32.NewProc("SystemParametersInfoW")
	procTrackMouseEvent               = user32.NewProc("TrackMouseEvent")
	procTranslateMessage              = user32.NewProc("TranslateMessage")

	procBitBlt                 = gdi32.NewProc("BitBlt")
	procCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	procCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	procCreateFont             = gdi32.NewProc("CreateFontW")
	procDeleteDC               = gdi32.NewProc("DeleteDC")
	procDeleteObject           = gdi32.NewProc("DeleteObject")
	procGetDeviceCaps          = gdi32.NewProc("GetDeviceCaps")
	procGetStockObject         = gdi32.NewProc("GetStockObject")
	procGetTextExtentPoint32   = gdi32.NewProc("GetTextExtentPoint32W")
	procGetTextFace            = gdi32.NewProc("GetTextFaceW")
	procGetTextMetrics         = gdi32.NewProc("GetTextMetricsW")
	procSelectObject           = gdi32.NewProc("SelectObject")
	procSetBkColor             = gdi32.NewProc("SetBkColor")
	procSetBkMode              = gdi32.NewProc("SetBkMode")
	procSetDCBrushColor        = gdi32.NewProc("SetDCBrushColor")
	procSetTextColor           = gdi32.NewProc("SetTextColor")

	procDwmSetWindowAttribute = dwmapi.NewProc("DwmSetWindowAttribute")
	procSetWindowTheme        = uxtheme.NewProc("SetWindowTheme")

	procSetProcessDpiAwareness = shcore.NewProc("SetProcessDpiAwareness") // Windows 8.1.
)

const (
	wsOverlapped   = 0x00000000
	wsCaption      = 0x00c00000
	wsSysMenu      = 0x00080000
	wsMinimizeBox  = 0x00020000
	wsChild        = 0x40000000
	wsVisible      = 0x10000000
	wsTabStop      = 0x00010000
	wsClipChildren = 0x02000000
	wsVScroll      = 0x00200000
	wsExTopmost    = 0x00000008
	wsExAppWindow  = 0x00040000

	ssCenter       = 0x0001
	ssRight        = 0x0002
	ssNoPrefix     = 0x0080 // Without it "&" would vanish from the text.
	esMultiline    = 0x0004
	esPassword     = 0x0020
	esAutoVScroll  = 0x0040
	esAutoHScroll  = 0x0080
	esReadOnly     = 0x0800
	bsOwnerDraw    = 0x000b
	idcArrow       = 32512
	idcHand        = 32649
	logPixelsY     = 90
	defaultDPI     = 96 // 100% scaling.
	transparent    = 1
	defaultCharset = 1

	wmDestroy        = 0x0002
	wmSetFocus       = 0x0007
	wmActivate       = 0x0006
	wmPaint          = 0x000f
	wmClose          = 0x0010
	wmEraseBkgnd     = 0x0014
	wmSetCursor      = 0x0020
	wmDrawItem       = 0x002b
	wmSetFont        = 0x0030
	wmKeyDown        = 0x0100
	wmCommand        = 0x0111
	wmTimer          = 0x0113
	wmChangeUIState  = 0x0127
	wmCtlColorEdit   = 0x0133
	wmCtlColorStatic = 0x0138
	wmMouseMove      = 0x0200
	wmMouseLeave     = 0x02a3
	wmDpiChanged     = 0x02e0

	bnClicked         = 0
	enChange          = 0x0300
	emGetLineCount    = 0x00ba
	emSetLimitText    = 0x00c5
	emSetSel          = 0x00b1
	emSetPasswordChar = 0x00cc
	emEmptyUndo       = 0x00cd
	bnDoubleClicked   = 5 // Owner-drawn buttons send it instead of every second fast click.

	richEditClass   = "RICHEDIT50W"
	emExLimitText   = 0x0435
	emSetBkgndColor = 0x0443
	emSetCharFormat = 0x0444
	scfSelection    = 1
	scfAll          = 4
	cfmColor        = 0x40000000

	vkTab    = 0x09
	vkReturn = 0x0d
	vkShift  = 0x10
	vkEscape = 0x1b
	// IsDialogMessage treats this key like Enter.
	vkExecute = 0x2b

	swpNoSize          = 0x0001
	swpNoMove          = 0x0002
	swpNoZOrder        = 0x0004
	swpNoActivate      = 0x0010
	swpShowWindow      = 0x0040
	hwndTopmost        = ^uintptr(0) // (HWND)-1
	flashTray          = 0x00000002
	flashTimerNoFG     = 0x0000000c
	spiGetWorkArea     = 0x0030
	spiGetHighContrast = 0x0042
	uoiFlags           = 1
	wsfVisible         = 0x0001
	uisClearFocus      = 2 | 1<<16 // UIS_CLEAR, UISF_HIDEFOCUS: always draw the focus rectangle.
	dpiPerMonitorV2    = ^uintptr(3)

	odsSelected  = 0x0001
	odsFocus     = 0x0010
	tmeLeave     = 0x0002
	dcBrush      = 18
	srcCopy      = 0x00cc0020
	dtCenter     = 0x0001
	dtVCenter    = 0x0004
	dtSingleLine = 0x0020

	dwmDarkModeOld  = 19 // Before Windows 10 20H1.
	dwmDarkMode     = 20
	dwmCaptionColor = 35 // Windows 11.
)

type wndClassEx struct {
	size, style                        uint32
	wndProc                            uintptr
	classExtra, windowExtra            int32
	instance, icon, cursor, background uintptr
	menuName, className                *uint16
	smallIcon                          uintptr
}

type message struct {
	hwnd           uintptr
	message        uint32
	wParam, lParam uintptr
	time           uint32
	x, y           int32
	private        uint32
}

type flashInfo struct {
	size    uint32
	hwnd    uintptr
	flags   uint32
	count   uint32
	timeout uint32
}

// textMetrics is TEXTMETRICW; only the height matters here.
type textMetrics struct {
	height int32
	_      [60]byte
}

type paintStruct struct {
	dc    uintptr
	erase int32
	rect  windows.Rect
	_     [40]byte
}

type drawItem struct {
	controlType, controlID, itemID, action, state uint32
	hwnd, dc                                      uintptr
	rect                                          windows.Rect
	data                                          uintptr
}

type trackMouse struct {
	size, flags uint32
	hwnd        uintptr
	hoverTime   uint32
}

// charFormat is CHARFORMATW; only the color is ever set.
type charFormat struct {
	size, mask, effects uint32
	height, offset      int32
	color               uint32
	_                   [68]byte
}

type highContrast struct {
	size, flags uint32
	scheme      uintptr
}

func call(proc *windows.LazyProc, args ...uintptr) uintptr {
	result, _, _ := proc.Call(args...)
	return result
}

// utf16Text converts text for the Win32 API. It must not contain NUL, which would cut it off.
func utf16Text(text string) *uint16 {
	ptr, err := windows.UTF16PtrFromString(text)
	if err != nil {
		panic(err)
	}
	return ptr
}

func setText(hwnd uintptr, text string) {
	ptr := utf16Text(text)
	_, _, _ = procSetWindowText.Call(hwnd, uintptr(unsafe.Pointer(ptr)))
}

func newFont(points, dpi int, weight uintptr, face string) uintptr {
	name := utf16Text(face)
	height := -(points*dpi + 36) / 72
	font, _, _ := procCreateFont.Call(uintptr(height), 0, 0, 0, weight, 0, 0, 0, defaultCharset, 0, 0, 0, 0,
		uintptr(unsafe.Pointer(name)))
	return font
}

// fontHeight returns the line height of font, or that of an average font if it cannot be measured.
func fontHeight(font uintptr, dpi int) int {
	dc := call(procGetDC, 0)
	defer call(procReleaseDC, 0, dc)
	defer call(procSelectObject, dc, call(procSelectObject, dc, font))
	var metrics textMetrics
	_, _, _ = procGetTextMetrics.Call(dc, uintptr(unsafe.Pointer(&metrics)))
	if metrics.height <= 0 {
		return 16 * dpi / defaultDPI
	}
	return int(metrics.height)
}

func textWidth(font uintptr, text string) int {
	dc := call(procGetDC, 0)
	defer call(procReleaseDC, 0, dc)
	defer call(procSelectObject, dc, call(procSelectObject, dc, font))
	units := utf16.Encode([]rune(text))
	if len(units) == 0 {
		return 0
	}
	var size struct{ width, height int32 }
	_, _, _ = procGetTextExtentPoint32.Call(dc, uintptr(unsafe.Pointer(&units[0])), uintptr(len(units)), uintptr(unsafe.Pointer(&size)))
	return int(size.width)
}

// hasFont reports whether face is installed. Windows silently replaces a missing font.
func hasFont(face string) bool {
	font := newFont(10, defaultDPI, 400, face)
	defer call(procDeleteObject, font)
	dc := call(procGetDC, 0)
	defer call(procReleaseDC, 0, dc)
	defer call(procSelectObject, dc, call(procSelectObject, dc, font))
	var name [64]uint16
	_, _, _ = procGetTextFace.Call(dc, uintptr(len(name)), uintptr(unsafe.Pointer(&name[0])))
	return windows.UTF16ToString(name[:]) == face
}

// interactiveDesktop reports whether this process can show windows to a user. A service can create
// windows as well, but nobody would ever see them.
func interactiveDesktop() bool {
	var flags struct {
		inherit, reserved int32
		flags             uint32
	}
	station := call(procGetProcessWindowStation)
	ok, _, _ := procGetUserObjectInformation.Call(station, uoiFlags, uintptr(unsafe.Pointer(&flags)), unsafe.Sizeof(flags), 0)
	return ok != 0 && flags.flags&wsfVisible != 0
}

// enableDPIAwareness keeps Windows from scaling a blurry bitmap of the dialog.
func enableDPIAwareness() {
	if procSetProcessDpiAwarenessContext.Find() == nil && call(procSetProcessDpiAwarenessContext, dpiPerMonitorV2) != 0 {
		return
	}
	if procSetProcessDpiAwareness.Find() == nil {
		for _, awareness := range []uintptr{2, 1} { // Per monitor, then system.
			if call(procSetProcessDpiAwareness, awareness) == 0 {
				return
			}
		}
	}
	call(procSetProcessDPIAware)
}

func windowDPI(hwnd uintptr) int {
	if procGetDpiForWindow.Find() == nil {
		if dpi := call(procGetDpiForWindow, hwnd); dpi != 0 {
			return int(dpi)
		}
	}
	dc := call(procGetDC, 0)
	defer call(procReleaseDC, 0, dc)
	if dpi := int32(call(procGetDeviceCaps, dc, logPixelsY)); dpi > 0 {
		return int(dpi)
	}
	return defaultDPI
}
