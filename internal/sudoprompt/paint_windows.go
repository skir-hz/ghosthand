package sudoprompt

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// themeEnv forces "light" or "dark". It only changes the look of the dialog.
const themeEnv = "GHOSTHAND_PROMPT_THEME"

// palette holds the colors of the dialog as 0xRRGGBB.
type palette struct {
	dark, highContrast                       bool
	background, surface, input, border       uint32
	text, muted, accent, accentBack          uint32
	primaryText, primaryHover, primaryPushed uint32
	hover, pushed, amber, red                uint32
}

var (
	darkPalette = palette{
		dark:       true,
		background: 0x202124, surface: 0x292b30, input: 0x191a1e, border: 0x52555e,
		text: 0xf4f5f7, muted: 0xb7bac5, accent: 0x8ec5ff, accentBack: 0x233c56,
		primaryText: 0x101e2f, primaryHover: 0xafd6ff, primaryPushed: 0x65a7ed,
		hover: 0x39404b, pushed: 0x495468, amber: 0xffd080, red: 0xff9b9b,
	}
	lightPalette = palette{
		background: 0xf3f5f8, surface: 0xffffff, input: 0xffffff, border: 0xc3cad5,
		text: 0x172030, muted: 0x4d586b, accent: 0x005fb8, accentBack: 0xe3f0ff,
		primaryText: 0xffffff, primaryHover: 0x07529e, primaryPushed: 0x003b78,
		hover: 0xe9eef5, pushed: 0xd3dde9, amber: 0x895200, red: 0xb42337,
	}
)

// choosePalette follows the app theme of Windows unless override names a theme.
func choosePalette(override string) palette {
	switch override {
	case "light":
		return lightPalette
	case "dark":
		return darkPalette
	}
	contrast := highContrast{}
	contrast.size = uint32(unsafe.Sizeof(contrast))
	_, _, _ = procSystemParametersInfo.Call(spiGetHighContrast, uintptr(contrast.size), uintptr(unsafe.Pointer(&contrast)), 0)
	if contrast.flags&1 != 0 {
		return highContrastPalette()
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return darkPalette
	}
	defer key.Close()
	if light, _, err := key.GetIntegerValue("AppsUseLightTheme"); err == nil && light == 1 {
		return lightPalette
	}
	return darkPalette
}

// highContrastPalette only uses the colors that the user has picked for a high contrast theme.
func highContrastPalette() palette {
	color := func(index uintptr) uint32 { return colorRef(uint32(call(procGetSysColor, index))) }
	window, text, highlight, highlightText := color(5), color(8), color(13), color(14)
	return palette{
		highContrast: true,
		background:   window, surface: window, input: window, border: text,
		text: text, muted: text, accent: highlight, accentBack: window,
		primaryText: highlightText, primaryHover: highlight, primaryPushed: highlight,
		hover: window, pushed: window, amber: text, red: text,
	}
}

// colorRef converts between 0xRRGGBB and the 0x00BBGGRR of GDI, in both directions.
func colorRef(color uint32) uint32 { return color>>16&0xff | color&0xff00 | color&0xff<<16 }

// styleFrame makes the title bar match the dialog. Older versions of Windows ignore what they do not know.
func (d *dialog) styleFrame() {
	set := func(attribute uintptr, value uint32) bool {
		result, _, _ := procDwmSetWindowAttribute.Call(d.hwnd, attribute, uintptr(unsafe.Pointer(&value)), unsafe.Sizeof(value))
		return int32(result) == 0
	}
	if d.colors.highContrast || procDwmSetWindowAttribute.Find() != nil {
		return
	}
	if d.colors.dark && !set(dwmDarkMode, 1) {
		set(dwmDarkModeOld, 1)
	}
	set(dwmCaptionColor, colorRef(d.colors.background))
}

// controlColors returns the text and background color of a label or an edit control.
func (d *dialog) controlColors(hwnd uintptr) (text, back uint32) {
	c := &d.colors
	switch hwnd {
	case d.clock:
		return d.urgency(), c.surface
	case d.errLabel:
		return c.red, c.background
	case d.subtitle, d.hint:
		return c.muted, c.background
	case d.commandLabel:
		return c.muted, c.surface
	case d.password:
		return c.text, c.input
	case d.notice:
		if d.password == 0 {
			return c.muted, c.surface
		}
	}
	for i, row := range d.rows {
		switch {
		case hwnd == row.label:
			return c.muted, c.surface
		case hwnd == row.value && i == rowRunAs:
			return c.accent, c.accentBack
		case hwnd == row.value:
			return c.text, c.surface
		}
	}
	return c.text, c.background
}

