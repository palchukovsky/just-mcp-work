#!/usr/bin/env python3
"""Cross-platform development, build, package, release, and smoke helpers."""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import platform
import queue
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import zipfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
BINARY = "just-mcp-work.exe" if os.name == "nt" else "just-mcp-work"
SEMGREP_RULES = ROOT / "checks" / "semgrep"
SEMGREP_FIXTURES = ROOT / "checks" / "testdata" / "semgrep"
# The comment prefixes and the optional single space are the ones `semgrep
# --test` itself accepts; todoruleid and todook never match.
SEMGREP_ANNOTATION = re.compile(r"(?:#|//|<!--|\(\*) ?(ruleid|ok):(.*)")
GO_MIT_HEADER = (
    "// Copyright (c) Eugene V. Palchukovsky\n"
    "// SPDX-License-Identifier: MIT\n"
    "// Please see https://github.com/palchukovsky/just-mcp-work for details.\n"
)
TARGETS = [
    ("linux", "amd64"),
    ("linux", "arm64"),
    ("darwin", "arm64"),
    ("windows", "amd64"),
]


def run(
    command: list[str], *, env: dict[str, str] | None = None, cwd: Path = ROOT
) -> None:
    subprocess.run(command, cwd=cwd, env=env, check=True)


def ensure_venv(_: argparse.Namespace) -> None:
    venv = Path(os.environ.get("JMW_VENV", ROOT / ".venv"))
    python = venv / ("Scripts/python.exe" if os.name == "nt" else "bin/python")
    if not python.exists():
        run([sys.executable, "-m", "venv", str(venv)])


def gofmt_check(_: argparse.Namespace) -> None:
    files = sorted(
        str(path.relative_to(ROOT))
        for path in ROOT.rglob("*.go")
        if ".git" not in path.parts
    )
    completed = subprocess.run(
        ["gofmt", "-l", *files], cwd=ROOT, check=True, text=True, capture_output=True
    )
    if completed.stdout.strip():
        raise SystemExit("Go files need formatting:\n" + completed.stdout)


def semgrep_scan(args: argparse.Namespace) -> None:
    """Fail on any finding or Semgrep error in the tree scan."""
    # A rule timeout is a gate error; disable it so slow machines can finish.
    report = semgrep_json(
        args.semgrep, (0,), "--config", str(SEMGREP_RULES), "--timeout", "0", "."
    )
    if not isinstance(report, dict):
        raise SystemExit(f"semgrep-scan: expected a JSON object, got {report!r}")
    problems = format_semgrep_errors(report.get("errors"))
    results = report.get("results")
    if isinstance(results, list):
        for result in results:
            message = " ".join(result["extra"]["message"].splitlines())
            problems.append(
                f"{result['path']}:{result['start']['line']}: {result['check_id']}: {message}"
            )
    else:
        problems.append(f"semgrep-scan: expected a results list, got {results!r}")
    if problems:
        raise SystemExit("\n".join(problems))


def check_go_headers(paths: list[Path], problems: list[str]) -> None:
    for path in paths:
        try:
            with (ROOT / path).open(encoding="utf-8") as source:
                if source.read(len(GO_MIT_HEADER)) != GO_MIT_HEADER:
                    problems.append(f"{path}: missing MIT header")
        except (OSError, UnicodeDecodeError) as error:
            problems.append(f"{path}: cannot read: {error}")


def git_go_files(*options: str) -> set[Path]:
    completed = subprocess.run(
        ["git", "ls-files", "-z", *options, "--", "*.go"],
        cwd=ROOT,
        check=True,
        capture_output=True,
    )
    return {Path(os.fsdecode(path)) for path in completed.stdout.split(b"\0") if path}


