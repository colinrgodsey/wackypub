#!/usr/bin/env bash
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
BASHC="$ROOT/scripts/sandbox/bashc"
TMP=$(mktemp -d)
LIVE_ENV_CREATED=0
LIVE_ENV_FILE=""
LIVE_TEST_DIR=""
LIVE_CONTAINER=""
LIVE_MARKER=""

cleanup() {
  if [[ -n "$LIVE_TEST_DIR" ]]; then rm -rf "$LIVE_TEST_DIR"; fi
  if [[ "$LIVE_ENV_CREATED" == 1 && -n "$LIVE_ENV_FILE" ]]; then rm -f "$LIVE_ENV_FILE"; fi
  if [[ -n "$LIVE_MARKER" ]]; then rm -f "$LIVE_MARKER"; fi
  if [[ -n "$LIVE_CONTAINER" && -n "$LIVE_MARKER" ]]; then
    docker exec "$LIVE_CONTAINER" rm -f "$LIVE_MARKER" >/dev/null 2>&1 || true
  fi
  rm -rf "$TMP"
}
trap cleanup EXIT

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

mkdir -p "$TMP/agent/container-ws" "$TMP/bin"
cat > "$TMP/bin/docker" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$@" > "$DOCKER_LOG"
printf '%s' "${DOCKER_STDOUT:-}"
printf '%s' "${DOCKER_STDERR:-}" >&2
exit "${DOCKER_EXIT:-0}"
EOF
chmod +x "$TMP/bin/docker"

run_mock() {
  set +e
  (cd "$TMP/agent" && env -u BASH_ENV \
    PATH="$TMP/bin:$PATH" \
    DOCKER_LOG="$TMP/args" \
    DOCKER_STDOUT=$'out\n' \
    DOCKER_STDERR=$'err\n' \
    DOCKER_EXIT=7 \
    "$BASHC" -c ignored) >"$TMP/out" 2>"$TMP/err"
  MOCK_STATUS=$?
  set -e
  [[ "$MOCK_STATUS" == 7 ]] || fail "mock exit code $MOCK_STATUS, want 7"
  printf 'out\n' > "$TMP/expected-out"
  printf 'err\n' > "$TMP/expected-err"
  cmp -s "$TMP/out" "$TMP/expected-out" || fail "mock stdout changed"
  cmp -s "$TMP/err" "$TMP/expected-err" || fail "mock stderr changed"
  grep -Fx -- '--env' "$TMP/args" >/dev/null || fail 'missing --env'
  grep -Fx -- "BASH_ENV=$TMP/agent/container-ws/.bashenv" "$TMP/args" >/dev/null || fail 'wrong BASH_ENV argument'
}

# No .bashenv: the wrapper still has identical output and exit behavior.
run_mock
[[ ! -e "$TMP/agent/container-ws/.bashenv" ]] || fail 'mock created .bashenv'

# A file is not read by the wrapper or its host shell.
printf 'touch "%s"\n' "$TMP/host-marker" > "$TMP/agent/container-ws/.bashenv"
run_mock
[[ ! -e "$TMP/host-marker" ]] || fail 'wrapper read .bashenv on the host'
printf 'mock tests: PASS\n'

if [[ -z "${BASHC_TEST_WS:-}" ]]; then
  printf 'live tests: SKIP (set BASHC_TEST_WS to an existing agent workspace; no container created)\n'
  exit 0
fi

LIVE_WS=$(cd "$BASHC_TEST_WS" && pwd)
CONTAINER_NAME=$(printf '%s' "$LIVE_WS" | sed 's|^/||; s|/$||; s|/|_|g')
LIVE_CONTAINER="agent-sandbox-$CONTAINER_NAME"
docker inspect "$LIVE_CONTAINER" >/dev/null 2>&1 || fail "no existing container $LIVE_CONTAINER; refusing to create one"
LIVE_ENV_FILE="$LIVE_WS/container-ws/.bashenv"
if [[ -e "$LIVE_ENV_FILE" ]]; then
  printf 'live tests: SKIP (.bashenv already exists; refusing to overwrite it)\n'
  exit 0
fi
LIVE_TEST_DIR="$LIVE_WS/container-ws/.bashc-test-$$"
LIVE_MARKER="/tmp/bashc-marker-$$"
mkdir -p "$LIVE_TEST_DIR/bin"
rm -f "$LIVE_MARKER"

run_live() {
  local out=$1 err=$2
  shift 2
  set +e
  (cd "$LIVE_WS" && env -u BASH_ENV "$BASHC" "$@") >"$out" 2>"$err"
  LIVE_STATUS=$?
  set -e
}

expect_live() {
  local status=$1 out=$2 err=$3 expected_out=$4 expected_err=$5
  [[ "$LIVE_STATUS" == "$status" ]] || fail "live exit $LIVE_STATUS, want $status"
  printf '%s' "$expected_out" > "$TMP/expected-live-out"
  printf '%s' "$expected_err" > "$TMP/expected-live-err"
  cmp -s "$out" "$TMP/expected-live-out" || fail 'live stdout changed'
  cmp -s "$err" "$TMP/expected-live-err" || fail 'live stderr changed'
}

# No file: no variable and no extra output; output and status stay unchanged.
run_live "$TMP/live-out" "$TMP/live-err" -c 'if [ "${BASHC_TEST_VALUE+x}" = x ]; then exit 91; fi; printf "no-file-ok\n"'
expect_live 0 "$TMP/live-out" "$TMP/live-err" $'no-file-ok\n' ''
run_live "$TMP/live-out" "$TMP/live-err" -c 'printf "out\n"; printf "err\n" >&2; exit 7'
expect_live 7 "$TMP/live-out" "$TMP/live-err" $'out\n' $'err\n'

# Create only a known test file; it is removed by the EXIT trap.
LIVE_ENV_CREATED=1
cat > "$LIVE_ENV_FILE" <<EOF
export PATH="$LIVE_TEST_DIR/bin:\$PATH"
export BASHC_TEST_VALUE="from-bashenv"
touch "$LIVE_MARKER"
EOF
cat > "$LIVE_TEST_DIR/bin/bashc-child" <<EOF
#!/usr/bin/env bash
set -e
[ "\${BASHC_TEST_VALUE:-}" = "from-bashenv" ] || exit 91
case ":\$PATH:" in
  *":$LIVE_TEST_DIR/bin:"*) ;;
  *) exit 92 ;;
esac
printf 'child-ok\n'
EOF
chmod +x "$LIVE_TEST_DIR/bin/bashc-child"

# PATH and the exported variable reach both the command and its child script.
run_live "$TMP/live-out" "$TMP/live-err" -c 'bashc-child'
expect_live 0 "$TMP/live-out" "$TMP/live-err" $'child-ok\n' ''
run_live "$TMP/live-out" "$TMP/live-err" -c 'printf "out\n"; printf "err\n" >&2; exit 7'
expect_live 7 "$TMP/live-out" "$TMP/live-err" $'out\n' $'err\n'

# The marker exists only in the container's /tmp, never on the host.
[[ ! -e "$LIVE_MARKER" ]] || fail '.bashenv was read on the host'
docker exec "$LIVE_CONTAINER" test -e "$LIVE_MARKER" || fail '.bashenv was not read inside the container'
printf 'live tests: PASS\n'
printf 'container /tmp filesystem: '
docker exec "$LIVE_CONTAINER" df -T /tmp | awk 'NR == 2 {print $2}'
