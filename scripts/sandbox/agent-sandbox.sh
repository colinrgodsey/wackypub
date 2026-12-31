#!/bin/bash
set -euo pipefail

# Usage: agent-sandbox.sh <workspace-path> [--mounts-file <path>]
# Creates and starts a persistent sandboxed container for an agent.
#
# Mount strategy (all host paths preserved EXACTLY inside the container):
#   - <workspace-path>/container-ws/  -> same path (agent scratch area)
#   - <workspace>/projects/           -> same path (canonical repo clones)
#   - <workspace>/worktrees/          -> same path (git worktrees)
#
# Same-path mounts mean absolute paths are identical on both sides of the
# boundary: worktree .git files point back to the canonical repo at the same
# path, so git operations inside a worktree resolve correctly in-container.
#
# Optional extra mounts: an operator-owned config file, one "host:container:mode"
# line per mount. Same-path only (host == container), explicit ro or rw per
# line, and each line is validated strictly before it is allowed to become a
# docker -v (see sandbox-mounts.sh). The config defaults to
# $XDG_CONFIG_HOME/wackypub/sandbox-mounts/<agent> ($HOME/.config/... if
# XDG_CONFIG_HOME is unset), or --mounts-file <path> can point at it directly.
# It must NEVER live inside an agent's workspace - the agent can write its own
# folder, so a config there would let it grant itself mounts; a config that
# resolves inside the workspace is refused. Reserved system paths (incl. /root
# /usr /opt /boot), the docker socket, the agent's own workspace, non-existent
# paths, and symlink escapes are all refused. No file means today's behaviour,
# unchanged.

WS_PATH="${1:?Usage: agent-sandbox.sh <workspace-path> (absolute path to agent workspace)}"
shift
while [ "$#" -gt 0 ]; do
    case "$1" in
        --mounts-file)
            SANDBOX_MOUNTS_FILE="${2:?--mounts-file needs a path}"
            shift 2
            ;;
        *)
            echo "agent-sandbox: unknown argument: $1" >&2
            echo "Usage: agent-sandbox.sh <workspace-path> [--mounts-file <path>]" >&2
            exit 2
            ;;
    esac
done
WS_PATH=$(realpath "$WS_PATH")
CONTAINER_NAME=$(echo "$WS_PATH" | sed 's|^/||; s|/$||; s|/|_|g')
CONTAINER_WS="$WS_PATH/container-ws"
PARENT=$(dirname "$WS_PATH")
PROJECTS="$PARENT/projects"
WORKTREES="$PARENT/worktrees"

# shellcheck source=sandbox-mounts.sh
. "$(dirname "$0")/sandbox-mounts.sh"

mkdir -p "$CONTAINER_WS"

# Parse and validate optional extra mounts BEFORE touching any container: a
# refused sandbox-mounts file must abort with the existing container intact,
# never tear it down first. sandbox_mounts_read exits non-zero on refusal and
# set -e propagates that out of the command substitution.
EXTRA_LIST="$(sandbox_mounts_read "$WS_PATH")"
EXTRA_MOUNTS=()
if [ -n "$EXTRA_LIST" ]; then
    while IFS= read -r mnt; do
        EXTRA_MOUNTS+=("$mnt")
    done <<< "$EXTRA_LIST"
fi

# Stop and remove any existing container with the same name
if docker inspect "agent-sandbox-$CONTAINER_NAME" >/dev/null 2>&1; then
    echo "Removing existing container: agent-sandbox-$CONTAINER_NAME"
    docker rm -f "agent-sandbox-$CONTAINER_NAME" >/dev/null
fi

# Build the mount list: base scratch mount + canonical dirs (if they exist)
MOUNTS=(-v "${CONTAINER_WS}:${CONTAINER_WS}")
if [ -d "$PROJECTS" ]; then MOUNTS+=(-v "${PROJECTS}:${PROJECTS}"); fi
if [ -d "$WORKTREES" ]; then MOUNTS+=(-v "${WORKTREES}:${WORKTREES}"); fi
for mnt in "${EXTRA_MOUNTS[@]}"; do
    MOUNTS+=(-v "$mnt")
done

# Start the sandbox container (detached, persistent, survives reboots)
docker run -d \
    --name "agent-sandbox-$CONTAINER_NAME" \
    --restart unless-stopped \
    --init \
    --workdir "$CONTAINER_WS" \
    "${MOUNTS[@]}" \
    agent-build-container:latest \
    sleep infinity

echo "Sandbox ready: agent-sandbox-$CONTAINER_NAME"
echo "  mounts (same-path):"
echo "    $CONTAINER_WS"
[ -d "$PROJECTS" ]   && echo "    $PROJECTS"
[ -d "$WORKTREES" ] && echo "    $WORKTREES"
for mnt in "${EXTRA_MOUNTS[@]}"; do
    echo "    $mnt"
done
echo "  restart policy: unless-stopped (survives reboots)"
echo "  exec:  docker exec -it agent-sandbox-$CONTAINER_NAME /bin/bash"