def semgrep_test(args: argparse.Namespace) -> None:
    """Fail unless every Semgrep rule is proven by a passing rule test."""
    try:
        from ruamel.yaml import YAML
    except ImportError as error:
        raise SystemExit(
            f"semgrep-test: cannot import {error.name}, a Semgrep dependency: {error}"
        ) from error

    problems: list[str] = []
    # Semgrep recurses into both directories; this script pairs files by stem
    # in each one directory only, so anything nested or foreign is refused.
    # Dot-prefixed names (a Finder .DS_Store) are skipped, as Semgrep's own
    # config and target selection skips them.
    rule_files: dict[str, Path] = {}
    try:
        rule_paths = sorted(SEMGREP_RULES.iterdir())
    except OSError as error:
        cause = " ".join(str(error).splitlines())
        raise SystemExit(
            f"semgrep-test: cannot read {SEMGREP_RULES.relative_to(ROOT)}: {cause}"
        ) from error
    for path in rule_paths:
        if path.name.startswith("."):
            continue
        if path.is_dir() or path.suffix != ".yml":
            problems.append(
                f"{path.relative_to(ROOT)}: only .yml rule files belong here"
            )
        else:
            rule_files[path.stem] = path
    fixtures: dict[str, list[Path]] = {}
    try:
        fixture_paths = sorted(SEMGREP_FIXTURES.iterdir())
    except OSError as error:
        cause = " ".join(str(error).splitlines())
        raise SystemExit(
            f"semgrep-test: cannot read {SEMGREP_FIXTURES.relative_to(ROOT)}: {cause}"
        ) from error
    for path in fixture_paths:
        if path.name.startswith("."):
            continue
        if path.is_dir():
            problems.append(f"{path.relative_to(ROOT)}: subdirectories are not paired")
        else:
            fixtures.setdefault(path.stem, []).append(path)
    try:
        go_files = git_go_files(
            "--cached", "--others", "--exclude-standard", "--deduplicate"
        )
        deleted_files = git_go_files("--deleted")
    except subprocess.CalledProcessError as error:
        problems.append(
            f"semgrep-test: {' '.join(error.cmd)}: exit status {error.returncode}: "
            f"{os.fsdecode(error.stderr).strip()}"
        )
    except OSError as error:
        problems.append(f"semgrep-test: git ls-files: {error}")
    else:
        check_go_headers(sorted(go_files - deleted_files), problems)
    with tempfile.TemporaryDirectory(prefix="go-header-") as temporary:
        headerless = Path(temporary) / "headerless.go"
        headed = Path(temporary) / "headed.go"
        headerless.write_text("package fixture\n", encoding="utf-8")
        headed.write_text(GO_MIT_HEADER + "package fixture\n", encoding="utf-8")
        header_problems: list[str] = []
        check_go_headers([headerless, headed], header_problems)
        if header_problems != [f"{headerless}: missing MIT header"]:
            problems.append(
                "Go MIT header self-test: expected only the headerless file to fail: "
                f"{header_problems!r}"
            )
    for stem, paths in fixtures.items():
        if stem not in rule_files:
            problems.append(f"{paths[0].relative_to(ROOT)}: no rule file {stem}.yml")
        if len(paths) > 1:
            problems.append(f"fixture stem {stem}: more than one fixture: {paths}")

    rules_by_file = {}
    invalid_configs: set[Path] = set()
    for stem, path in rule_files.items():
        try:
            content = path.read_text(encoding="utf-8")
            yaml = YAML(typ="safe")
            try:
                document = yaml.load(content)
            except Exception as error:
                # YAML constructors can raise errors outside the parser's hierarchy.
                raise ValueError(f"{type(error).__name__}: {error}") from error
            if not isinstance(document, dict):
                raise ValueError("expected a mapping document")
            if "rules" not in document:
                raise ValueError("missing rules list")
            rules = document["rules"]
            if not isinstance(rules, list):
                raise ValueError("rules must be a list")
            for index, rule in enumerate(rules):
                if not isinstance(rule, dict):
                    raise ValueError(f"rules[{index}] must be a mapping")
                if "id" not in rule or not isinstance(rule["id"], str):
                    raise ValueError(f"rules[{index}] must have a string id")
                if "paths" in rule and not isinstance(rule["paths"], dict):
                    raise ValueError(f"rules[{index}].paths must be a mapping")
            rules_by_file[stem] = rules
        except OSError as error:
            invalid_configs.add(path.resolve())
            config_file = str(path.relative_to(ROOT))
            cause = " ".join(str(error).splitlines())
            problems.append(f"{config_file}: cannot read: {cause}")
            if stem not in fixtures:
                problems.append(f"{config_file}: rule file has no fixture")
        except ValueError as error:
            invalid_configs.add(path.resolve())
            config_file = str(path.relative_to(ROOT))
            errors = semgrep_config_errors(args.semgrep, config_file)
            if errors:
                problems.extend(f"{config_file}: {error}" for error in errors)
            else:
                cause = " ".join(str(error).splitlines())
                problems.append(f"{config_file}: {cause}")
            if stem not in fixtures:
                problems.append(f"{config_file}: rule file has no fixture")

    # Keep invalid files out of test mode so other checks still finish.
    configs = [(SEMGREP_RULES, SEMGREP_FIXTURES)]
    if invalid_configs:
        configs = []
        for stem, path in rule_files.items():
            if path.resolve() in invalid_configs:
                continue
            if stem not in fixtures:
                problems.append(f"{path.relative_to(ROOT)}: rule file has no fixture")
            elif len(fixtures[stem]) == 1:
                configs.append((path, fixtures[stem][0]))
            else:
                problems.append(
                    f"{path.relative_to(ROOT)}: not tested: more than one fixture"
                )
    report = {"config_missing_tests": [], "config_with_errors": [], "results": {}}
    for config, target in configs:
        # Exit 1 means failing checks, which the JSON reports per rule.
        try:
            tested = semgrep_json(
                args.semgrep,
                (0, 1),
                "--test",
                "--config",
                str(config.relative_to(ROOT)),
                str(target),
            )
        except SystemExit as error:
            problems.append(str(error))
            continue
        report["config_missing_tests"].extend(tested["config_missing_tests"])
        report["config_with_errors"].extend(tested["config_with_errors"])
        report["results"].update(tested["results"])
    for config_file in report["config_missing_tests"]:
        problems.append(f"{config_file}: rule file has no fixture")
    for entry in report["config_with_errors"]:
        config_file = entry["filename"]
        invalid_configs.add((ROOT / config_file).resolve())
        problem = f"{config_file}: rule file has errors"
        errors = semgrep_config_errors(args.semgrep, config_file)
        if errors:
            problems.append(problem)
            problems.extend(f"{config_file}: {error}" for error in errors)
        else:
            traceback = entry.get("error")
            if not isinstance(traceback, str):
                traceback = f"Semgrep error: unexpected entry {traceback!r}"
            problems.append(
                f"{problem}; the rescan reproduced none; semgrep --test said:\n"
                f"{traceback}"
            )
    engine_error_rules: set[tuple[Path, str]] = set()
    for config_file, result in report["results"].items():
        config_path = (ROOT / config_file).resolve()
        reported_errors: set[str] = set()
        for rule_id, check in result["checks"].items():
            errors = check["errors"]
            if not isinstance(errors, list):
                problems.extend(
                    f"{config_file}: rule {rule_id}: {error}"
                    for error in format_semgrep_errors(errors)
                )
                engine_error_rules.add((config_path, rule_id))
                continue
            # Semgrep copies the config's errors into every check's result.
            for error in errors:
                error_id = error.get("rule_id") if isinstance(error, dict) else None
                if isinstance(error_id, str) and error_id:
                    engine_error_rules.add((config_path, error_id))
                problem = f"{config_file}: {format_semgrep_error(error)}"
                if problem not in reported_errors:
                    problems.append(problem)
                    reported_errors.add(problem)
            if check["passed"] or (config_path, rule_id) in engine_error_rules:
                continue
            lines = {
                Path(fixture).name: match for fixture, match in check["matches"].items()
            }
            if not errors or any(
                match["expected_lines"] != match["reported_lines"]
                for match in lines.values()
            ):
                problems.append(
                    f"{config_file}: rule {rule_id} failed its fixture: {lines}"
                )

    rules_by_file = {
        stem: rules
        for stem, rules in rules_by_file.items()
        if rule_files[stem].resolve() not in invalid_configs
    }
    for stem, rules in rules_by_file.items():
        if stem not in fixtures:
            continue
        rule_file = rule_files[stem]
        annotated: dict[str, set[str]] = {"ruleid": set(), "ok": set()}
        try:
            for fixture in fixtures[stem]:
                for line in fixture.read_text(encoding="utf-8").splitlines():
                    found = SEMGREP_ANNOTATION.search(line)
                    if found:
                        for rule_id in (
                            found.group(2)
                            .replace("-->", "")
                            .replace("*)", "")
                            .split(",")
                        ):
                            annotated[found.group(1)].add(rule_id.strip())
        except (OSError, UnicodeDecodeError) as error:
            cause = " ".join(str(error).splitlines())
            problems.append(f"{fixture.relative_to(ROOT)}: cannot read: {cause}")
            continue
        for rule in rules:
            for kind in ("ruleid", "ok"):
                if rule["id"] not in annotated[kind]:
                    problems.append(
                        f"{rule_file.relative_to(ROOT)}: rule {rule['id']} has no "
                        f"{kind}: case in its fixture"
                    )

    # semgrep --test ignores paths.include and .semgrepignore, so the reach of
    # each include rule without engine errors is checked by a real scan of
    # the tree with that rule alone.
    with tempfile.TemporaryDirectory(prefix="semgrep-reach-") as temporary:
        for stem, rules in rules_by_file.items():
            rule_file = rule_files[stem]
            rule_path = rule_file.resolve()
            for rule in rules:
                if "include" not in rule.get("paths", {}):
                    continue
                rule_id = rule["id"]
                if (rule_path, rule_id) in engine_error_rules:
                    continue
                prefix = f"{rule_file.relative_to(ROOT)}: rule {rule_id}"
                config = Path(temporary) / "rule.yml"
                with config.open("w", encoding="utf-8") as probe:
                    YAML(typ="safe").dump({"rules": [rule]}, probe)
                try:
                    # A rule timeout is a gate error; disable it to avoid false failures on slow machines.
                    scan = semgrep_json(
                        args.semgrep,
                        (0,),
                        "--config",
                        str(config),
                        "--timeout",
                        "0",
                        ".",
                    )
                except SystemExit as error:
                    problems.append(f"{prefix}: {error}")
                    continue
                problems.extend(
                    f"{prefix}: {error}"
                    for error in format_semgrep_errors(scan.get("errors"))
                )
                if not scan["paths"]["scanned"]:
                    problems.append(
                        f"{prefix} scans no file; check its paths.include "
                        "(an include-only rule over "
                        "*_test.go also needs .semgrepignore to exist)"
                    )

    if problems:
        raise SystemExit("\n".join(problems))


