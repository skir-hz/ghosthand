# pyright: standard
import pytest

from ghosthand.errors import GhosthandError
from ghosthand.exec_output import OutputBuffer, PagedOutputBuffer
from ghosthand.settings import OUTPUT_LIMIT


def test_output_buffer_omitted_range_matches_display():
    buf = OutputBuffer(100)
    buf.append("a" * 100)
    assert buf.omitted_range() is None

    buf = OutputBuffer(100)
    data = "".join(f"{i % 10}" for i in range(500))
    buf.append(data)
    omitted = buf.omitted_range()
    assert omitted is not None
    start, end = omitted
    rendered = buf.display()
    assert len(rendered) == 100
    assert rendered.startswith(data[:start])
    assert rendered.endswith(data[end:])
    assert f"[... {end - start} characters omitted ...]" in rendered


@pytest.mark.parametrize(
    "prefix",
    [
        "AWS_SECRET_ACCESS_KEY=",
        "OPENAI_API_KEY=",
        "ANTHROPIC_API_KEY=",
        ' "GITHUB_TOKEN":',
        "Authorization: Bearer ",
        "db_password" + " " * 180 + "=",
        "CLIENT_SECRET=",
        "app_secret_key:",
    ],
)
def test_credential_across_single_character_reads(prefix):
    stream = PagedOutputBuffer(1000)
    ordinary = "passwordless=yes mysecret=value BearerCount=2\r\n"
    for char in ordinary + prefix + '"synthetic value"\r\nnext':
        stream.append(char)
    stream.append("", final=True)
    assert (
        stream.display()
        == stream.capture.getvalue()
        == ordinary + prefix + "[REDACTED]\r\nnext"
    )


@pytest.mark.parametrize("width", [1, 7, 8192])
def test_empty_credential_prompts_and_late_value(width: int):
    spaces = " \t" * 90
    prompts = "fake Password:\r\nBearer " + spaces + "\n"
    raw = prompts + "SECRET=" + spaces + "value\nPassword:" + spaces
    expected = prompts + "SECRET=" + spaces + "[REDACTED]\nPassword:" + spaces
    stream = PagedOutputBuffer(2000)
    for start in range(0, len(raw), width):
        stream.append(raw[start : start + width])
    stream.append("", final=True)
    assert stream.display() == stream.capture.getvalue() == expected


@pytest.mark.parametrize("width", [1, 7, 8192])
def test_terminal_redraws_and_credentials(width: int):
    raw = (
        "历史\r\n进度 10%\r\x1b[2K进度 100%\r\n"
        "pass\x1b[31mwo\x1b(Brd=synthetic\x1b[0m\n"
        "Bea\x1b]8;;url\x1b\\rer token\n"
        "-----BEGIN OPEN\x1b[0mSSH PRIVATE KEY-----\rframe\nsecret\n"
        "-----END OPENSSH PRIVATE KEY-----\n旧\r完成\r"
    )
    expected = (
        "历史\r\n进度 100%\r\npassword=[REDACTED]\nBearer [REDACTED]\n"
        "[REDACTED PRIVATE KEY]\n完成"
    )
    stream = PagedOutputBuffer(1000)
    for start in range(0, len(raw), width):
        stream.append(raw[start : start + width])
    stream.append("", final=True)
    assert stream.display() == stream.capture.getvalue() == expected
    assert stream.total == len(expected)


def test_redraw_after_oversized_frame_keeps_streamed_text():
    stream = PagedOutputBuffer(1000)
    frame = "甲" * 65_537
    for start in range(0, len(frame), 8192):
        stream.append(frame[start : start + 8192])
    stream.append("\rold\r完成", final=True)
    assert stream.capture.getvalue() == frame + "\n完成"
    rendered = stream.display()
    assert len(rendered) <= 1000
    assert rendered.startswith("甲")
    assert rendered.endswith("]\n完成")


