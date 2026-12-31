"""Tests for how the bootstrap scripts choose a Python interpreter."""

from __future__ import annotations

import os
import subprocess
import sys
import unittest

from _support import IS_POSIX, PROCESS_TIMEOUT, SCRIPTS_DIR, TempDirTestCase

# Consuming stdin here would take the helper source away from the interpreter that is chosen next.
OLD = "#!/bin/sh\n/bin/cat >/dev/null\nexit 1\n"
BROKEN = "#!/nonexistent/python\n"
USABLE = f"#!/bin/sh\nexec '{sys.executable}' \"$@\"\n"
WSL_PATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
SOURCE = "import os, sys; print(__name__, os.getpid(), os.environ['PATH'], sys.stdin.read())"


@unittest.skipUnless(IS_POSIX, "needs /bin/sh")
class BootstrapTests(TempDirTestCase):
    def check(
        self, interpreters: dict[str, str], code: int, job_error: str = "", chosen: str = ""
    ) -> None:
        for script in ("job_bootstrap.sh", "wsl_fs_bootstrap.sh"):
            with self.subTest(script=script, interpreters=sorted(interpreters)):
                found = self.tmp / script / "-".join(["bin", *sorted(interpreters)])
                other = self.tmp / script / "other"
                for directory in (found, other):
                    directory.mkdir(parents=True, exist_ok=True)
                for name, content in interpreters.items():
                    (found / name).write_text(content.replace("exec ", f"echo {name} >&2\nexec "))
                    (found / name).chmod(0o755)
                text = (SCRIPTS_DIR / script).read_text(encoding="utf-8")
                path = str(found)
                if script == "wsl_fs_bootstrap.sh":
                    # Only the fixed directories count, and the helper keeps the original PATH.
                    self.assertEqual(text.count(WSL_PATH), 1)
                    text = text.replace(WSL_PATH, str(found))
                    path = str(other)
                    (other / "python3").write_text(USABLE)
                    (other / "python3").chmod(0o755)
                with subprocess.Popen(
                    ["/bin/sh", "-c", text],
                    stdin=subprocess.PIPE,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    env={**os.environ, "PATH": path},
                    encoding="utf-8",
                ) as process:
                    out, err = process.communicate(
                        f"{len(SOURCE)}\n{SOURCE}request", timeout=PROCESS_TIMEOUT
                    )
                self.assertEqual(process.returncode, code, err)
                if code == 0:
                    self.assertEqual(out, f"__main__ {process.pid} {path} request\n")
                    self.assertEqual(err, chosen + "\n")
                else:
                    expected = f"GH_JOB_ERR={job_error}\n" if script == "job_bootstrap.sh" else ""
                    self.assertEqual((out, err), ("", expected))

    def test_prefers_python3(self) -> None:
        self.check({"python3": USABLE, "python3.9": USABLE}, 0, chosen="python3")

    def test_versioned_fallback(self) -> None:
        self.check({"python3": OLD, "python3.8": USABLE}, 0, chosen="python3.8")
        self.check(
            {"python3": OLD, "python3.8": BROKEN, "python3.12": USABLE}, 0, chosen="python3.12"
        )
        self.check({"python3.14": USABLE}, 0, chosen="python3.14")

    def test_only_unusable(self) -> None:
        self.check({"python3": OLD}, 126, "OLD_PYTHON3")
        self.check({"python3": OLD, "python3.8": BROKEN}, 126, "OLD_PYTHON3")

    def test_missing(self) -> None:
        self.check({}, 127, "NO_PYTHON3")


if __name__ == "__main__":
    unittest.main()