def semgrep_config_errors(semgrep: str, config_file: str) -> list[str]:
    try:
        scan = semgrep_json(
            semgrep, (0,), "--config", config_file, "--timeout", "0", "."
        )
    except SystemExit as error:
        return [" ".join(str(error).splitlines())]
    return format_semgrep_errors(scan.get("errors"))


def format_semgrep_errors(errors: object) -> list[str]:
    if not isinstance(errors, list):
        return [f"Semgrep: expected an errors list, got {errors!r}"]
    return [format_semgrep_error(error) for error in errors]


def format_semgrep_error(error: object) -> str:
    unexpected = f"Semgrep error: unexpected entry {error!r}"
    if not isinstance(error, dict):
        return unexpected

    kind = error.get("type")
    positions = error.get("spans", [])
    if isinstance(kind, list) and kind:
        kind = kind[0]

    level = error.get("level")
    if not isinstance(kind, str) or not isinstance(level, str):
        return unexpected
    path, rule, message, long_msg, short_msg = (
        error.get(key)
        for key in ("path", "rule_id", "message", "long_msg", "short_msg")
    )
    if any(
        value is not None and not isinstance(value, str)
        for value in (path, rule, message, long_msg, short_msg)
    ):
        return unexpected
    if not isinstance(positions, list):
        return unexpected

    locations = []
    for position in positions:
        try:
            file = position["file"]
            start = position["start"]["line"]
            end = position["end"]["line"]
        except (KeyError, TypeError):
            return unexpected
        if not isinstance(file, str) or type(start) is not int or type(end) is not int:
            return unexpected
        lines = f"{start}-{end}" if start != end else str(start)
        locations.append(f"{file}:{lines}")
    if not positions and path:
        locations.append(path)
    if rule:
        locations.append(f"rule {rule}")
    parts = [f"Semgrep {level}: {kind}", *dict.fromkeys(locations)]
    cause = message or long_msg or short_msg
    if cause:
        parts.append(" ".join(line.strip() for line in cause.splitlines()))
    return ": ".join(parts)