async def test_exec_output_pages_redacted_streams_and_evicts_old_entries(
    remote, process
):
    project, connect, connection, _ = remote
    prefix = "甲" * 7_990
    begin = "-----BEGIN OPENSSH PRIVATE KEY-----"
    end = "-----END OPENSSH PRIVATE KEY-----"
    suffix = "乙" * 205_000 + ":tail"
    running = process()
    running.stdout.read.side_effect = [
        "old frame\r" + prefix + begin[:18],
        begin[18:] + "synthetic-secret",
        end[:10],
        end[10:] + " GITHUB_TOKEN=synthetic-token\n" + suffix,
        "",
    ]
    running.stderr.read.side_effect = [
        "diagnostic " + begin + "unterminated-secret",
        "",
    ]
    connection.create_process.side_effect = [running]

    result = await project.ssh_exec("show output")
    output_id = result["output_id"]
    visible = prefix + "[REDACTED PRIVATE KEY] GITHUB_TOKEN=[REDACTED]\n" + suffix
    assert "synthetic-secret" not in result["stdout"]
    assert result["stdout"].endswith(":tail")
    assert result["stderr"] == "diagnostic [REDACTED PRIVATE KEY]"
    assert result["stdout_omitted_offset"] < result["stdout_omitted_end"]

    default_first = await project.ssh_output(output_id)
    assert default_first["content"] == visible[:8_000]
    assert default_first["next_offset"] == 8_000

    first_line_end = visible.index("\n") + 1
    first = await project.ssh_output(output_id, length=100_000)
    assert first["content"] == visible[:first_line_end]
    assert first["next_offset"] == first_line_end
    second = await project.ssh_output(output_id, offset=first["next_offset"])
    assert second["content"] == visible[first_line_end : first_line_end + 8_000]
    large = await project.ssh_output(
        output_id, offset=first["next_offset"], length=100_000
    )
    assert large["content"] == visible[first_line_end : first_line_end + 100_000]
    assert large["page_limit"] == 100_000
    assert "length_clamped_from" not in large
    clamped = await project.ssh_output(
        output_id, offset=first["next_offset"], length=250_000
    )
    assert clamped["page_limit"] == 200_000
    assert clamped["length_clamped_from"] == 250_000
    assert clamped["content"] == visible[first_line_end:200_000]
    last = await project.ssh_output(output_id, offset=199_990)
    assert last["content"] == visible[199_990:200_000]
    assert last["next_offset"] is None
    assert last["cached_chars"] == 200_000
    assert last["total_chars"] == len(visible)
    assert (await project.ssh_output(output_id, "stderr"))["content"] == result[
        "stderr"
    ]
    assert (await project.ssh_output(output_id, offset=300_000))["content"] == ""
    connect.assert_awaited_once()
    connection.create_process.assert_awaited_once()

    connection.create_process.side_effect = lambda *_args, **_kwargs: process(
        "x" * (OUTPUT_LIMIT + 1)
    )
    for _ in range(8):
        await project.ssh_exec("show output")
    with pytest.raises(GhosthandError) as expired:
        await project.ssh_output(output_id)
    assert expired.value.error_code == "OUTPUT_NOT_FOUND"


@pytest.mark.parametrize("limit", [100, 140, 200, 500, 1000])
def test_output_buffer_multiline_alignment_and_invariants(limit: int):
    data = "".join(f"line-{i:04d}: payload\n" for i in range(200))
    buf = OutputBuffer(limit)
    buf.append(data)
    omitted = buf.omitted_range()
    assert omitted is not None
    start, end = omitted
    rendered = buf.display()
    assert len(rendered) <= limit
    assert rendered.startswith(data[:start])
    assert rendered.endswith(data[end:])
    assert data[:start].endswith("\n")
    assert data[end - 1] == "\n"
    marker = f"\n[... {end - start} characters omitted ...]\n"
    assert rendered == data[:start] + marker + data[end:]


