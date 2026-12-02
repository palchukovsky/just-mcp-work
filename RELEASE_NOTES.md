<!-- release-version: v1.0.0 -->
<!-- markdownlint-disable MD041 -->

Give a coding agent access to the build and test commands you choose for each
workspace. The agent can find a task, run it locally, and follow a long build
without putting the entire log in its context.

- Per-runner permissions for Go, Just, Make, CMake, Docker and coding-agent
  CLIs, plus a separate switch for ad-hoc shell commands.
- Task discovery across nested projects and linked Git worktrees, with filters
  for runner, name and visibility.
- Background runs with cancellation, deadlines, short output tails and
  searchable logs.
- Optional per-run write scopes on macOS, with scoped launches refused where
  the boundary cannot be enforced.
- A local stdio container with Just and GNU Make for running tasks in a
  mounted workspace.

### Breaking changes

- Older workspace policies need an explicit shell choice. Run
  `just-mcp-work init --keep-recorded --shell enabled` to keep shell tools,
  or use `--shell disabled` to remove them. Preserve your existing client
  selection and configuration flags when rerunning `init`.
- Just recipes require Just 1.39.0 or later. Upgrade Just on hosts that use
  this runner.
- The safe modes for Just, Make, CMake and Docker reject caller arguments.
  Select `all` for an individual runner during `init` if your workflow needs
  its broader command surface.
- Compose discovery requires a regular project `.env` file when one is present.
  If it links outside the project, move the file inside the project directory
  and update the link.
