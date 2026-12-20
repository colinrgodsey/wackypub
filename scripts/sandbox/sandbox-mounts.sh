#!/usr/bin/env bash
# Library: parse and validate an operator-controlled sandbox-mounts config file
# for extra bind mounts. Sourced by agent-sandbox.sh; defines functions only
# (no side effects on source).
# Security boundary: an operator-controlled file widens what a sandboxed agent
# can see on the host. The config therefore lives in an operator-only config
# directory ($XDG_CONFIG_HOME/wackypub/sandbox-mounts/<agent> by default, or a
# path passed explicitly), NEVER inside any agent's workspace - the agent can
# write its own folder, so a file there would let it grant itself mounts. Every
# line is validated - ownership, mode, same-path invariant, existence, symlink
# resolution, and a deny-list - before it becomes a docker -v.

# sandbox_mounts_config_default <ws> - the operator config path for one agent:
# $XDG_CONFIG_HOME/wackypub/sandbox-mounts/<agent>, where <agent> is the last
# path segment of the agent's workspace directory. Falls back to
# $HOME/.config/... when XDG_CONFIG_HOME is unset.
sandbox_mounts_config_default() {
  local base
  base="${XDG_CONFIG_HOME:-$HOME/.config}/wackypub/sandbox-mounts"
  printf '%s/%s\n' "$base" "$(basename "$1")"
}

# sandbox_mounts_file <ws> - the per-agent config path, honouring an explicit
# agent-sandbox.sh --mounts-file override (SANDBOX_MOUNTS_FILE) if set.
sandbox_mounts_file() {
  local ws=$1
  if [ -n "${SANDBOX_MOUNTS_FILE:-}" ]; then
    printf '%s\n' "$SANDBOX_MOUNTS_FILE"
  else
    sandbox_mounts_config_default "$ws"
  fi
}