def semgrep_json(
    semgrep: str, accepted: tuple[int, ...], *arguments: str
) -> dict[str, object]:
    # pysemgrep reads fixtures with the locale encoding; UTF-8 mode keeps a
    # Windows code page from failing on the invisible-character fixture bytes.
    try:
        completed = subprocess.run(
            [semgrep, "--metrics=off", "--json", *arguments],
            cwd=ROOT,
            text=True,
            encoding="utf-8",
            env={**os.environ, "PYTHONUTF8": "1"},
            capture_output=True,
        )
    except OSError as error:
        cause = " ".join(str(error).splitlines())
        raise SystemExit(f"semgrep: cannot run {semgrep}: {cause}") from error
    try:
        report = json.loads(completed.stdout)
    except json.JSONDecodeError as error:
        if completed.returncode in accepted:
            raise SystemExit(
                f"semgrep {' '.join(arguments)} printed no JSON "
                f"(exit {completed.returncode}):\n{completed.stderr[-2000:]}"
            ) from error
        report = None
    if completed.returncode not in accepted:
        errors = report.get("errors") if isinstance(report, dict) else None
        detail = completed.stderr[-2000:]
        if isinstance(errors, list) and errors:
            detail = "\n".join(format_semgrep_errors(errors))
        raise SystemExit(
            f"semgrep {' '.join(arguments)} exited {completed.returncode}, "
            f"want one of {accepted}:\n{detail}"
        )
    return report


def build(args: argparse.Namespace) -> None:
    version, commit = build_info()
    targets = TARGETS if args.all_targets else [(host_goos(), host_goarch())]
    for goos, goarch in targets:
        output = output_path(goos, goarch, args.all_targets)
        output.parent.mkdir(parents=True, exist_ok=True)
        environment = os.environ.copy()
        environment.update({"CGO_ENABLED": "0", "GOOS": goos, "GOARCH": goarch})
        ldflags = (
            "-s -w -X github.com/palchukovsky/just-mcp-work/internal/version.Version="
            + version
            + " -X github.com/palchukovsky/just-mcp-work/internal/version.Commit="
            + commit
        )
        run(
            [
                "go",
                "build",
                "-trimpath",
                "-ldflags",
                ldflags,
                "-o",
                str(output),
                "./cmd/just-mcp-work",
            ],
            env=environment,
        )


def package(_: argparse.Namespace) -> None:
    dist = ROOT / "dist"
    archives: list[Path] = []
    for goos, goarch in TARGETS:
        staged = output_path(goos, goarch, True)
        if not staged.exists():
            raise SystemExit(f"missing build output: {staged}")
        stem = f"just-mcp-work_{goos}_{goarch}"
        archive = dist / (f"{stem}.zip" if goos == "windows" else f"{stem}.tar.gz")
        if goos == "windows":
            with zipfile.ZipFile(archive, "w", zipfile.ZIP_DEFLATED) as bundle:
                bundle.write(staged, arcname="just-mcp-work.exe")
        else:
            with tarfile.open(archive, "w:gz") as bundle:
                bundle.add(staged, arcname="just-mcp-work")
        archives.append(archive)
    checksums = [f"{sha256(path)}  {path.name}" for path in sorted(archives)]
    (dist / "checksums.txt").write_text("\n".join(checksums) + "\n", encoding="utf-8")


