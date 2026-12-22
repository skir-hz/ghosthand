# pyright: standard

import json
import shlex
from typing import final

import pytest

from ghosthand.sudo_prompt import (
    FLASHW_ATTENTION_FLAGS,
    HWND_TOPMOST,
    PALETTES,
    SWP_TOPMOST_FLAGS,
    FlashWindowInfo,
    ensure_window_visible,
    format_command,
    parse_payload,
    resolve_theme,
    valid_password,
    visible_line,
)


def test_parse_payload_preserves_review_context_and_raw_json():
    payload = {
        "host": "2001:db8::1",
        "port": 2222,
        "user": "deploy",
        "run_as": "root",
        "cwd": "/srv/发布",
        "argv": ["/usr/bin/printf", "a b", ""],
        "timeout_seconds": 45,
        "extra": True,
    }

    review = parse_payload(json.dumps(payload, ensure_ascii=True).encode("ascii"))

    assert (review.target, review.run_as, review.cwd, review.timeout) == (
        "deploy@[2001:db8::1]:2222",
        "root",
        "/srv/发布",
        "45s",
    )
    assert review.argv == ("/usr/bin/printf", "a b", "")
    assert review.raw == json.dumps(payload, ensure_ascii=True, indent=2)


@pytest.mark.parametrize(
    "payload", [b"", b"legacy review\n/bin/true", b'["/bin/true"]']
)
def test_parse_payload_without_json_object(payload: bytes):
    review = parse_payload(payload)

    assert (review.target, review.run_as, review.cwd, review.timeout, review.argv) == (
        "—",
        "—",
        "—",
        "—",
        (),
    )
    assert review.raw == payload.decode("ascii")


def test_parse_payload_defaults_missing_or_malformed_fields():
    review = parse_payload(
        b'{"host":"build.example.net","port":false,"argv":["/bin/true",null],"timeout_seconds":-1}'
    )

    assert (review.target, review.run_as, review.cwd, review.timeout, review.argv) == (
        "build.example.net",
        "—",
        "—",
        "—",
        (),
    )
    assert json.loads(review.raw)["argv"] == ["/bin/true", None]


def test_format_command_quotes_executable_and_arguments():
    argv = (
        "/opt/my tools/printf",
        "",
        "two words",
        "it's here",
        "$HOME",
        "hello\nworld",
    )

    head, args = format_command(argv)

    assert shlex.split(head) == [argv[0]]
    assert shlex.split(head + args) == list(argv)
    assert format_command(()) == ("", "")
    assert visible_line("hello\nworld\u202e") == r"hello\nworld\u202e"


@pytest.mark.parametrize(
    ("value", "valid"),
    [
        (b"a", True),
        ("密".encode() * 42 + b"x", True),
        ("密".encode() * 43, False),
        (b"", False),
        (b"a\0b", False),
        (b"a\nb", False),
        (b"a\rb", False),
        (b"\xff", False),
        (b"\xed\xa0\x80", False),
    ],
)
def test_valid_password_uses_utf8_byte_limit(value: bytes, valid: bool):
    assert valid_password(value) is valid


@pytest.mark.parametrize(
    ("override", "registry", "expected"),
    [
        ("dark", 1, "dark"),
        ("light", 0, "light"),
        (None, 1, "light"),
        (None, 0, "dark"),
        (None, None, "dark"),
        ("auto", 1, "light"),
        (None, "1", "dark"),
    ],
)
def test_resolve_theme(override: str | None, registry: object, expected: str):
    assert resolve_theme(override, registry) == expected


@pytest.mark.parametrize("theme", ["dark", "light"])
def test_button_palette_colors_are_distinct_and_readable(theme: str):
    def luminance(color: str) -> float:
        red, green, blue = (
            int(color[index : index + 2], 16) / 255 for index in (1, 3, 5)
        )
        return sum(
            weight
            * (value / 12.92 if value <= 0.04045 else ((value + 0.055) / 1.055) ** 2.4)
            for value, weight in ((red, 0.2126), (green, 0.7152), (blue, 0.0722))
        )

    colors = PALETTES[theme]
    assert {colors["hover"], colors["pressed"]}.isdisjoint(
        {colors["surface"], colors["input"]}
    )
    for foreground, backgrounds in (
        ("primary_text", ("accent", "primary_hover", "primary_pressed")),
        ("text", ("hover", "pressed")),
    ):
        assert len({colors[background] for background in backgrounds}) == len(
            backgrounds
        )
        for background in backgrounds:
            low, high = sorted(
                (luminance(colors[foreground]), luminance(colors[background]))
            )
            assert (high + 0.05) / (low + 0.05) >= 4.5