// urgency is the color of the remaining time.
func (d *dialog) urgency() uint32 {
	switch {
	case d.seconds <= 10:
		return d.colors.red
	case d.seconds <= 30:
		return d.colors.amber
	}
	return d.colors.accent
}

// area is a rectangle in the pixels of the window.
type area struct{ x, y, w, h int }

func (a area) inset(by int) area { return area{a.x + by, a.y + by, a.w - 2*by, a.h - 2*by} }

func (a area) rect() windows.Rect {
	return windows.Rect{Left: int32(a.x), Top: int32(a.y), Right: int32(a.x + a.w), Bottom: int32(a.y + a.h)}
}

func fillRect(dc uintptr, a area, color uint32) {
	rect := a.rect()
	call(procSetDCBrushColor, dc, uintptr(colorRef(color)))
	_, _, _ = procFillRect.Call(dc, uintptr(unsafe.Pointer(&rect)), call(procGetStockObject, dcBrush))
}

func (d *dialog) onPaint() {
	var ps paintStruct
	dc, _, _ := procBeginPaint.Call(d.hwnd, uintptr(unsafe.Pointer(&ps)))
	if dc == 0 {
		return
	}
	if int(ps.rect.Bottom) <= d.px(progressHeight) {
		d.paintProgress(dc) // Many times per second, so leave everything else alone.
	} else {
		var client windows.Rect
		_, _, _ = procGetClientRect.Call(d.hwnd, uintptr(unsafe.Pointer(&client)))
		buffered(dc, area{0, 0, int(client.Right), int(client.Bottom)}, d.paint)
	}
	_, _, _ = procEndPaint.Call(d.hwnd, uintptr(unsafe.Pointer(&ps)))
}

// buffered lets draw work on a bitmap and copies the result, which avoids flicker.
func buffered(dc uintptr, a area, draw func(dc uintptr)) {
	memory := call(procCreateCompatibleDC, dc)
	defer call(procDeleteDC, memory)
	bitmap := call(procCreateCompatibleBitmap, dc, uintptr(a.w), uintptr(a.h))
	defer call(procDeleteObject, bitmap)
	defer call(procSelectObject, memory, call(procSelectObject, memory, bitmap))
	draw(memory)
	call(procBitBlt, dc, uintptr(a.x), uintptr(a.y), uintptr(a.w), uintptr(a.h), memory, 0, 0, srcCopy)
}

func (d *dialog) progressWidth() int {
	return int(int64(d.width) * int64(d.remaining) / int64(d.total))
}

func (d *dialog) paintProgress(dc uintptr) {
	filled, height := d.progressWidth(), d.px(progressHeight)
	fillRect(dc, area{0, 0, filled, height}, d.urgency())
	fillRect(dc, area{filled, 0, d.width - filled, height}, d.colors.border)
}

// paint draws everything that is not a control of its own.
func (d *dialog) paint(dc uintptr) {
	c, px, shapes := &d.colors, d.px, &d.shapes
	var client windows.Rect
	_, _, _ = procGetClientRect.Call(d.hwnd, uintptr(unsafe.Pointer(&client)))
	fillRect(dc, area{0, 0, int(client.Right), int(client.Bottom)}, c.background)
	d.paintProgress(dc)

	g := newCanvas(dc)
	defer g.close()
	radius, line := px(cardRadius), px(1)
	g.shield(shapes.shield, c)
	g.frame(shapes.clock, shapes.clock.h/2, line, c.border, c.surface)

	g.frame(shapes.details, radius, line, c.border, c.surface)
	fillRect(dc, shapes.divider, c.border)
	g.fill(shapes.badge, px(4), px(4), c.accentBack)

	border := c.border
	if d.focused == d.command {
		border = c.accent
	}
	g.frame(shapes.command, radius, line, border, c.surface)
	body := shapes.command.inset(line)
	body.y, body.h = body.y+shapes.commandBar, body.h-shapes.commandBar
	g.fill(body, 0, radius-line, c.input)
	fillRect(dc, area{body.x, body.y, body.w, line}, c.border)
	g.frame(shapes.segments, px(buttonRadius), line, c.border, c.background)

	if d.password == 0 {
		g.frame(shapes.secret, radius, line, c.border, c.surface)
		return
	}
	border = c.border
	switch {
	case d.invalid:
		border = c.red
	case d.focused == d.password:
		border = c.accent
	}
	g.frame(shapes.secret, px(buttonRadius), line, border, c.input)
}