def smoke(_: argparse.Namespace) -> None:
    if shutil.which("just") is None:
        print("smoke: skipped (just is not installed)")
        return
    with (
        tempfile.TemporaryDirectory(prefix="just-mcp-work-smoke-") as temporary,
        tempfile.TemporaryDirectory(prefix="just-mcp-work-smoke-bin-") as binary_home,
        tempfile.TemporaryDirectory(prefix="just-mcp-work-smoke-home-") as user_home,
    ):
        root = Path(temporary)
        (root / "justfile").write_text(
            "hello:\n    @echo hello\nlong:\n    @go run wait.go\n_hidden:\n    @echo hidden\n",
            encoding="utf-8",
        )
        (root / "wait.go").write_text(
            'package main\n\nimport "time"\n\nfunc main() { time.Sleep(10 * time.Second) }\n',
            encoding="utf-8",
        )
        # The workspace needs the runner policy that init writes: without it serve
        # refuses to start. The binary is built once and used for both commands,
        # because the managed MCP entries record the path of the executable that wrote
        # them and serve verifies that record at startup. It is built outside the
        # workspace so the smoke project keeps holding nothing but the justfile.
        binary = Path(binary_home) / BINARY
        run(["go", "build", "-o", str(binary), "./cmd/just-mcp-work"])
        subprocess.run(
            [
                str(binary),
                "init",
                "--dir",
                str(root),
                "--beta-test=false",
                "--agents",
                "claude",
                "--claude-permissions",
                "no",
                "--shell",
                "enabled",
                "--runner-mode",
                "just=all",
                "--exclude-mode",
                "none",
            ],
            cwd=ROOT,
            check=True,
            text=True,
            input="\n" * 8,
        )
        # serve keeps its run logs in the user's home, so the smoke gets one of its
        # own. Go keeps its caches there too, and those have to stay reachable.
        environment = os.environ | {"HOME": user_home, "LOCALAPPDATA": user_home}
        for name in ("GOPATH", "GOMODCACHE", "GOCACHE"):
            environment[name] = subprocess.run(
                ["go", "env", name], check=True, text=True, capture_output=True
            ).stdout.strip()
        process = subprocess.Popen(
            [str(binary), "serve", "--root", str(root)],
            cwd=ROOT,
            env=environment,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            bufsize=1,
        )
        try:
            responses: queue.Queue[str] = queue.Queue()
            threading.Thread(
                target=drain_stdout, args=(process, responses), daemon=True
            ).start()
            request(
                process,
                responses,
                1,
                "initialize",
                {
                    "protocolVersion": "2025-11-25",
                    "capabilities": {},
                    "clientInfo": {"name": "smoke", "version": "dev"},
                },
            )
            send(process, {"jsonrpc": "2.0", "method": "notifications/initialized"})
            tools = request(process, responses, 2, "tools/list", {})
            tools_by_name = {tool["name"]: tool for tool in tools["result"]["tools"]}
            expected_tools = {
                "list_projects",
                "list_tasks",
                "run_task",
                "start_task",
                "define_shell_block",
                "run_shell_command",
                "start_shell_command",
                "get_run",
                "get_run_logs",
                "search_run_logs",
                "get_run_status",
                "wait_run",
                "stop_run",
                "list_runs",
                "version_status",
            }
            if missing := expected_tools - tools_by_name.keys():
                raise RuntimeError(
                    f"server did not expose the expected tools: {missing!r}"
                )
            assert_input_schema(
                tools_by_name["run_shell_command"],
                properties={"command", "block_id", "working_directory"},
                required=set(),
            )
            assert_input_schema(
                tools_by_name["start_task"],
                properties={"project_path", "task_id", "arguments"},
                required={"project_path", "task_id"},
            )
            assert_input_schema(
                tools_by_name["search_run_logs"],
                properties={
                    "run_id",
                    "query",
                    "regex",
                    "stream",
                    "offset",
                    "max_matches",
                    "context_lines",
                },
                required={"run_id"},
            )
            assert_input_schema(
                tools_by_name["get_run_status"],
                properties={"run_id", "tail_bytes"},
                required={"run_id"},
            )
            assert_input_schema(
                tools_by_name["wait_run"],
                properties={"run_id", "max_wait_ms", "tail_bytes"},
                required={"run_id"},
            )
            assert_input_schema(
                tools_by_name["list_tasks"],
                properties={
                    "project_path",
                    "runner",
                    "names",
                    "name_prefix",
                    "query",
                    "visibility",
                    "detail",
                    "include_stats",
                    "include_metadata",
                    "limit",
                    "cursor",
                },
                required={"project_path"},
            )
            assert_input_schema(
                tools_by_name["list_runs"],
                properties={"status", "project_path", "task_id", "limit", "cursor"},
                required=set(),
            )
            assert_input_schema(
                tools_by_name["version_status"],
                properties=set(),
                required=set(),
            )

            projects = call_tool(process, responses, 3, "list_projects", {})
            project_path = projects["projects"][0]["rel_path"]
            tasks = call_tool(
                process, responses, 4, "list_tasks", {"project_path": project_path}
            )
            if not tasks["tasks"]:
                raise RuntimeError(
                    f"server returned no tasks: projects={projects!r} tasks={tasks!r}"
                )
            task_id = next(
                task["task_id"]
                for task in tasks["tasks"]
                if task["task_id"] == "just:hello"
            )
            selected = call_tool(
                process,
                responses,
                5,
                "list_tasks",
                {
                    "project_path": project_path,
                    "names": ["hello", "absent"],
                    "detail": "compact",
                },
            )
            if [task["task_id"] for task in selected["tasks"]] != [task_id]:
                raise RuntimeError(f"exact task selection changed: {selected!r}")
            if "metadata" in selected["tasks"][0] or "stats" in selected["tasks"][0]:
                raise RuntimeError(f"compact task listing is not compact: {selected!r}")
            if selected["applied_filter"]["unknown_names"] != ["absent"]:
                raise RuntimeError(f"unknown task name is not reported: {selected!r}")
            public = call_tool(
                process,
                responses,
                6,
                "list_tasks",
                {
                    "project_path": project_path,
                    "visibility": "public",
                    "detail": "compact",
                },
            )
            public_names = {task["name"] for task in public["tasks"]}
            if "hello" not in public_names or "_hidden" in public_names:
                raise RuntimeError(f"public task listing changed: {public!r}")
            receipt = call_tool(
                process,
                responses,
                7,
                "run_task",
                {"project_path": project_path, "task_id": task_id, "arguments": []},
            )
            if receipt["status"] != "ok" or "hello" in json.dumps(receipt):
                raise RuntimeError(
                    f"task receipt was not compact and successful: {receipt!r}"
                )
            task_logs = call_tool(
                process,
                responses,
                8,
                "get_run_logs",
                {
                    "run_id": receipt["run_id"],
                    "stream": "stdout",
                    "offset": 0,
                    "limit": 64,
                },
            )
            if task_logs["data"] != "hello\n":
                raise RuntimeError(f"unexpected task output: {task_logs['data']!r}")
            search = call_tool(
                process,
                responses,
                9,
                "search_run_logs",
                {"run_id": receipt["run_id"], "query": "hello", "stream": "stdout"},
            )
            streams = search.get("streams")
            if not isinstance(streams, list) or len(streams) != 1:
                raise RuntimeError(f"unexpected search result: {search!r}")
            matches = streams[0].get("matches")
            if not isinstance(matches, list) or len(matches) != 1:
                raise RuntimeError(f"search did not find task output: {search!r}")
            match = matches[0]
            if (
                not isinstance(match, dict)
                or not isinstance(match.get("offset"), int)
                or not isinstance(match.get("text"), str)
            ):
                raise RuntimeError(f"search returned an invalid match: {search!r}")
            logs = call_tool(
                process,
                responses,
                10,
                "get_run_logs",
                {
                    "run_id": receipt["run_id"],
                    "stream": "stdout",
                    "offset": match["offset"],
                    "limit": 64,
                },
            )
            if not logs["data"].startswith(match["text"]):
                raise RuntimeError(
                    f"search offset did not page from the matched line: search={search!r} logs={logs!r}"
                )

            shell_marker = "just-mcp-work-shell-smoke"
            shell_receipt = call_tool(
                process,
                responses,
                11,
                "run_shell_command",
                {"command": "echo " + shell_marker, "working_directory": "."},
            )
            if (
                shell_receipt["status"] != "ok"
                or shell_receipt.get("stdout_tail", "").strip() != shell_marker
            ):
                raise RuntimeError(
                    f"shell receipt does not carry its short output: {shell_receipt!r}"
                )
            shell_logs = call_tool(
                process,
                responses,
                12,
                "get_run_logs",
                {
                    "run_id": shell_receipt["run_id"],
                    "stream": "stdout",
                    "offset": 0,
                    "limit": 64,
                },
            )
            if shell_logs["data"].strip() != shell_marker:
                raise RuntimeError(f"unexpected shell output: {shell_logs['data']!r}")

            block_marker = "just-mcp-work-shell-block-smoke"
            defined_block = call_tool(
                process,
                responses,
                13,
                "define_shell_block",
                {"command": "echo " + block_marker, "working_directory": "."},
            )
            block_id = defined_block.get("block_id")
            if not isinstance(block_id, str) or not block_id:
                raise RuntimeError(
                    f"define_shell_block did not return a block ID: {defined_block!r}"
                )
            block_receipt = call_tool(
                process,
                responses,
                14,
                "run_shell_command",
                {"block_id": block_id},
            )
            if (
                block_receipt["status"] != "ok"
                or block_receipt.get("stdout_tail", "").strip() != block_marker
            ):
                raise RuntimeError(
                    f"shell block receipt does not carry its short output: {block_receipt!r}"
                )
            block_logs = call_tool(
                process,
                responses,
                15,
                "get_run_logs",
                {
                    "run_id": block_receipt["run_id"],
                    "stream": "stdout",
                    "offset": 0,
                    "limit": 64,
                },
            )
            if block_logs["data"].strip() != block_marker:
                raise RuntimeError(
                    f"unexpected shell block output: {block_logs['data']!r}"
                )
            conflicting_selector = request(
                process,
                responses,
                16,
                "tools/call",
                {
                    "name": "run_shell_command",
                    "arguments": {
                        "command": "echo " + block_marker,
                        "block_id": block_id,
                    },
                },
            )
            assert_tool_error_message(
                "conflicting shell command selectors",
                conflicting_selector,
                "command and block_id must not be combined; "
                "use one shell command selector per request",
            )
            stale_block_id = "stale-shell-block"
            unknown_block = request(
                process,
                responses,
                17,
                "tools/call",
                {
                    "name": "run_shell_command",
                    "arguments": {"block_id": stale_block_id},
                },
            )
            assert_tool_error_message(
                "unknown shell block",
                unknown_block,
                f'unknown block_id "{stale_block_id}"; shell blocks live only for one '
                "server session, so define the block again",
            )

            long_task_id = next(
                task["task_id"]
                for task in tasks["tasks"]
                if task["task_id"] == "just:long"
            )
            started = call_tool(
                process,
                responses,
                18,
                "start_task",
                {
                    "project_path": project_path,
                    "task_id": long_task_id,
                    "arguments": [],
                },
            )
            if started["status"] != "running" or not started.get("run_id"):
                raise RuntimeError(
                    f"long task was not started asynchronously: {started!r}"
                )
            run_id = started["run_id"]
            assert isinstance(run_id, str)
            status = call_tool(
                process,
                responses,
                19,
                "get_run_status",
                {"run_id": run_id, "tail_bytes": 0},
            )
            if (
                status["status"] != "running"
                or status.get("stdout_tail")
                or status.get("stderr_tail")
            ):
                raise RuntimeError(f"non-blocking zero-tail status changed: {status!r}")
            waiting = call_tool(
                process,
                responses,
                20,
                "wait_run",
                {"run_id": run_id, "max_wait_ms": 0, "tail_bytes": 0},
            )
            if waiting["status"] != "running":
                raise RuntimeError(f"zero-wait run unexpectedly completed: {waiting!r}")
            listed = call_tool(
                process,
                responses,
                21,
                "list_runs",
                {"status": ["running"], "task_id": long_task_id},
            )
            if not any(entry["run_id"] == run_id for entry in listed["runs"]):
                raise RuntimeError(f"running task is absent from list_runs: {listed!r}")
            stopped = call_tool(
                process,
                responses,
                22,
                "stop_run",
                {"run_id": run_id, "tail_bytes": 0},
            )
            if stopped["status"] != "cancelled":
                raise RuntimeError(f"stop_run did not finish the task: {stopped!r}")

            shell_started = call_tool(
                process,
                responses,
                23,
                "start_shell_command",
                {"command": "echo " + shell_marker, "working_directory": "."},
            )
            if not shell_started.get("run_id"):
                raise RuntimeError(
                    f"start_shell_command did not return a run: {shell_started!r}"
                )

            version_status = call_tool(process, responses, 24, "version_status", {})
            assert_typed_fields(
                "version_status",
                version_status,
                {"current_version": str, "update_available": bool, "message": str},
            )
        finally:
            process.terminate()
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=10)


