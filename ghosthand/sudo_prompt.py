"""One Windows desktop approval. stdin and stdout are private child pipes."""

from __future__ import annotations

import ctypes
import json
import math
import os
import shlex
import sys
from collections.abc import Callable
from dataclasses import dataclass
from time import monotonic
from typing import Literal, Protocol, cast, final

TIMEOUT_SECONDS = 120
TOPMOST_REFRESH_SECONDS = 3.0
# Python uses exit code 1 for uncaught exceptions.
CANCELLED_EXIT_CODE = 4
THEME_ENV = "GHOSTHAND_PROMPT_THEME"
PASSWORD_ERROR = "Enter 1–127 UTF-8 bytes without NUL or line breaks."
HWND_TOPMOST = -1
SWP_TOPMOST_FLAGS = 0x0002 | 0x0001 | 0x0010  # SWP_NOMOVE | SWP_NOSIZE | SWP_NOACTIVATE
FLASHW_ATTENTION_FLAGS = 0x00000002 | 0x0000000C  # FLASHW_TRAY | FLASHW_TIMERNOFG


@final
class FlashWindowInfo(ctypes.Structure):
    _fields_ = [
        ("cbSize", ctypes.c_uint),
        ("hwnd", ctypes.c_void_p),
        ("dwFlags", ctypes.c_uint32),
        ("uCount", ctypes.c_uint),
        ("dwTimeout", ctypes.c_uint32),
    ]


class _WindowUser32(Protocol):
    def GetForegroundWindow(self) -> int | None: ...
    def IsIconic(self, hwnd: int) -> int: ...
    def SetWindowPos(
        self,
        hwnd: int,
        insert_after: int,
        x: int,
        y: int,
        cx: int,
        cy: int,
        flags: int,
    ) -> int: ...
    def FlashWindowEx(self, info: object) -> int: ...


def _win32_user32() -> _WindowUser32:
    user32 = ctypes.WinDLL("user32")
    user32.GetForegroundWindow.argtypes = []
    user32.GetForegroundWindow.restype = ctypes.c_void_p
    user32.IsIconic.argtypes = [ctypes.c_void_p]
    user32.IsIconic.restype = ctypes.c_int
    user32.SetWindowPos.argtypes = [
        ctypes.c_void_p,
        ctypes.c_void_p,
        ctypes.c_int,
        ctypes.c_int,
        ctypes.c_int,
        ctypes.c_int,
        ctypes.c_uint,
    ]
    user32.SetWindowPos.restype = ctypes.c_int
    user32.FlashWindowEx.argtypes = [ctypes.POINTER(FlashWindowInfo)]
    user32.FlashWindowEx.restype = ctypes.c_int
    return cast(_WindowUser32, cast(object, user32))


def ensure_window_visible(
    hwnd: int,
    user32: _WindowUser32,
    *,
    force: bool = False,
    flashed: bool = False,
) -> bool:
    """Keep the approval dialog pinned above other windows without stealing focus.

    Returns the updated taskbar-flash flag so ``FlashWindowEx`` is triggered once per
    unfocused period instead of resetting the flash animation on every refresh tick.
    """
    if not hwnd:
        return flashed
    iconic = bool(user32.IsIconic(hwnd))
    is_foreground = user32.GetForegroundWindow() == hwnd
    if not iconic and (force or not is_foreground):
        _ = user32.SetWindowPos(
            hwnd,
            HWND_TOPMOST,
            0,
            0,
            0,
            0,
            SWP_TOPMOST_FLAGS,
        )
    if is_foreground:
        return False
    if not flashed:
        info = FlashWindowInfo(
            cbSize=ctypes.sizeof(FlashWindowInfo),
            hwnd=hwnd,
            dwFlags=FLASHW_ATTENTION_FLAGS,
            uCount=0,
            dwTimeout=0,
        )
        _ = user32.FlashWindowEx(ctypes.byref(info))
    return True