// drawButton draws one of the buttons in its current state.
func (d *dialog) drawButton(item *drawItem) {
	c, px := &d.colors, d.px
	pushed, focused, hovered := item.state&odsSelected != 0, item.state&odsFocus != 0, item.hwnd == d.hovered
	// Colors of a button that only shows its shape under the pointer.
	around, border, fill, text := c.background, c.background, c.background, c.muted
	radius := px(buttonRadius)
	switch item.hwnd {
	case d.approve:
		border, fill, text = c.accent, c.accent, c.primaryText
	case d.cancel:
		border, fill, text = c.border, c.surface, c.text
	case d.reveal:
		around, border, fill = c.input, c.input, c.input
		radius = px(4)
	case d.parsed, d.raw:
		radius = px(4)
		if d.showRaw == (item.hwnd == d.raw) {
			border, fill, text = c.accentBack, c.accentBack, c.accent
			hovered, pushed = false, false
		}
	}
	if pushed || hovered {
		idle := fill
		switch {
		case item.hwnd == d.approve && pushed:
			fill = c.primaryPushed
		case item.hwnd == d.approve:
			fill = c.primaryHover
		case pushed:
			fill = c.pushed
		default:
			fill = c.hover
		}
		if border == idle {
			border = fill
		}
	}
	all := area{0, 0, int(item.rect.Right - item.rect.Left), int(item.rect.Bottom - item.rect.Top)}
	buffered(item.dc, all, func(dc uintptr) {
		fillRect(dc, all, around)
		g := newCanvas(dc)
		switch {
		case focused && item.hwnd == d.approve: // The accent color would not stand out here.
			g.fill(all, radius, radius, fill)
			g.frame(all.inset(px(2)), radius-px(2), px(1), c.primaryText, fill)
		case focused:
			g.frame(all, radius, max(px(1), px(3)/2), c.accent, fill)
		default:
			g.frame(all, radius, px(1), border, fill)
		}
		g.close()
		defer call(procSelectObject, dc, call(procSelectObject, dc, d.fonts.bold))
		call(procSetBkMode, dc, transparent)
		call(procSetTextColor, dc, uintptr(colorRef(text)))
		caption, rect := utf16Text(windowText(item.hwnd)), all.rect()
		_, _, _ = procDrawText.Call(dc, uintptr(unsafe.Pointer(caption)), ^uintptr(0), uintptr(unsafe.Pointer(&rect)), dtCenter|dtVCenter|dtSingleLine)
	})
}

// GDI cannot smooth edges, so the shapes come from GDI+. syscall cannot pass floating point arguments
// reliably, so only functions that take nothing but integers are used.
var (
	gdiplus = windows.NewLazySystemDLL("gdiplus.dll")

	procGdiplusStartup       = gdiplus.NewProc("GdiplusStartup")
	procGdipCreateFromHDC    = gdiplus.NewProc("GdipCreateFromHDC")
	procGdipDeleteGraphics   = gdiplus.NewProc("GdipDeleteGraphics")
	procGdipSetSmoothingMode = gdiplus.NewProc("GdipSetSmoothingMode")
	procGdipSetPixelOffset   = gdiplus.NewProc("GdipSetPixelOffsetMode")
	procGdipSetTransform     = gdiplus.NewProc("GdipSetWorldTransform")
	procGdipCreateMatrix     = gdiplus.NewProc("GdipCreateMatrix3I")
	procGdipDeleteMatrix     = gdiplus.NewProc("GdipDeleteMatrix")
	procGdipCreateSolidFill  = gdiplus.NewProc("GdipCreateSolidFill")
	procGdipDeleteBrush      = gdiplus.NewProc("GdipDeleteBrush")
	procGdipCreatePath       = gdiplus.NewProc("GdipCreatePath")
	procGdipDeletePath       = gdiplus.NewProc("GdipDeletePath")
	procGdipAddPathBezier    = gdiplus.NewProc("GdipAddPathBezierI")
	procGdipFillPath         = gdiplus.NewProc("GdipFillPath")

	startGDIPlus = sync.OnceValue(func() bool {
		if procGdiplusStartup.Find() != nil {
			return false
		}
		input := struct {
			version                  uint32
			debugCallback            uintptr
			noBackground, noExternal int32
		}{version: 1}
		var token uintptr // GDI+ stays loaded until the process ends.
		status, _, _ := procGdiplusStartup.Call(uintptr(unsafe.Pointer(&token)), uintptr(unsafe.Pointer(&input)), 0)
		return status == 0
	})
)

// canvas draws smooth shapes. Its paths are measured in units of 1/subpixels pixel.
type canvas uintptr

const subpixels = 16