def test_parse_payload_wsl_target_and_require_password():
    payload = {
        "wsl_distro": "Ubuntu-22.04",
        "user": "root",
        "run_as": "root",
        "cwd": "/srv/project",
        "argv": ["/usr/bin/id", "-u"],
        "timeout_seconds": 30,
        "require_password": False,
    }
    review = parse_payload(json.dumps(payload, ensure_ascii=True).encode("ascii"))
    assert review.target == "wsl:root@Ubuntu-22.04"
    assert review.require_password is False
    assert review.run_as == "root"
    assert review.cwd == "/srv/project"
    assert review.timeout == "30s"

    without_user = parse_payload(
        json.dumps({"wsl_distro": "Debian-12", "port": 2222}).encode("ascii")
    )
    assert without_user.target == "wsl:Debian-12"
    assert without_user.require_password is True

    non_bool_flag = parse_payload(
        json.dumps({"wsl_distro": "Ubuntu-22.04", "require_password": 0}).encode(
            "ascii"
        )
    )
    assert non_bool_flag.require_password is True


@final
class _FakeUser32:
    def __init__(self, *, foreground: int | None, iconic: bool = False) -> None:
        self.foreground = foreground
        self.iconic = iconic
        self.set_window_pos_calls: list[tuple[int, int, int, int, int, int, int]] = []
        self.flash_calls: list[tuple[int, int, int, int]] = []

    def GetForegroundWindow(self) -> int | None:
        return self.foreground

    def IsIconic(self, hwnd: int) -> int:
        _ = hwnd
        return int(self.iconic)

    def SetWindowPos(
        self,
        hwnd: int,
        insert_after: int,
        x: int,
        y: int,
        cx: int,
        cy: int,
        flags: int,
    ) -> int:
        self.set_window_pos_calls.append((hwnd, insert_after, x, y, cx, cy, flags))
        return 1

    def FlashWindowEx(self, info: object) -> int:
        struct: object = getattr(info, "_obj", None)
        assert isinstance(struct, FlashWindowInfo)
        self.flash_calls.append(
            (
                int(struct.hwnd),
                int(struct.dwFlags),
                int(struct.uCount),
                int(struct.dwTimeout),
            )
        )
        return 1


def test_ensure_window_visible_initial_and_periodic_topmost_without_focus_steal():
    hwnd = 0x1234
    # Initial display when another window owns foreground: pins topmost and flashes taskbar once.
    user32 = _FakeUser32(foreground=0x9999)
    flashed = ensure_window_visible(hwnd, user32, force=True, flashed=False)
    assert flashed is True
    assert user32.set_window_pos_calls == [
        (hwnd, HWND_TOPMOST, 0, 0, 0, 0, SWP_TOPMOST_FLAGS)
    ]
    assert user32.flash_calls == [(hwnd, FLASHW_ATTENTION_FLAGS, 0, 0)]

    # Periodic refresh while still unfocused: re-asserts topmost without re-triggering flash.
    flashed = ensure_window_visible(hwnd, user32, flashed=flashed)
    assert flashed is True
    assert len(user32.set_window_pos_calls) == 2
    assert len(user32.flash_calls) == 1

    # Once user focuses the dialog: skips SetWindowPos and clears flashed state.
    user32.foreground = hwnd
    flashed = ensure_window_visible(hwnd, user32, flashed=flashed)
    assert flashed is False
    assert len(user32.set_window_pos_calls) == 2
    assert len(user32.flash_calls) == 1

    # If user clicks away again: re-asserts topmost and flashes taskbar once more.
    user32.foreground = 0x8888
    flashed = ensure_window_visible(hwnd, user32, flashed=flashed)
    assert flashed is True
    assert len(user32.set_window_pos_calls) == 3
    assert len(user32.flash_calls) == 2


def test_ensure_window_visible_respects_minimized_and_initial_foreground():
    hwnd = 0x5678
    # Initial display already in foreground: still pins topmost once, does not flash taskbar.
    user32 = _FakeUser32(foreground=hwnd)
    flashed = ensure_window_visible(hwnd, user32, force=True, flashed=False)
    assert flashed is False
    assert user32.set_window_pos_calls == [
        (hwnd, HWND_TOPMOST, 0, 0, 0, 0, SWP_TOPMOST_FLAGS)
    ]
    assert user32.flash_calls == []

    # Minimized window: never forces SetWindowPos (respects user minimize), still flashes taskbar.
    user32.foreground = 0x9999
    user32.iconic = True
    flashed = ensure_window_visible(hwnd, user32, flashed=flashed)
    assert flashed is True
    assert len(user32.set_window_pos_calls) == 1
    assert user32.flash_calls == [(hwnd, FLASHW_ATTENTION_FLAGS, 0, 0)]

    # Missing HWND is a safe no-op.
    assert ensure_window_visible(0, user32, force=True, flashed=False) is False
    assert len(user32.set_window_pos_calls) == 1