def assert_input_schema(
    tool: dict[str, object], *, properties: set[str], required: set[str]
) -> None:
    schema = tool.get("inputSchema")
    if not isinstance(schema, dict) or schema.get("type") != "object":
        raise RuntimeError(f"{tool['name']} has an invalid input schema: {schema!r}")
    actual_properties = schema.get("properties", {})
    if not isinstance(actual_properties, dict) or properties - actual_properties.keys():
        raise RuntimeError(
            f"{tool['name']} input properties changed: {actual_properties!r}"
        )
    actual_required = schema.get("required", [])
    if not isinstance(actual_required, list) or set(actual_required) != required:
        raise RuntimeError(
            f"{tool['name']} required inputs changed: {actual_required!r}"
        )


def assert_typed_fields(
    name: str, payload: dict[str, object], fields: dict[str, type]
) -> None:
    invalid = {
        field: payload.get(field)
        for field, expected_type in fields.items()
        if not isinstance(payload.get(field), expected_type)
    }
    if invalid:
        raise RuntimeError(f"{name} response fields changed: {invalid!r}")


def assert_tool_error_message(
    name: str,
    response: dict[str, object],
    expected: str,
) -> None:
    result = response.get("result")
    if not isinstance(result, dict) or result.get("isError") is not True:
        raise RuntimeError(f"{name} did not return a tool error: {response!r}")
    content = result.get("content")
    if (
        not isinstance(content, list)
        or not content
        or not isinstance(content[0], dict)
        or content[0].get("text") != expected
    ):
        raise RuntimeError(f"{name} message changed: {response!r}")