def test_output_buffer_mixed_long_line_fallbacks():
    # Long head line without newline + multiline tail
    data = "H" * 200 + "\n" + "".join(f"t-{i:03d}\n" for i in range(60))
    buf = OutputBuffer(120)
    buf.append(data)
    omitted = buf.omitted_range()
    assert omitted is not None
    start, end = omitted
    rendered = buf.display()
    assert len(rendered) <= 120
    assert rendered.startswith(data[:start])
    assert rendered.endswith(data[end:])
    assert data[end - 1] == "\n"

    # Multiline head + single long tail line ending with newline at the very end
    data2 = "".join(f"h-{i:03d}\n" for i in range(60)) + "T" * 200 + "\n"
    buf2 = OutputBuffer(120)
    buf2.append(data2)
    omitted2 = buf2.omitted_range()
    assert omitted2 is not None
    start2, end2 = omitted2
    rendered2 = buf2.display()
    assert len(rendered2) <= 120
    assert rendered2.startswith(data2[:start2])
    assert rendered2.endswith(data2[end2:])
    assert data2[:start2].endswith("\n")


def test_output_cache_line_aligned_paging_and_flexible_length():
    from ghosthand.exec_output import OutputCache

    data = "".join(f"row-{i:04d} ok\n" for i in range(2_500))  # 12 chars/line = 30,000
    buf = PagedOutputBuffer(OUTPUT_LIMIT)
    buf.append(data, final=True)
    err_buf = PagedOutputBuffer(OUTPUT_LIMIT)
    err_buf.append("", final=True)
    cache = OutputCache()
    oid = cache.store({"stdout": buf, "stderr": err_buf})

    # Walk with default page size (length=None -> min(8_000, limit)): every non-final page snaps to newline.
    chunks: list[str] = []
    offset: int | None = 0
    while offset is not None:
        page = cache.page(oid, "stdout", offset, None, OUTPUT_LIMIT)
        assert page["page_limit"] == 8_000
        assert "length_clamped_from" not in page
        assert len(page["content"]) <= 8_000
        if page["next_offset"] is not None:
            assert page["content"].endswith("\n")
        chunks.append(page["content"])
        offset = page["next_offset"]
    assert "".join(chunks) == data

    # Default length=None with output_limit < 8_000 uses output_limit without clamping.
    small_default = cache.page(oid, "stdout", 0, None, 500)
    assert small_default["page_limit"] == 500
    assert "length_clamped_from" not in small_default
    assert len(small_default["content"]) <= 500

    # Explicit length > OUTPUT_LIMIT up to 200_000 is honored without clamping and stays line-aligned.
    medium = cache.page(oid, "stdout", 0, 10_000, OUTPUT_LIMIT)
    assert medium["page_limit"] == 10_000
    assert "length_clamped_from" not in medium
    assert 8_000 < len(medium["content"]) <= 10_000
    assert medium["content"].endswith("\n")
    widened = cache.page(oid, "stdout", 0, 20_000, OUTPUT_LIMIT)
    assert widened["page_limit"] == 20_000
    assert "length_clamped_from" not in widened
    assert 12_000 < len(widened["content"]) <= 20_000
    assert widened["content"].endswith("\n")

    # Explicit length > max(limit, 200_000) is clamped with explicit length_clamped_from.
    clamped = cache.page(oid, "stdout", 0, 250_000, OUTPUT_LIMIT)
    assert clamped["page_limit"] == 200_000
    assert clamped["length_clamped_from"] == 250_000
    assert clamped["content"] == data

    # Single line longer than page size falls back cleanly to raw slice for forward progress.
    long_line = "z" * 25_000
    long_buf = PagedOutputBuffer(OUTPUT_LIMIT)
    long_buf.append(long_line, final=True)
    long_oid = cache.store({"stdout": long_buf, "stderr": err_buf})
    p1 = cache.page(long_oid, "stdout", 0, 10_000, OUTPUT_LIMIT)
    assert len(p1["content"]) == 10_000 and p1["next_offset"] == 10_000
    p2 = cache.page(long_oid, "stdout", 0, 50_000, OUTPUT_LIMIT)
    assert len(p2["content"]) == 25_000 and p2["next_offset"] is None
    assert p2["page_limit"] == 50_000 and "length_clamped_from" not in p2

    # PagedOutputBuffer stays bounded at _OUTPUT_CAPTURE_CHARS (200k) even when limit > 200k
    # so persisted dual-stream 4-byte UTF-8 JSON never exceeds the 4 MiB cache file limit.
    big_buf = PagedOutputBuffer(550_000)
    big_buf.append("a" * 240_000, final=True)
    assert big_buf.capture.tell() == 200_000


