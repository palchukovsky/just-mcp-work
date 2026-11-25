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
            "# ruleid: neighbour\nmatch\n",
            encoding="utf-8",
        )
        read_text = Path.read_text

        def read(path: Path, *args, **kwargs) -> str:
            if path == unreadable:
                raise error
            return read_text(path, *args, **kwargs)

        for has_fixture in (False, True):
            if has_fixture:
                (self.fixtures / "blocked.txt").write_text("unused\n", encoding="utf-8")
            for error in (
                PermissionError("read denied\nrule locked"),
                UnicodeDecodeError("utf-8", b"\xff", 0, 1, "invalid start byte"),
            ):
                with self.subTest(has_fixture=has_fixture, error=type(error).__name__):
                    stderr = io.StringIO()
                    with (
                        mock.patch.object(
                            Path, "read_text", autospec=True, side_effect=read
                        ),
                        mock.patch.object(
                            dev,
                            "semgrep_json",
                            return_value={
                                "errors": [],
                                "config_missing_tests": [],
                                "config_with_errors": [],
                                "results": {},
                            },
                        ) as semgrep,
                        contextlib.redirect_stderr(stderr),
                        self.assertRaises(SystemExit) as raised,
                    ):
                        dev.semgrep_test(self.args)
                    config = str(unreadable.relative_to(self.root))
                    expected_calls = []
                    if isinstance(error, UnicodeDecodeError):
                        expected = [f"{config}: {error}"]
                        expected_calls.append(
                            mock.call(
                                self.args.semgrep,
                                (0,),
                                "--config",
                                config,
                                "--timeout",
                                "0",
                                ".",
                            )
                        )
                        self.assertNotIn("cannot read", str(raised.exception))
                    else:
                        expected = [f"{config}: cannot read: read denied rule locked"]
                    if not has_fixture:
                        expected.append(f"{config}: rule file has no fixture")
                    expected.append(
                        f"{neighbour.relative_to(self.root)}: rule neighbour "
                        "has no ok: case in its fixture"
                    )
                    self.assertEqual(str(raised.exception).splitlines(), expected)
                    expected_calls.append(
                        mock.call(
                            self.args.semgrep,
                            (0, 1),
                            "--test",
                            "--config",
                            str(neighbour.relative_to(self.root)),
                            str(fixture),
                        )
                    )
                    self.assertEqual(semgrep.call_args_list, expected_calls)
                    self.assertNotIn("Traceback", stderr.getvalue())

    def test_unreadable_fixture_keeps_other_pairs(self) -> None:
        blocked = self.fixtures / "blocked.txt"
        for stem in ("blocked", "neighbour"):
            (self.rules / f"{stem}.yml").write_text(
                f"rules:\n  - id: {stem}\n", encoding="utf-8"
            )
            (self.fixtures / f"{stem}.txt").write_text(
                f"# ruleid: {stem}\nmatch\n", encoding="utf-8"
            )
        read_text = Path.read_text

        def read(path: Path, *args, **kwargs) -> str:
            if path == blocked:
                raise error
            return read_text(path, *args, **kwargs)

        for error in (
            PermissionError("read denied\nfixture locked"),
            UnicodeDecodeError("utf-8", b"\xff", 0, 1, "invalid start byte"),
        ):
            with self.subTest(error=type(error).__name__):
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
                cause = " ".join(str(error).splitlines())
                self.assertEqual(
                    str(raised.exception).splitlines(),
                    [
                        f"{blocked.relative_to(self.root)}: cannot read: {cause}",
                        f"{(self.rules / 'neighbour.yml').relative_to(self.root)}: rule neighbour "
                        "has no ok: case in its fixture",
                    ],
                )
                semgrep.assert_called_once_with(
                    self.args.semgrep,
                    (0, 1),
                    "--test",
                    "--config",
                    str(self.rules.relative_to(self.root)),
                    str(self.fixtures),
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
