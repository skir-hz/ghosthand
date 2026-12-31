"""Static checks keeping the embedded helpers (and these tests) valid on Python 3.8."""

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
# that are part of the Python 3.8 standard library.
ALLOWED_MODULES = {
    "__future__", "base64", "contextlib", "ctypes", "errno", "grp", "hashlib", "json", "os",
    "pathlib", "posixpath", "pwd", "re", "select", "shutil", "signal", "stat", "struct",
    "subprocess", "sys", "time", "typing", "uuid",
}  # fmt: skip
TYPE_NAMES = {"bool", "bytes", "dict", "float", "int", "list", "object", "set", "str", "tuple"}
NEWER_METHODS = {"is_relative_to", "removeprefix", "removesuffix"}
GENERIC_BUILTINS = {"dict", "frozenset", "list", "set", "tuple", "type"}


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


def lazy_annotations(tree: ast.Module) -> set[int]:
    """IDs of the nodes that `from __future__ import annotations` keeps from being evaluated."""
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
    return lazy


def runtime_type_unions(tree: ast.Module) -> list[int]:
    """Line numbers of evaluated `X | None`-style unions, which raise TypeError before 3.10."""
    lazy = lazy_annotations(tree)
    return sorted(
        node.lineno
        for node in ast.walk(tree)
        if isinstance(node, ast.BinOp)
        and isinstance(node.op, ast.BitOr)
        and id(node) not in lazy
        and (looks_like_type(node.left) or looks_like_type(node.right))
    )


def newer_api_uses(tree: ast.Module) -> list[int]:
    """Line numbers of common APIs added in 3.9, which parsing for 3.8 does not reject."""
    lazy = lazy_annotations(tree)
    return sorted(
        node.lineno
        for node in ast.walk(tree)
        if (isinstance(node, ast.Attribute) and node.attr in NEWER_METHODS)
        or (isinstance(node, ast.Call) and any(k.arg == "umask" for k in node.keywords))
        or (
            isinstance(node, ast.Subscript)
            and isinstance(node.value, ast.Name)
            and node.value.id in GENERIC_BUILTINS
            and id(node) not in lazy
        )
    )


class Python38CompatTests(unittest.TestCase):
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
                tree = ast.parse(source, name, feature_version=(3, 8))
                if match_node is not None:
                    self.assertFalse([n for n in ast.walk(tree) if isinstance(n, match_node)])
                self.assertEqual(set(imported_modules(tree)) - ALLOWED_MODULES, set())
                self.assertEqual(runtime_type_unions(tree), [])
                self.assertEqual(newer_api_uses(tree), [])

    def test_test_suite_syntax(self) -> None:
        paths = sorted(TESTS_DIR.rglob("*.py"))
        self.assertIn(Path(__file__).resolve(), paths)
        for path in paths:
            with self.subTest(path=path.relative_to(TESTS_DIR).as_posix()):
                source = path.read_bytes().decode("utf-8")
                self.assertNotIn("\r", source)
                tree = ast.parse(source, filename=str(path), feature_version=(3, 8))
                self.assertEqual(runtime_type_unions(tree), [])
                self.assertEqual(newer_api_uses(tree), [])

    def test_union_detector(self) -> None:
        source = "def f(a: int | None) -> str | None: ...\nT = int | None\nx = 1 | 2\n"
        self.assertEqual(runtime_type_unions(ast.parse(source)), [1, 1, 2])
        lazy = "from __future__ import annotations\n" + source
        self.assertEqual(runtime_type_unions(ast.parse(lazy)), [3])

    def test_newer_api_detector(self) -> None:
        source = (
            "from __future__ import annotations\n"
            "x: dict[str, int] = {}\n"
            "X = dict[str, int]\n"
            "path.is_relative_to(root)\n"
            "name.removeprefix('a').removesuffix('b')\n"
            "subprocess.Popen(argv, umask=0o022)\n"
            "os.umask(0o022)\n"
        )
        self.assertEqual(newer_api_uses(ast.parse(source)), [3, 4, 5, 5, 6])


if __name__ == "__main__":
    unittest.main()