PALETTES = {
    "dark": {
        "background": "#202124",
        "surface": "#292b30",
        "input": "#191a1e",
        "border": "#52555e",
        "text": "#f4f5f7",
        "muted": "#b7bac5",
        "accent": "#8ec5ff",
        "accent_bg": "#233c56",
        "primary_text": "#101e2f",
        "primary_hover": "#afd6ff",
        "primary_pressed": "#65a7ed",
        "hover": "#39404b",
        "pressed": "#495468",
        "amber": "#ffd080",
        "red": "#ff9b9b",
    },
    "light": {
        "background": "#f3f5f8",
        "surface": "#ffffff",
        "input": "#ffffff",
        "border": "#a7afbd",
        "text": "#172030",
        "muted": "#4d586b",
        "accent": "#005fb8",
        "accent_bg": "#e3f0ff",
        "primary_text": "#ffffff",
        "primary_hover": "#07529e",
        "primary_pressed": "#003b78",
        "hover": "#dfe6ef",
        "pressed": "#c9d5e3",
        "amber": "#895200",
        "red": "#b42337",
    },
}


@dataclass(frozen=True)
class Review:
    target: str
    run_as: str
    cwd: str
    timeout: str
    argv: tuple[str, ...]
    raw: str
    require_password: bool = True


def parse_payload(payload: bytes) -> Review:
    raw = payload.decode("ascii", errors="backslashreplace")
    try:
        decoded: object = json.loads(raw)
    except json.JSONDecodeError:
        decoded = None
    data: dict[object, object] = decoded if isinstance(decoded, dict) else {}

    def field(key: str) -> str:
        value = data.get(key)
        return value if isinstance(value, str) and value else "—"

    user = data.get("user")
    wsl_distro = data.get("wsl_distro")
    if isinstance(wsl_distro, str) and wsl_distro:
        target = (
            f"wsl:{user}@{wsl_distro}"
            if isinstance(user, str) and user
            else f"wsl:{wsl_distro}"
        )
    else:
        host = field("host")
        if ":" in host and not host.startswith("["):
            host = f"[{host}]"
        port = data.get("port")
        target = f"{user}@{host}" if isinstance(user, str) and user else host
        # Use exact type check because isinstance(True, int) is True in Python.
        if type(port) is int and 1 <= port <= 65535:
            target = f"{target}:{port}"
    timeout = data.get("timeout_seconds")
    argv = data.get("argv")
    require_password = data.get("require_password") is not False
    return Review(
        target=target,
        run_as=field("run_as"),
        cwd=field("cwd"),
        timeout=f"{timeout}s" if type(timeout) is int and timeout > 0 else "—",
        argv=tuple(argv)
        if isinstance(argv, list) and all(isinstance(arg, str) for arg in argv)
        else (),
        raw=json.dumps(decoded, ensure_ascii=True, indent=2)
        if isinstance(decoded, dict)
        else "\n".join(visible_line(line) for line in raw.split("\n")),
        require_password=require_password,
    )


def visible_line(value: str) -> str:
    # Show embedded control characters explicitly so they cannot change the layout.
    return "".join(char if char.isprintable() else ascii(char)[1:-1] for char in value)


def format_command(argv: tuple[str, ...]) -> tuple[str, str]:
    if not argv:
        return "", ""
    head, *args = argv
    return shlex.quote(head), "".join(f" {shlex.quote(arg)}" for arg in args)


def valid_password(value: bytes) -> bool:
    # 127-byte cap stays under sudo's line buffer; NUL/CR/LF would truncate or inject extra stdin lines.
    if not 1 <= len(value) <= 127 or any(c in value for c in (0, 10, 13)):
        return False
    try:
        value.decode("utf-8")
    except UnicodeDecodeError:
        return False
    return True


def resolve_theme(
    override: str | None, apps_use_light_theme: object = None
) -> Literal["light", "dark"]:
    if override == "light" or (override != "dark" and apps_use_light_theme == 1):
        return "light"
    return "dark"


