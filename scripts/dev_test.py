"""Regression tests for Semgrep gate operating-system errors."""

import argparse
import contextlib
import io
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from scripts import dev


class SemgrepErrorsTest(unittest.TestCase):
    def setUp(self) -> None:
        temporary = tempfile.TemporaryDirectory(prefix="semgrep-errors-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.rules = self.root / "checks" / "semgrep"
        self.fixtures = self.root / "checks" / "testdata" / "semgrep"
        self.rules.mkdir(parents=True)
        self.fixtures.mkdir(parents=True)
        for name, value in (
            ("ROOT", self.root),
            ("SEMGREP_RULES", self.rules),
            ("SEMGREP_FIXTURES", self.fixtures),
        ):
            patcher = mock.patch.object(dev, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)
        patcher = mock.patch.object(dev, "git_go_files", return_value=set())
        patcher.start()
        self.addCleanup(patcher.stop)
        self.args = argparse.Namespace(semgrep="test-semgrep")

    def test_unreadable_rule_keeps_valid_pair(self) -> None:
        unreadable = self.rules / "blocked.yml"
        unreadable.write_text("rules: []\n", encoding="utf-8")
        neighbour = self.rules / "neighbour.yml"
        neighbour.write_text("rules:\n  - id: neighbour\n", encoding="utf-8")
        fixture = self.fixtures / "neighbour.txt"
        fixture.write_text(
            "# ruleid: neighbour\nmatch\n# ok: neighbour\nother\n",
            encoding="utf-8",
        )
        read_text = Path.read_text

        def read(path: Path, *args, **kwargs) -> str:
            if path == unreadable:
                raise PermissionError("read denied\nrule locked")
            return read_text(path, *args, **kwargs)

        for has_fixture in (False, True):
            with self.subTest(has_fixture=has_fixture):
                if has_fixture:
                    (self.fixtures / "blocked.txt").write_text(
                        "unused\n", encoding="utf-8"
                    )
                stderr = io.StringIO()
                with (
                    mock.patch.object(
                        Path, "read_text", autospec=True, side_effect=read
                    ),
                    mock.patch.object(
                        dev,
                        "semgrep_json",
                        return_value={
                            "config_missing_tests": [],
                            "config_with_errors": [],
                            "results": {},
                        },
                    ) as semgrep,
                    contextlib.redirect_stderr(stderr),
                    self.assertRaises(SystemExit) as raised,
                ):
                    dev.semgrep_test(self.args)
                expected = [
                    f"{unreadable.relative_to(self.root)}: cannot read: read denied rule locked"
                ]
                if not has_fixture:
                    expected.append(
                        f"{unreadable.relative_to(self.root)}: rule file has no fixture"
                    )
                self.assertEqual(str(raised.exception).splitlines(), expected)
                semgrep.assert_called_once_with(
                    self.args.semgrep,
                    (0, 1),
                    "--test",
                    "--config",
                    str(neighbour.relative_to(self.root)),
                    str(fixture),
                )
                self.assertNotIn("Traceback", stderr.getvalue())

    def test_unreadable_directory_stops_before_semgrep(self) -> None:
        iterdir = Path.iterdir
        for directory in (self.rules, self.fixtures):
            with self.subTest(directory=directory.relative_to(self.root)):
                error = PermissionError("directory denied\nlisting blocked")

                def entries(path: Path):
                    if path == directory:
                        raise error
                    return iterdir(path)

                stderr = io.StringIO()
                with (
                    mock.patch.object(
                        Path, "iterdir", autospec=True, side_effect=entries
                    ),
                    mock.patch.object(dev, "semgrep_json") as semgrep,
                    contextlib.redirect_stderr(stderr),
                    self.assertRaises(SystemExit) as raised,
                ):
                    dev.semgrep_test(self.args)
                self.assertEqual(
                    str(raised.exception),
                    f"semgrep-test: cannot read {directory.relative_to(self.root)}: "
                    "directory denied listing blocked",
                )
                semgrep.assert_not_called()
                dev.git_go_files.assert_not_called()
                self.assertNotIn("Traceback", stderr.getvalue())

    def test_semgrep_launch_error_names_binary_and_cause(self) -> None:
        binary = str(self.root / "bin" / "semgrep")
        for error in (
            FileNotFoundError("binary missing\nnot installed"),
            PermissionError("execution denied\nnot executable"),
        ):
            with self.subTest(error=type(error).__name__):
                stderr = io.StringIO()
                with (
                    mock.patch.object(
                        dev.subprocess, "run", side_effect=error
                    ) as launch,
                    contextlib.redirect_stderr(stderr),
                    self.assertRaises(SystemExit) as raised,
                ):
                    dev.semgrep_json(binary, (0,), "--config", "rules.yml", ".")
                cause = " ".join(str(error).splitlines())
                self.assertEqual(
                    str(raised.exception), f"semgrep: cannot run {binary}: {cause}"
                )
                self.assertIs(raised.exception.__cause__, error)
                launch.assert_called_once_with(
                    [binary, "--metrics=off", "--json", "--config", "rules.yml", "."],
                    cwd=self.root,
                    text=True,
                    encoding="utf-8",
                    env={**dev.os.environ, "PYTHONUTF8": "1"},
                    capture_output=True,
                )
                self.assertNotIn("Traceback", stderr.getvalue())


if __name__ == "__main__":
    unittest.main()
