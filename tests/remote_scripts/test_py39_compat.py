"""Static checks keeping the embedded helpers (and these tests) valid on Python 3.9."""

from __future__ import annotations

import ast
import unittest
from collections.abc import Iterator
from pathlib import Path

from _support import SCRIPTS_DIR

TESTS_DIR = Path(__file__).resolve().parent
EXPECTED_SCRIPTS = {
    "exec_python_launcher.py",
    "linux_job.py",
    "linux_sync.py",
    "sync_chown.py",
    "sync_manifest.py",
    "wsl_fs.py",
}
# Explicit because sys.stdlib_module_names only exists on 3.10+. Extend it only with modules
# that are part of the Python 3.9 standard library.
ALLOWED_MODULES = {
    "__future__", "base64", "contextlib", "ctypes", "errno", "grp", "hashlib", "json", "os",
    "pathlib", "posixpath", "pwd", "re", "select", "shutil", "signal", "stat", "struct",
    "subprocess", "sys", "time", "typing", "uuid",
}  # fmt: skip
TYPE_NAMES = {"bool", "bytes", "dict", "float", "int", "list", "object", "set", "str", "tuple"}


def imported_modules(tree: ast.AST) -> Iterator[str]:
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for alias in node.names:
                yield alias.name.split(".")[0]
        elif isinstance(node, ast.ImportFrom):
            yield "." if node.level else (node.module or "").split(".")[0]


def looks_like_type(node: ast.AST) -> bool:
    if isinstance(node, ast.Subscript):
        node = node.value
    return (isinstance(node, ast.Constant) and node.value is None) or (
        isinstance(node, ast.Name) and node.id in TYPE_NAMES
    )


def runtime_type_unions(tree: ast.Module) -> list[int]:
    """Line numbers of evaluated `X | None`-style unions, which raise TypeError before 3.10."""
    lazy: set[int] = set()
    if any(
        isinstance(node, ast.ImportFrom)
        and node.module == "__future__"
        and any(alias.name == "annotations" for alias in node.names)
        for node in tree.body
    ):
        for node in ast.walk(tree):
            for field in ("annotation", "returns"):
                annotation = getattr(node, field, None)
                if isinstance(annotation, ast.AST):
                    lazy.update(id(child) for child in ast.walk(annotation))
    return sorted(
        node.lineno
        for node in ast.walk(tree)
        if isinstance(node, ast.BinOp)
        and isinstance(node.op, ast.BitOr)
        and id(node) not in lazy
        and (looks_like_type(node.left) or looks_like_type(node.right))
    )


class Python39CompatTests(unittest.TestCase):
    def test_script_set_is_complete(self) -> None:
        self.assertEqual({path.name for path in SCRIPTS_DIR.glob("*.py")}, EXPECTED_SCRIPTS)

    def test_scripts(self) -> None:
        match_node = getattr(ast, "Match", None)
        for name in sorted(EXPECTED_SCRIPTS):
            with self.subTest(script=name):
                raw = (SCRIPTS_DIR / name).read_bytes()
                self.assertNotIn(b"\r", raw)
                source = raw.decode("utf-8")
                compile(source, name, "exec")
                tree = ast.parse(source, name, feature_version=(3, 9))
                if match_node is not None:
                    self.assertFalse([n for n in ast.walk(tree) if isinstance(n, match_node)])
                self.assertEqual(set(imported_modules(tree)) - ALLOWED_MODULES, set())
                self.assertEqual(runtime_type_unions(tree), [])

    def test_test_suite_syntax(self) -> None:
        paths = sorted(TESTS_DIR.rglob("*.py"))
        self.assertIn(Path(__file__).resolve(), paths)
        for path in paths:
            with self.subTest(path=path.relative_to(TESTS_DIR).as_posix()):
                source = path.read_bytes().decode("utf-8")
                self.assertNotIn("\r", source)
                tree = ast.parse(source, filename=str(path), feature_version=(3, 9))
                self.assertEqual(runtime_type_unions(tree), [])

    def test_union_detector(self) -> None:
        source = "def f(a: int | None) -> str | None: ...\nT = int | None\nx = 1 | 2\n"
        self.assertEqual(runtime_type_unions(ast.parse(source)), [1, 1, 2])
        lazy = "from __future__ import annotations\n" + source
        self.assertEqual(runtime_type_unions(ast.parse(lazy)), [3])


if __name__ == "__main__":
    unittest.main()
