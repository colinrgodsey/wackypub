# Container sandbox for coding agents

A persistent, per-agent Docker container that `run_command`'s `bash` tool can be pointed
at instead of the real host shell - the agent gets a working, writable Linux environment
with no visibility into the host filesystem outside three deliberately bind-mounted
directories.

## The pieces

| File | Role |
|---|---|
| `Dockerfile` | Runtime image: Ubuntu + common build tooling (git, Go, Node, Python), plus a non-root `agent` user built with the **calling host user's** UID/GID so files created in a mount keep correct ownership on the host. |
| `build.sh` | Builds the image, capturing `id -u`/`id -g` as build args. Run as the real user - not under `sudo` - or the UID/GID baked into the image will be root's. |
| `agent-sandbox.sh <workspace-path>` | Creates (or replaces) one persistent, detached container for the agent folder at `<workspace-path>`, with `--restart unless-stopped` so it survives host reboots. |
| `bashc` | The `run_command` entry point: `docker exec`s into the already-running sandbox for the agent folder it's invoked from (CWD), running whatever args it's given as `/bin/bash "$@"`. |

## Setup, once per agent

```bash
# 1. Build the image once per host (not once per agent)
./build.sh

# 2. Start the sandbox for one agent's workspace directory
./agent-sandbox.sh /path/to/<ws_dir>/<agent_id>

# 3. Point the agent's tools/bash at the wrapper instead of a real shell
ln -s /path/to/scripts/sandbox/bashc /path/to/<ws_dir>/<agent_id>/tools/bash

# 4. Give the agent the skill that explains what it's now running inside
ln -s /path/to/skills/bashc /path/to/<ws_dir>/<agent_id>/skills/bashc
```

From here, every `run_command` call with `command: "bash"` for that agent executes inside
its container instead of on the host.

## Agent `.bashenv`

`bashc` passes `--env BASH_ENV=<agent>/container-ws/.bashenv` to `docker exec`. Bash reads that optional file **inside the container** for every non-interactive command, including `bash -c` and bash scripts; it is the agent's own quick, silent export file, with an absolute export such as `export PATH="/home/agent/container-ws/bin:$PATH"` (adjust that path). Avoid `$PWD`, since nested scripts inherit and prepend it again. If the file is absent, nothing changes and no message is printed. The host shell never reads it.

The container's `/tmp` is part of its own file system, not the host's `/tmp`, so `/tmp` is fine for temporary files.

## Mount model (same-path, all three)

`agent-sandbox.sh` bind-mounts exactly three host directories into the container, each at
the **identical absolute path** on both sides - no path translation, so a path that
resolves on the host resolves identically in-container:

- `<ws_dir>/<agent_id>/container-ws/` - the agent's own scratch space. Created if absent.
- `<ws_dir>/../projects/` - canonical repo clones, if that directory exists next to the
  workspace. Mounted read-mostly in practice (nothing enforces this at the mount level;
  the [`bashc` skill](../../skills/bashc/SKILL.md) states it as etiquette, not a permission
  bit, since the coordinator needs normal write access to the same clones from the host).
- `<ws_dir>/../worktrees/` - git worktrees, if that directory exists next to the workspace.

Same-path mounting is what makes git work correctly from inside a worktree: a worktree's
`.git` file is a pointer back to the canonical repo's `.git/worktrees/<name>` by absolute
path. If the container saw that worktree at a different path than the host does, every git
command inside it would fail to resolve its own repository.

One container per agent workspace, not one container for the whole host - `agent-sandbox.sh`
derives the container's name from the workspace path itself (slashes replaced with
underscores), so multiple agents each get an isolated, independently restartable sandbox.

## Optional extra mounts (per agent)

An operator can add mounts for one agent without touching the repo: create a
`sandbox-mounts` config file in an operator-only location, one mount per line:

    /hdd/offline:/hdd/offline:rw
    /some/reference:/some/reference:ro

The config lives at `$XDG_CONFIG_HOME/wackypub/sandbox-mounts/<agent>`
(`${HOME}/.config/...` if `XDG_CONFIG_HOME` is unset), where `<agent>` is the
last path segment of the agent's workspace directory. `agent-sandbox.sh` also
accepts `--mounts-file <path>` to point at a config explicitly.

**It must never sit inside an agent's workspace.** The agent can write its own
folder (WORKBOOK.md and friends live there), so a config in the workspace would
let the agent grant itself mounts. A config whose resolved path (symlinks
followed) is under any agent's workspace is refused with a clear message.

Rules (enforced by `sandbox-mounts.sh`, covered by `test-sandbox-mounts.sh`):

- **Same-path only**: host path must equal container path. That keeps absolute
  paths identical on both sides, as with the built-in mounts.
- **Explicit mode on every line**: `ro` or `rw`, no default, no other value.
- Blank lines and `#` comments are ignored.
- The config must be a regular file owned by the invoking user (or root), not
  writable by group/other, and located outside every agent's workspace - it
  widens a security boundary, so ownership, mode, and location are all checked.
- Refused with a clear message (and no container created/removed):
  - `/`, `/home`, `/etc`, `/var`, `/run`, `/proc`, `/sys`, `/dev`, `/root`,
    `/usr`, `/opt`, `/boot`, or anything under them
  - the Docker socket (`/var/run/docker.sock`, `/run/docker.sock`)
  - the agent's own workspace or any path above it
  - a path that doesn't exist
  - symlinks that resolve to any of the above (paths are resolved with
    `realpath -e` before the deny-list is re-checked)
- A missing config file means today's behaviour, unchanged.

The script parses and validates the config **before** touching the existing
container, so a refusal never tears down the agent's current sandbox. It prints
the final mount list on success, including the extra mounts.

## Tests

The repo runs no shell tests in CI, so the validator's tests are a plain script
run by hand:

    scripts/sandbox/test-sandbox-mounts.sh

It exercises every acceptance rule: no-file behaviour, valid `ro`/`rw` parsing,
every refusal case above, symlink resolution, and file ownership/mode checks.

`test-bashc.sh` checks the wrapper with a mock Docker and, when `BASHC_TEST_WS` names an existing agent workspace, runs the same checks in that already-running sandbox. It never creates or restarts a container:

    scripts/sandbox/test-bashc.sh
    BASHC_TEST_WS=/path/to/agent scripts/sandbox/test-bashc.sh

## Known gap - not solved here

A command `run_command` defers to a background job (wackyproc or any other out-of-process
dispatch mechanism) does not go through `bashc` at all if the dispatcher re-execs the
command directly rather than re-entering through the agent's `tools/bash` - it runs on the
bare host, outside the sandbox entirely. There is no enforcement point in this design that
catches that case; see the [`bashc` skill](../../skills/bashc/SKILL.md) and
[`docs/agents.md`](../../docs/agents.md) for how this is documented to agents and operators,
not fixed.