# sandbox_mounts_validate_file <path> [<expected-owner-uid>] - refuse a config
# file that is not a regular file owned by the invoking user (or root) and not
# writable by group/other. The expected owner defaults to the invoking user, so
# tests can exercise the refusal branch with a synthetic uid without needing
# chown. Prints nothing on success; exits non-zero with a message on refusal.
sandbox_mounts_validate_file() {
  local file="${1:?need a path}" expected_uid="${2:-$(id -u)}" resolved owner mode
  file=$1
  [ -e "$file" ] || return 0
  [ -f "$file" ] || { echo "agent-sandbox: refusing sandbox-mounts: not a regular file: $file" >&2; return 1; }
  resolved=$(realpath -m "$file")
  owner=$(stat -c %u "$resolved")
  mode=$(stat -c %a "$resolved")
  # Must be owned by root or the expected invoking user.
  if [ "$owner" != "0" ] && [ "$owner" != "$expected_uid" ]; then
    echo "agent-sandbox: refusing sandbox-mounts: owner uid $owner is neither root nor the invoking user ($expected_uid)" >&2
    return 1
  fi
  # No group/other write bits (octal 022 mask).
  if [ $(( 8#$mode & 8#022 )) -ne 0 ]; then
    echo "agent-sandbox: refusing sandbox-mounts: mode $mode is writable by group/other (must be 0600/0644/0755-style, no 0022 write bits)" >&2
    return 1
  fi
  return 0
}

# path_is_prefix <prefix> <path> - true if <path> equals <prefix> or starts with
# <prefix>/ (component-aware, no partial-segment matches like /home→/homework).
path_is_prefix() {
  local prefix path
  prefix=$1
  path=$2
  [ "$path" = "$prefix" ] && return 0
  case "$path" in
    "$prefix"/*) return 0 ;;
    *) return 1 ;;
  esac
}

# sandbox_mount_denied <resolved> <ws> - echo a denial reason (or empty string if
# the mount is permitted). Guards D124's dangerous-path list plus the agent's own
# workspace and the docker socket.
sandbox_mount_denied() {
  local resolved ws deny
  resolved=$1
  ws=$2
  if [ "$resolved" = "/var/run/docker.sock" ] || [ "$resolved" = "/run/docker.sock" ]; then
    echo "the docker socket"; return
  fi
  case "$resolved" in
    /|/home|/etc|/var|/run|/proc|/sys|/dev|/root|/usr|/opt|/boot)
      echo "reserved system path $resolved"; return ;;
  esac
  for deny in /home /etc /var /run /proc /sys /dev /root /usr /opt /boot; do
    if path_is_prefix "$deny" "$resolved"; then
      echo "path under reserved system directory $deny"; return
    fi
  done
  # The agent's own workspace: never mount the workspace itself or anything
  # above it (that exposes sibling agent folders and the host tree above the
  # sandbox). Paths INSIDE the workspace stay mountable - container-ws is
  # already mounted by default, so a descendant is not a widening beyond what
  # the agent already has.
  if path_is_prefix "$resolved" "$ws"; then
    echo "the agent's own workspace ($ws) or a path above it"; return
  fi
  return 0
}
# sandbox_mounts_read <ws> - read the sandbox-mounts file and print validated
# "host:container:mode" lines (same-path enforced, host path resolved through
# symlinks). Exits non-zero with a clear message on the first refusal.
sandbox_mounts_read() {
  local ws file line host container mode resolved denied file_resolved
  ws=$1
  file=$(sandbox_mounts_file "$ws")
  [ -e "$file" ] || return 0
  if [ -L "$file" ] || [ -f "$file" ]; then
    # The config must never sit inside an agent's workspace, even when
    # pointed at explicitly: the agent can write its own folder, so a config
    # there would let it grant itself mounts. Resolve symlinks first so a link
    # into the workspace is caught too.
    file_resolved=$(realpath -m "$file")
    if path_is_prefix "$ws" "$file_resolved"; then
      echo "agent-sandbox: refusing sandbox-mounts: config $file resolves to $file_resolved, inside the agent's own workspace ($ws) - it must live in an operator-only location" >&2
      return 1
    fi
  fi
  sandbox_mounts_validate_file "$file" || return 1
  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in
      ''|'#'*) continue ;;   # blank lines and comments
    esac
    # Exactly host:container:mode, same-path required, explicit ro/rw.
    IFS=: read -r host container mode <<EOF
$line
EOF
    if [ -z "$host" ] || [ -z "$container" ] || [ -z "$mode" ]; then
      echo "agent-sandbox: refusing mount line: '$line' (expected host:container:mode with an explicit ro or rw)" >&2
      return 1
    fi
    if [ "$host" != "$container" ]; then
      echo "agent-sandbox: refusing mount '$line': only same-path mounts are allowed (host and container paths must be identical)" >&2
      return 1
    fi
    if [ "$mode" != "ro" ] && [ "$mode" != "rw" ]; then
      echo "agent-sandbox: refusing mount '$line': mode must be explicit ro or rw, got '$mode'" >&2
      return 1
    fi
    # Deny-list on the literal path first: an explicit reserved path or the
    # docker socket is refused by name even if it is currently absent (the
    # socket may not exist in every environment).
    denied=$(sandbox_mount_denied "$host" "$ws")
    if [ -n "$denied" ]; then
      echo "agent-sandbox: refusing mount '$line': $denied" >&2
      return 1
    fi
    # Must exist (realpath -e so missing components fail on both GNU and
    # uutils/coreutils builds), and resolve symlinks so a link can't smuggle a
    # denied target past the deny-list below.
    if ! resolved=$(realpath -e "$host" 2>/dev/null); then
      echo "agent-sandbox: refusing mount '$line': path does not exist: $host" >&2
      return 1
    fi
    # Re-check the resolved path: a symlink that points at a reserved target is
    # refused even though its literal path looked benign.
    denied=$(sandbox_mount_denied "$resolved" "$ws")
    if [ -n "$denied" ]; then
      echo "agent-sandbox: refusing mount '$line': $denied" >&2
      return 1
    fi
    # Emit the resolved path on both sides: same inode inside the container, and
    # the symlink already resolved so the deny-list still holds.
    printf '%s:%s:%s\n' "$resolved" "$resolved" "$mode"
  done < "$file"
}

[ "${BASH_SOURCE[0]}" != "$0" ] || { echo "this is a library; source it" >&2; exit 0; }