def call_tool(
    process: subprocess.Popen[str],
    responses: queue.Queue[str],
    request_id: int,
    name: str,
    arguments: dict[str, object],
) -> dict[str, object]:
    return structured(
        request(
            process,
            responses,
            request_id,
            "tools/call",
            {"name": name, "arguments": arguments},
        )
    )


def release(args: argparse.Namespace) -> None:
    if args.kind not in {"patch", "minor", "major"}:
        raise SystemExit("release kind must be patch, minor, or major")
    ensure_clean_worktree()
    version = next_version(args.kind)
    if args.dry_run:
        run(
            [
                "gh",
                "workflow",
                "run",
                "release.yml",
                "--ref",
                current_branch(),
                "-f",
                "dry_run=true",
                "-f",
                "version=" + version,
            ],
        )
        print(f"release: started dry-run pipeline for {version}")
        return
    run(["git", "tag", version])
    run(["git", "push", "origin", version])
    print(f"release: pushed tag {version}; the release pipeline will build artifacts")


def ensure_clean_worktree() -> None:
    completed = subprocess.run(
        ["git", "status", "--porcelain"],
        cwd=ROOT,
        text=True,
        capture_output=True,
        check=True,
    )
    if completed.stdout:
        raise SystemExit("release requires a clean worktree")