func newCanvas(dc uintptr) canvas {
	var graphics, matrix uintptr
	_, _, _ = procGdipCreateFromHDC.Call(dc, uintptr(unsafe.Pointer(&graphics)))
	call(procGdipSetSmoothingMode, graphics, 4) // Antialiased.
	call(procGdipSetPixelOffset, graphics, 4)   // Whole pixels start at their edge, so straight lines stay sharp.
	from, to := [4]int32{0, 0, subpixels, subpixels}, [6]int32{0, 0, 1, 0, 0, 1}
	_, _, _ = procGdipCreateMatrix.Call(uintptr(unsafe.Pointer(&from)), uintptr(unsafe.Pointer(&to)), uintptr(unsafe.Pointer(&matrix)))
	call(procGdipSetTransform, graphics, matrix)
	call(procGdipDeleteMatrix, matrix)
	return canvas(graphics)
}

func (g canvas) close() { call(procGdipDeleteGraphics, uintptr(g)) }

// curve is a Bézier curve: start, two control points, and end, each as x and y. Lines join separate curves.
type curve [8]int

func (g canvas) fillCurves(color uint32, curves ...curve) {
	var path, brush uintptr
	_, _, _ = procGdipCreatePath.Call(0, uintptr(unsafe.Pointer(&path)))
	_, _, _ = procGdipCreateSolidFill.Call(uintptr(0xff000000|color), uintptr(unsafe.Pointer(&brush)))
	for _, c := range curves {
		call(procGdipAddPathBezier, path, uintptr(c[0]), uintptr(c[1]), uintptr(c[2]), uintptr(c[3]),
			uintptr(c[4]), uintptr(c[5]), uintptr(c[6]), uintptr(c[7]))
	}
	call(procGdipFillPath, uintptr(g), brush, path)
	call(procGdipDeleteBrush, brush)
	call(procGdipDeletePath, path)
}

// roundRect returns the outline of a rectangle, whose upper and lower corners have their own radius.
func roundRect(x, y, w, h, top, bottom int) []curve {
	// Distance of the control points from the corner that makes the curve a quarter of a circle.
	t, b := top*448/1000, bottom*448/1000
	r, l := x+w, y+h
	return []curve{
		{x, y + top, x, y + t, x + t, y, x + top, y},
		{r - top, y, r - t, y, r, y + t, r, y + top},
		{r, l - bottom, r, l - b, r - b, l, r - bottom, l},
		{x + bottom, l, x + b, l, x, l - b, x, l - bottom},
	}
}

func (g canvas) fill(a area, top, bottom int, color uint32) {
	const s = subpixels
	g.fillCurves(color, roundRect(a.x*s, a.y*s, a.w*s, a.h*s, top*s, bottom*s)...)
}

// frame draws a rounded rectangle with a border of the given width.
func (g canvas) frame(a area, radius, width int, border, fill uint32) {
	g.fill(a, radius, radius, border)
	g.fill(a.inset(width), radius-width, radius-width, fill)
}

// shield draws the icon of the dialog. a must have the proportions shieldWidth to shieldHeight.
func (g canvas) shield(a area, c *palette) {
	const s = subpixels
	// place scales a length of the drawing, given in tenths, to the size of a.
	place := func(v int) int { return v * a.w * s / (shieldWidth * 10) }
	x, y := a.x*s, a.y*s
	// The outline is drawn twice: the inner one leaves a border of about 1.5 units.
	outline := func(color uint32, left, top, right, bottom int) {
		left, top, right, bottom = x+place(left), y+place(top), x+place(right), y+place(bottom)
		middle, w, h := (left+right)/2, right-left, bottom-top
		shoulder, side := top+h*15/100, top+h*50/100
		g.fillCurves(color,
			curve{middle, top, middle + w*15/100, top + h*9/100, middle + w*32/100, shoulder, right, shoulder},
			curve{right, side, right, top + h*76/100, middle + w*25/100, top + h*92/100, middle, bottom},
			curve{middle, bottom, middle - w*25/100, top + h*92/100, left, top + h*76/100, left, side},
			curve{left, shoulder, middle - w*32/100, shoulder, middle - w*15/100, top + h*9/100, middle, top},
		)
	}
	outline(c.accent, 30, 15, 390, 425)
	outline(c.accentBack, 45, 33, 375, 407)
	part := func(color uint32, left, top, w, h, upper, lower int) {
		g.fillCurves(color, roundRect(x+place(left), y+place(top), place(w), place(h), place(upper), place(lower))...)
	}
	part(c.accent, 155, 125, 110, 120, 55, 0) // Shackle of the padlock.
	part(c.accentBack, 175, 145, 70, 100, 35, 0)
	part(c.accent, 130, 195, 160, 115, 20, 20)
	part(c.accentBack, 200, 230, 20, 45, 10, 10)
}
