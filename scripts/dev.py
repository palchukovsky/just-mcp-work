#!/usr/bin/env python3
"""Cross-platform development, build, package, release, and smoke helpers."""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import platform
import queue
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
        process = subprocess.Popen(
            [str(binary), "serve", "--root", str(root)],
            cwd=ROOT,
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
            if not receipt["ok"] or "hello" in json.dumps(receipt):
                raise RuntimeError("task receipt was not compact and successful")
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
            if not shell_receipt["ok"] or shell_marker in json.dumps(shell_receipt):
                raise RuntimeError("shell receipt was not compact and successful")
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
            if not block_receipt["ok"] or block_marker in json.dumps(block_receipt):
                raise RuntimeError("shell block receipt was not compact and successful")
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
            if stopped["status"] != "cancelled" or not stopped.get("completed"):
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