def windows_theme() -> Literal["light", "dark"]:
    import winreg

    override = os.environ.get(THEME_ENV)
    if override in ("light", "dark"):
        return resolve_theme(override)
    try:
        with winreg.OpenKey(
            winreg.HKEY_CURRENT_USER,
            r"Software\Microsoft\Windows\CurrentVersion\Themes\Personalize",
        ) as key:
            value, kind = winreg.QueryValueEx(key, "AppsUseLightTheme")
    except OSError:
        return resolve_theme(override)
    return resolve_theme(override, value if kind == winreg.REG_DWORD else None)


def show_prompt(review: Review, theme: Literal["light", "dark"]) -> int:
    import tkinter as tk
    from tkinter import font, ttk

    # Withdraw before laying out widgets so the centered window appears without an initial corner flash.
    root = tk.Tk(useTk=False)
    root.loadtk()
    root.withdraw()
    root.title("Ghosthand — sudo approval")
    root.resizable(False, False)

    scale = root.winfo_fpixels("1i") / 96

    def px(value: int) -> int:
        return max(1, round(value * scale))

    colors = PALETTES[theme]
    background, surface = colors["background"], colors["surface"]
    text, muted, border, accent = (
        colors["text"],
        colors["muted"],
        colors["border"],
        colors["accent"],
    )
    mono = "Cascadia Code" if "Cascadia Code" in font.families(root) else "Consolas"
    body_font = ("Segoe UI", 10)
    small_font = ("Segoe UI", 9)
    label_font = ("Segoe UI", 9, "bold")
    root.configure(bg=background)

    def label(
        parent: tk.Misc,
        value: str,
        bg: str,
        fg: str = text,
        face: tuple[str, int] | tuple[str, int, str] = body_font,
        wrap: int = 0,
    ) -> tk.Label:
        return tk.Label(
            parent,
            text=value,
            bg=bg,
            fg=fg,
            font=face,
            justify="left",
            anchor="w",
            padx=0,
            pady=0,
            wraplength=wrap,
        )

    def button(
        parent: tk.Misc,
        value: str,
        action: Callable[[], object],
        bg: str = surface,
        fg: str = text,
        outline: str = border,
        *,
        hover_outline: str | None = None,
    ) -> tk.Button:
        primary = bg == accent
        hover_bg = colors["primary_hover"] if primary else colors["hover"]
        pressed_bg = colors["primary_pressed"] if primary else colors["pressed"]
        control = tk.Button(
            parent,
            text=value,
            command=action,
            bg=bg,
            fg=fg,
            font=label_font,
            activebackground=pressed_bg,
            activeforeground=fg if primary else text,
            cursor="hand2",
            relief="flat",
            borderwidth=0,
            padx=px(11),
            pady=px(4),
            takefocus=True,
            highlightthickness=px(1),
            highlightbackground=outline,
            highlightcolor=fg if primary else accent,
        )
        pressed = False

        def update_pointer(
            event: Literal["enter", "leave", "press", "release"],
        ) -> None:
            nonlocal pressed
            if event in ("press", "release"):
                pressed = event == "press"
            # Leave the selected segment's resting colors under render_command's control.
            active = event in ("enter", "press") and (
                pressed or control.cget("background") != colors["accent_bg"]
            )
            _ = control.configure(
                state="active" if active else "normal",
                activebackground=hover_bg if active and not pressed else pressed_bg,
                highlightbackground=(hover_outline or outline) if active else outline,
            )

        _ = control.bind("<Enter>", lambda _: update_pointer("enter"), add="+")
        _ = control.bind("<Leave>", lambda _: update_pointer("leave"), add="+")
        _ = control.bind("<ButtonPress-1>", lambda _: update_pointer("press"), add="+")
        _ = control.bind(
            "<ButtonRelease-1>", lambda _: update_pointer("release"), add="+"
        )
        return control

    progress = tk.Canvas(root, height=px(3), bg=border, highlightthickness=0)
    progress.pack(fill="x")
    progress_fill = progress.create_rectangle(0, 0, 0, px(3), fill=accent, width=0)
    content = tk.Frame(root, bg=background, padx=px(24), pady=px(19))
    content.pack(fill="both", expand=True)

    header = tk.Frame(content, bg=background)
    header.pack(fill="x", pady=(0, px(18)))
    shield = tk.Canvas(
        header, width=px(42), height=px(44), bg=background, highlightthickness=0
    )
    shield.pack(side="left", anchor="n", padx=(0, px(11)))
    shield.create_polygon(
        *map(px, (21, 2, 38, 8, 37, 23, 32, 33, 21, 41, 10, 33, 5, 23, 4, 8)),
        fill=colors["accent_bg"],
        outline=accent,
        width=px(1),
    )
    shield.create_arc(
        *map(px, (16, 12, 26, 23)),
        style="arc",
        start=0,
        extent=180,
        outline=accent,
        width=px(2),
    )
    shield.create_rectangle(*map(px, (14, 18, 28, 28)), fill=accent, width=0)
    shield.create_rectangle(
        *map(px, (20, 21, 22, 25)), fill=colors["accent_bg"], width=0
    )

    pill = tk.Canvas(
        header, width=px(66), height=px(28), bg=background, highlightthickness=0
    )
    pill.pack(side="right", anchor="n", padx=(px(9), 0))
    pill.create_polygon(
        *map(
            px,
            (1, 14, 1, 1, 20, 1, 46, 1, 65, 1, 65, 14, 65, 27, 46, 27, 20, 27, 1, 27),
        ),
        smooth=True,
        fill=surface,
    )
    countdown = pill.create_text(px(33), px(14), font=(mono, 11, "bold"), fill=accent)
    heading = tk.Frame(header, bg=background)
    heading.pack(side="left", fill="x", expand=True)
    label(
        heading, "Authorize Root Execution", background, text, ("Segoe UI", 17, "bold")
    ).pack(fill="x")
    label(
        heading,
        "Review target host and command before granting one-time sudo access.",
        background,
        muted,
        small_font,
        wrap=px(345),
    ).pack(fill="x", pady=(px(3), 0))

    context = tk.Frame(
        content, bg=surface, highlightthickness=px(1), highlightbackground=border
    )
    context.pack(fill="x", pady=(0, px(12)))
    row = tk.Frame(context, bg=surface, padx=px(12), pady=px(9))
    row.pack(fill="x")
    row.columnconfigure(0, weight=1)
    for column, (caption, value) in enumerate(
        (
            ("TARGET HOST", review.target),
            ("RUN AS", review.run_as),
            ("EXEC TIMEOUT", review.timeout),
        )
    ):
        cell = tk.Frame(row, bg=surface)
        cell.grid(
            row=0, column=column, sticky="nw", padx=(0, px(12)) if column < 2 else 0
        )
        label(cell, caption, surface, muted, label_font).pack(anchor="w")
        badge = column == 1
        value_label = label(
            cell,
            visible_line(value),
            colors["accent_bg"] if badge else surface,
            accent if badge else text,
            (mono, 10),
            wrap=px((265, 100, 100)[column]),
        )
        if badge:
            value_label.configure(padx=px(7), pady=px(1))
        value_label.pack(anchor="w", pady=(px(4), 0))
    tk.Frame(context, bg=border, height=px(1)).pack(fill="x")
    cwd = tk.Frame(context, bg=surface, padx=px(12), pady=px(8))
    cwd.pack(fill="x")
    label(cwd, "WORKING DIRECTORY (CWD)", surface, muted, label_font).pack(anchor="w")
    path = tk.StringVar(root, value=visible_line(review.cwd))
    tk.Entry(
        cwd,
        textvariable=path,
        state="readonly",
        readonlybackground=surface,
        fg=text,
        font=(mono, 10),
        width=1,
        borderwidth=0,
        highlightthickness=px(1),
        highlightbackground=surface,
        highlightcolor=accent,
        exportselection=False,
    ).pack(fill="x", pady=(px(3), 0))

    command_card = tk.Frame(
        content, bg=surface, highlightthickness=px(1), highlightbackground=border
    )
    command_card.pack(fill="x", pady=(0, px(14)))
    command_bar = tk.Frame(command_card, bg=surface, padx=px(12), pady=px(6))
    command_bar.pack(fill="x")
    label(command_bar, "COMMAND PAYLOAD", surface, muted, label_font).pack(side="left")
    segments = tk.Frame(command_bar, bg=border)
    segments.pack(side="right")

    command_body = tk.Frame(command_card, bg=colors["input"])
    command_body.pack(fill="x")
    details = tk.Text(
        command_body,
        width=1,
        height=6,
        wrap="char",
        font=(mono, 10),
        bg=colors["input"],
        fg=text,
        relief="flat",
        borderwidth=0,
        highlightthickness=px(1),
        highlightbackground=colors["input"],
        highlightcolor=accent,
        padx=px(11),
        pady=px(7),
        exportselection=False,
        takefocus=True,
    )
    details.pack(fill="x")
    details.tag_configure("executable", foreground=accent)
    style = ttk.Style(root)
    style.theme_use("clam")
    style.layout(
        "Prompt.Vertical.TScrollbar",
        [
            (
                "Vertical.Scrollbar.trough",
                {
                    "sticky": "ns",
                    "children": [
                        ("Vertical.Scrollbar.thumb", {"sticky": "nswe"}),
                    ],
                },
            )
        ],
    )
    style.configure(
        "Prompt.Vertical.TScrollbar",
        arrowsize=px(7),
        borderwidth=0,
        background=border,
        troughcolor=colors["input"],
        lightcolor=border,
        darkcolor=border,
    )
    scrollbar = ttk.Scrollbar(
        command_body,
        orient="vertical",
        command=details.yview,
        style="Prompt.Vertical.TScrollbar",
        takefocus=False,
    )

    def scroll_position(first: str | float, last: str | float) -> None:
        start, end = float(first), float(last)
        scrollbar.set(start, end)
        if start == 0 and end == 1:
            scrollbar.place_forget()
        else:
            # Use the text's right padding so visibility never changes line wrapping.
            scrollbar.place(relx=1, x=-px(1), anchor="ne", relheight=1)

    details.configure(yscrollcommand=scroll_position)

    def move_focus(widget: tk.Misc | None) -> str:
        if widget is not None:
            widget.focus_set()
        return "break"

    details.bind("<Tab>", lambda _: move_focus(details.tk_focusNext()))
    details.bind("<Shift-Tab>", lambda _: move_focus(details.tk_focusPrev()))

    def render_command(raw: bool) -> None:
        details.configure(state="normal")
        details.delete("1.0", "end")
        if raw or not review.argv:
            details.insert("1.0", review.raw or "—")
        else:
            head, args = format_command(review.argv)
            details.insert("end", visible_line(head), "executable")
            details.insert("end", visible_line(args))
        details.configure(state="disabled")
        details.yview_moveto(0)
        for selected, segment in ((not raw, parsed_button), (raw, raw_button)):
            segment.configure(
                state="normal",
                bg=colors["accent_bg"] if selected else surface,
                fg=accent if selected else muted,
            )

    parsed_button = button(segments, "Parsed", lambda: render_command(False))
    parsed_button.pack(side="left")
    raw_button = button(segments, "Raw JSON", lambda: render_command(True))
    raw_button.pack(side="left")
    render_command(False)

    password: tk.Entry | None = None
    notice: tk.Label | None = None
    update_password_border: Callable[[], None] | None = None

    if review.require_password:
        password_header = tk.Frame(content, bg=background)
        password_header.pack(fill="x")
        label(password_header, "Sudo Password", background, text, label_font).pack(
            side="left"
        )
        notice = label(password_header, "", background, colors["red"], small_font)
        notice.pack(side="right")
        password_box = tk.Frame(content, bg=colors["input"], highlightthickness=px(1))
        password_box.pack(fill="x", pady=(px(5), 0))
        secret = tk.StringVar(root)
        password = tk.Entry(
            password_box,
            textvariable=secret,
            show="*",
            exportselection=False,
            fg=text,
            bg=colors["input"],
            insertbackground=text,
            font=body_font,
            relief="flat",
            borderwidth=0,
            highlightthickness=0,
        )
        password.pack(side="left", fill="x", expand=True, padx=px(10), pady=px(8))

        def toggle_password() -> None:
            assert password is not None
            hidden = bool(password.cget("show"))
            password.configure(show="" if hidden else "*")
            reveal.configure(text="Hide" if hidden else "Show")

        reveal = button(
            password_box,
            "Show",
            toggle_password,
            colors["input"],
            muted,
            colors["input"],
        )
        reveal.configure(width=5, padx=0)
        reveal.pack(side="right", padx=px(4))

        def _update_border() -> None:
            assert notice is not None and password is not None
            color = (
                colors["red"]
                if notice.cget("text")
                else accent
                if root.focus_get() == password
                else border
            )
            password_box.configure(highlightbackground=color, highlightcolor=color)

        update_password_border = _update_border

        def clear_error(*_: str) -> None:
            assert notice is not None
            notice.configure(text="")
            _update_border()

        secret.trace_add("write", clear_error)
        password.bind("<FocusIn>", lambda _: _update_border())
        password.bind("<FocusOut>", lambda _: _update_border())
        _update_border()
    else:
        root_notice = tk.Frame(
            content, bg=surface, highlightthickness=px(1), highlightbackground=border
        )
        root_notice.pack(fill="x")
        label(
            root_notice,
            "Target WSL user is already root; no sudo password is required.",
            surface,
            muted,
            small_font,
            wrap=px(490),
        ).pack(fill="x", padx=px(12), pady=px(9))

    result = CANCELLED_EXIT_CODE
    deadline = 0.0
    next_topmost_at = 0.0
    flashed = False
    hwnd = 0
    user32: _WindowUser32 | None = None
    timer_id: str | None = None

    def close() -> None:
        if timer_id is not None:
            root.after_cancel(timer_id)
        root.destroy()

    def expire() -> None:
        nonlocal result
        result = 3
        close()

    def approve() -> str:
        nonlocal result
        if monotonic() >= deadline:
            expire()
        elif not review.require_password:
            result = 0
            close()
        else:
            assert password is not None and notice is not None
            assert update_password_border is not None
            # Encode with surrogatepass so lone surrogates reach valid_password() cleanly instead of crashing Tk.
            value = password.get().encode("utf-8", errors="surrogatepass")
            if valid_password(value):
                sys.stdout.buffer.write(value)
                sys.stdout.buffer.flush()
                password.delete(0, "end")
                result = 0
                close()
            else:
                notice.configure(text=PASSWORD_ERROR)
                password.focus_set()
                update_password_border()
        return "break"

    footer = tk.Frame(content, bg=background)
    footer.pack(fill="x", pady=(px(16), 0))
    hint = (
        "Enter Approve · Esc Cancel"
        if review.require_password
        else "Click Approve or Esc Cancel"
    )
    label(footer, hint, background, muted, small_font).pack(side="left")
    cancel_button = button(footer, "Cancel", close, hover_outline=muted)
    button(
        footer, "Approve & Run Once", approve, accent, colors["primary_text"], accent
    ).pack(side="right")
    cancel_button.pack(side="right", padx=px(8))

    def tick() -> None:
        nonlocal timer_id, next_topmost_at, flashed
        now = monotonic()
        remaining = deadline - now
        if remaining <= 0:
            expire()
            return
        if user32 is not None and now >= next_topmost_at:
            flashed = ensure_window_visible(hwnd, user32, flashed=flashed)
            next_topmost_at = now + TOPMOST_REFRESH_SECONDS
        seconds = math.ceil(remaining)
        color = (
            colors["red"]
            if seconds <= 10
            else colors["amber"]
            if seconds <= 30
            else accent
        )
        pill.itemconfigure(
            countdown, text=f"{seconds // 60:02}:{seconds % 60:02}", fill=color
        )
        progress.itemconfigure(progress_fill, fill=color)
        progress.coords(
            progress_fill,
            0,
            0,
            progress.winfo_width() * remaining / TIMEOUT_SECONDS,
            px(3),
        )
        timer_id = root.after(40, tick)

    # Disable Enter-to-approve when uid == 0 (passwordless WSL root) to prevent accidental confirmation on focus steal.
    if review.require_password:
        root.bind("<Return>", lambda _: approve())
    root.bind("<Escape>", lambda _: close())
    root.protocol("WM_DELETE_WINDOW", close)
    root.update_idletasks()
    width, height = px(560), root.winfo_reqheight()
    x = max(0, (root.winfo_screenwidth() - width) // 2)
    y = max(0, (root.winfo_screenheight() - height) // 2)
    def reset_flash(_: object) -> None:
        nonlocal flashed
        flashed = False

    _ = root.bind("<FocusIn>", reset_flash, add="+")
    root.geometry(f"{width}x{height}+{x}+{y}")
    _ = root.attributes("-topmost", True)
    root.deiconify()
    root.update_idletasks()
    hwnd = int(root.wm_frame(), 0)
    if theme == "dark":
        # DWMWA_USE_IMMERSIVE_DARK_MODE: 20 on Win11/20H1+, fallback 19 on older Win10 builds.
        dark = ctypes.c_int(1)
        frame = ctypes.c_void_p(hwnd)
        set_attribute = ctypes.windll.dwmapi.DwmSetWindowAttribute
        if set_attribute(frame, 20, ctypes.byref(dark), ctypes.sizeof(dark)) != 0:
            set_attribute(frame, 19, ctypes.byref(dark), ctypes.sizeof(dark))
    root.lift()
    if password is not None:
        password.focus_force()
    else:
        # Focus Cancel (not Approve) in passwordless mode so stray Space/Enter defaults to safe cancellation.
        cancel_button.focus_force()
    user32 = _win32_user32()
    flashed = ensure_window_visible(hwnd, user32, force=True, flashed=False)
    now = monotonic()
    deadline = now + TIMEOUT_SECONDS
    next_topmost_at = now + TOPMOST_REFRESH_SECONDS
    tick()
    root.mainloop()
    return result


def main() -> int:
    if os.name != "nt":
        return 2
    # Services can create invisible Tk windows on a noninteractive window station.
    user32 = ctypes.windll.user32
    user32.GetProcessWindowStation.restype = ctypes.c_void_p
    # UOI_FLAGS (1): bit 0 of dwFlags is WSF_VISIBLE; abort if the window station is non-interactive.
    flags = (ctypes.c_uint32 * 3)()
    if (
        not user32.GetUserObjectInformationW(
            ctypes.c_void_p(user32.GetProcessWindowStation()),
            1,
            flags,
            ctypes.sizeof(flags),
            None,
        )
        or not flags[2] & 1
    ):
        return 2
    # Enable system DPI awareness (1) before Tk initializes so winfo_fpixels reflects display scaling.
    try:
        if ctypes.windll.shcore.SetProcessDpiAwareness(1) != 0:
            user32.SetProcessDPIAware()
    except (AttributeError, OSError):
        user32.SetProcessDPIAware()

    return show_prompt(parse_payload(sys.stdin.buffer.read()), windows_theme())


if __name__ == "__main__":
    sys.exit(main())