def current_branch() -> str:
    completed = subprocess.run(
        ["git", "branch", "--show-current"],
        cwd=ROOT,
        text=True,
        capture_output=True,
        check=True,
    )
    branch = completed.stdout.strip()
    if not branch:
        raise SystemExit("release-dry requires a named branch")
    return branch


def run_binary(args: argparse.Namespace) -> None:
    binary = output_path(host_goos(), host_goarch(), False)
    if not binary.exists():
        raise SystemExit("build the binary first with: just build")
    run([str(binary), *args.command])


def request(
    process: subprocess.Popen[str],
    responses: queue.Queue[str],
    request_id: int,
    method: str,
    params: dict[str, object],
) -> dict[str, object]:
    send(
        process,
        {"jsonrpc": "2.0", "id": request_id, "method": method, "params": params},
    )
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        try:
            line = responses.get(timeout=min(0.2, deadline - time.monotonic()))
        except queue.Empty:
            if process.poll() is not None:
                raise RuntimeError("server exited during smoke test")
            continue
        message = json.loads(line)
        if message.get("id") == request_id:
            return message
    raise RuntimeError(f"timed out waiting for {method}")


def drain_stdout(process: subprocess.Popen[str], responses: queue.Queue[str]) -> None:
    assert process.stdout is not None
    for line in process.stdout:
        responses.put(line)


def send(process: subprocess.Popen[str], message: dict[str, object]) -> None:
    assert process.stdin is not None
    process.stdin.write(json.dumps(message) + "\n")
    process.stdin.flush()


def structured(response: dict[str, object]) -> dict[str, object]:
    result = response["result"]
    assert isinstance(result, dict)
    content = result["structuredContent"]
    if isinstance(content, str):
        return json.loads(content)
    assert isinstance(content, dict)
    return content


def build_info() -> tuple[str, str]:
    version = os.environ.get("JMW_VERSION", "dev")
    completed = subprocess.run(
        ["git", "rev-parse", "--short", "HEAD"],
        cwd=ROOT,
        text=True,
        capture_output=True,
    )
    return version, completed.stdout.strip() if completed.returncode == 0 else "none"


def next_version(kind: str) -> str:
    completed = subprocess.run(
        ["git", "tag", "--list", "v*", "--sort=-version:refname"],
        cwd=ROOT,
        text=True,
        capture_output=True,
        check=True,
    )
    latest = (
        completed.stdout.splitlines()[0] if completed.stdout.splitlines() else "v0.0.0"
    )
    try:
        major, minor, patch = (
            int(component) for component in latest.removeprefix("v").split(".")
        )
    except ValueError as error:
        raise SystemExit(
            f"latest version tag is not vMAJOR.MINOR.PATCH: {latest}"
        ) from error
    if kind == "major":
        major, minor, patch = major + 1, 0, 0
    elif kind == "minor":
        minor, patch = minor + 1, 0
    else:
        patch += 1
    return f"v{major}.{minor}.{patch}"


def output_path(goos: str, goarch: str, all_targets: bool) -> Path:
    if all_targets:
        name = "just-mcp-work.exe" if goos == "windows" else "just-mcp-work"
        return ROOT / "dist" / "build" / f"{goos}_{goarch}" / name
    return ROOT / "bin" / BINARY


def host_goos() -> str:
    return {"Darwin": "darwin", "Linux": "linux", "Windows": "windows"}[
        platform.system()
    ]


def host_goarch() -> str:
    machine = platform.machine().lower()
    return {"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[
        machine
    ]


def sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("ensure-venv").set_defaults(func=ensure_venv)
    commands.add_parser("gofmt-check").set_defaults(func=gofmt_check)
    scan_parser = commands.add_parser("semgrep-scan")
    scan_parser.add_argument("semgrep")
    scan_parser.set_defaults(func=semgrep_scan)
    semgrep_parser = commands.add_parser("semgrep-test")
    semgrep_parser.add_argument("semgrep")
    semgrep_parser.set_defaults(func=semgrep_test)
    build_parser = commands.add_parser("build")
    build_parser.add_argument("--all-targets", action="store_true")
    build_parser.set_defaults(func=build)
    commands.add_parser("package").set_defaults(func=package)
    commands.add_parser("smoke").set_defaults(func=smoke)
    release_parser = commands.add_parser("release")
    release_parser.add_argument("kind")
    release_parser.add_argument("--dry-run", action="store_true")
    release_parser.set_defaults(func=release)
    run_parser = commands.add_parser("run")
    run_parser.add_argument("command", nargs=argparse.REMAINDER)
    run_parser.set_defaults(func=run_binary)
    return parser.parse_args()


if __name__ == "__main__":
    parsed = parse_args()
    parsed.func(parsed)