def test_output_cache_omitted_only_zero_overlap_and_edge_cases():
    from ghosthand.exec_output import OutputCache

    data = "".join(f"item-{i:04d} value\n" for i in range(2_500))  # 16 chars/line = 40,000
    limit = 2_000
    buf = PagedOutputBuffer(limit)
    buf.append(data, final=True)
    err_buf = PagedOutputBuffer(limit)
    err_buf.append("short stderr\n", final=True)
    omitted = buf.omitted_range()
    assert omitted is not None
    omitted_start, omitted_end = omitted

    cache = OutputCache()
    oid = cache.store({"stdout": buf, "stderr": err_buf})

    # Traverse omitted middle range across multiple pages with zero overlap against head/tail.
    omitted_chunks: list[str] = []
    offset: int | None = 0
    while offset is not None:
        page = cache.page(oid, "stdout", offset, 1_000, limit, omitted_only=True)
        assert page["omitted_start"] == omitted_start
        assert page["omitted_end"] == omitted_end
        assert page["omitted_only"] is True
        if not omitted_chunks:
            assert page["offset"] == omitted_start
        if page["next_offset"] is not None:
            assert page["content"].endswith("\n")
            assert page["next_offset"] < omitted_end
        omitted_chunks.append(page["content"])
        offset = page["next_offset"]
    assert "".join(omitted_chunks) == data[omitted_start:omitted_end]
    assert data[:omitted_start] + "".join(omitted_chunks) + data[omitted_end:] == data

    # Offset past omitted_end returns empty page with next_offset=None.
    past = cache.page(oid, "stdout", omitted_end, 1_000, limit, omitted_only=True)
    assert past["content"] == "" and past["next_offset"] is None

    # Non-truncated stream with omitted_only=True returns empty page without omitted bounds.
    non_trunc = cache.page(oid, "stderr", 0, 1_000, limit, omitted_only=True)
    assert non_trunc["content"] == ""
    assert non_trunc["next_offset"] is None
    assert non_trunc["omitted_only"] is True
    assert "omitted_start" not in non_trunc and "omitted_end" not in non_trunc

    # Capture truncated at 200k: omitted_only stops cleanly at cached_chars (200k).
    huge = "".join(f"L{i:06d} payload!\n" for i in range(15_000))  # 17 chars/line = 255,000
    huge_buf = PagedOutputBuffer(OUTPUT_LIMIT)
    huge_buf.append(huge, final=True)
    huge_omitted = huge_buf.omitted_range()
    assert huge_omitted is not None and huge_omitted[1] > 200_000
    huge_oid = cache.store({"stdout": huge_buf, "stderr": err_buf})
    got: list[str] = []
    cur: int | None = 0
    while cur is not None:
        p = cache.page(huge_oid, "stdout", cur, OUTPUT_LIMIT, OUTPUT_LIMIT, omitted_only=True)
        assert p["cached_chars"] == 200_000 and p["total_chars"] == len(huge)
        assert p["omitted_start"] == huge_omitted[0]
        assert p["omitted_end"] == huge_omitted[1]
        got.append(p["content"])
        cur = p["next_offset"]
    assert "".join(got) == huge[huge_omitted[0] : 200_000]
