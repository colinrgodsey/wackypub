#!/usr/bin/env bash
# Functional tests for scripts/sandbox/sandbox-mounts.sh (the parser + validator
# backing agent-sandbox.sh's optional extra mounts).
#
# Security boundary: the sandbox-mounts file widens what a sandboxed agent can
# see on the host, so every acceptance rule in the card is exercised here:
# no-file behaviour, valid ro/rw parsing, and each refusal case. Run directly
# (no bats required since the repo runs no shell tests in CI):
#
#     scripts/sandbox/test-sandbox-mounts.sh

set -uo pipefail
cd "$(dirname "$0")"
. ./sandbox-mounts.sh

PASS=0
FAIL=0
WS=$(mktemp -d)
trap 'rm -rf "$WS"' EXIT

# mkshare <name> - a real directory under the test workspace to mount.
mkshare() {
  mkdir -p "$WS/$1"
}

# expect_parse <name> <file-content> <expected-output> - file parses to exactly
# expected output (one mount line per line, resolved paths).
expect_parse() {
  local name=$1 content=$2 expected=$3 out rc
  printf '%b\n' "$content" > "$WS/sandbox-mounts"
  out=$(sandbox_mounts_read "$WS" 2>"$WS/err")
  rc=$?
  if [ "$rc" -ne 0 ] || [ "$out" != "$expected" ]; then
    FAIL=$((FAIL+1))
    echo "FAIL - $name (rc=$rc)" >&2
    echo "  want: $expected" >&2
    echo "  got:  $out" >&2
    cat "$WS/err" >&2
    return
  fi
  PASS=$((PASS+1))
  echo "ok   - $name"
}

# expect_refuse <name> <file-content> [<needle>] - file must be refused with rc!=0
# and (optionally) stderr containing needle.
expect_refuse() {
  local name=$1 content=$2 needle=${3:-} rc
  printf '%b\n' "$content" > "$WS/sandbox-mounts"
  sandbox_mounts_read "$WS" >/dev/null 2>"$WS/err"
  rc=$?
  if [ "$rc" -eq 0 ]; then
    FAIL=$((FAIL+1))
    echo "FAIL - $name (expected refusal, got rc=0)" >&2
    return
  fi
  if [ -n "$needle" ] && ! grep -q "$needle" "$WS/err"; then
    FAIL=$((FAIL+1))
    echo "FAIL - $name (stderr missing '$needle'):" >&2
    cat "$WS/err" >&2
    return
  fi
  PASS=$((PASS+1))
  echo "ok   - $name (refused${needle:+: $needle})"
}

# expect_parse_none <name> - no sandbox-mounts file -> exactly today's behaviour.
# expect_refuse_uid <name> <needle> - config is a valid file; the validator
# must refuse it when called with a synthetic possibly-foreign expected uid.
expect_refuse_uid() {
  local name=$1 needle=$2 rc
  sandbox_mounts_validate_file "$WS/sandbox-mounts" "999999" >/dev/null 2>"$WS/err"
  rc=$?
  if [ "$rc" -eq 0 ]; then
    FAIL=$((FAIL+1))
    echo "FAIL - $name (expected refusal with synthetic uid, got rc=0)" >&2
    return
  fi
  if [ -n "$needle" ] && ! grep -q "$needle" "$WS/err"; then
    FAIL=$((FAIL+1))
    echo "FAIL - $name (stderr missing '$needle'):" >&2
    cat "$WS/err" >&2
    return
  fi
  PASS=$((PASS+1))
  echo "ok   - $name (refused with synthetic uid)"
}

# expect_ok_uid <name> - the same file validates fine for the real uid.
expect_ok_uid() {
  local name=$1 rc
  sandbox_mounts_validate_file "$WS/sandbox-mounts" "$(id -u)" >/dev/null 2>"$WS/err"
  rc=$?
  if [ "$rc" -ne 0 ]; then
    FAIL=$((FAIL+1))
    echo "FAIL - $name (expected accept with own uid, got rc=$rc):" >&2
    cat "$WS/err" >&2
    return
  fi
  PASS=$((PASS+1))
  echo "ok   - $name"
}

expect_parse_none() {
  local name=$1 out
  rm -f "$WS/sandbox-mounts"
  out=$(sandbox_mounts_read "$WS")
  if [ -n "$out" ]; then
    FAIL=$((FAIL+1))
    echo "FAIL - $name (expected empty, got '$out')" >&2
    return
  fi
  PASS=$((PASS+1))
  echo "ok   - $name"
}

# --- 1. No file -> no output -------------------------------------------------
expect_parse_none "no file -> empty"

# --- 2. Valid rw and ro lines ------------------------------------------------
mkshare share-ro
mkshare share-rw
expect_parse "valid ro line" \
  "$WS/share-ro:$WS/share-ro:ro" \
  "$WS/share-ro:$WS/share-ro:ro"
expect_parse "valid rw line" \
  "$WS/share-rw:$WS/share-rw:rw" \
  "$WS/share-rw:$WS/share-rw:rw"
expect_parse "comments and blanks ignored" \
  "# a comment\n\n$WS/share-ro:$WS/share-ro:ro\n\n$WS/share-rw:$WS/share-rw:rw\n" \
  "$WS/share-ro:$WS/share-ro:ro
$WS/share-rw:$WS/share-rw:rw"

# --- 3. Refusal cases --------------------------------------------------------
expect_refuse "reserved /"            "/:/:ro"                 "reserved"
expect_refuse "reserved /home"        "/home:/home:ro"         "reserved"
expect_refuse "reserved /etc"         "/etc:/etc:ro"           "reserved"
expect_refuse "reserved /var"         "/var:/var:ro"           "reserved"
expect_refuse "reserved /run"         "/run:/run:ro"           "reserved"
expect_refuse "reserved /proc"        "/proc:/proc:ro"         "reserved"
expect_refuse "reserved /sys"         "/sys:/sys:ro"           "reserved"
expect_refuse "reserved /dev"         "/dev:/dev:ro"           "reserved"
expect_refuse "reserved /root"        "/root:/root:ro"           "reserved"
expect_refuse "reserved /usr"         "/usr:/usr:ro"             "reserved"
expect_refuse "reserved /opt"         "/opt:/opt:ro"             "reserved"
expect_refuse "reserved /boot"        "/boot:/boot:ro"           "reserved"
expect_refuse "under reserved /etc"   "/etc/ssl:/etc/ssl:ro"     "reserved"
expect_refuse "under reserved /var"   "/var/lib:/var/lib:ro"     "reserved"
expect_refuse "under reserved /usr"   "/usr/local:/usr/local:ro" "reserved"
expect_refuse "under reserved /opt"   "/opt/app:/opt/app:rw"     "reserved"
expect_refuse "under reserved /root"  "/root/.ssh:/root/.ssh:ro" "reserved"
expect_refuse "docker socket"         "/var/run/docker.sock:/var/run/docker.sock:rw" "docker socket"
expect_refuse "missing path"          "$WS/nope:$WS/nope:ro"   "does not exist"
expect_refuse "no mode"               "$WS/share-ro:$WS/share-ro" "explicit ro or rw"
expect_refuse "bad mode"              "$WS/share-ro:$WS/share-ro:rwx" "explicit ro or rw"
expect_refuse "mode case"             "$WS/share-ro:$WS/share-ro:RO" "explicit ro or rw"
expect_refuse "non-same-path"         "/tmp:/container:ro"     "same-path"
expect_refuse "workspace itself"      "$WS:$WS:ro"             "own workspace"
expect_refuse "above workspace"       "$(dirname "$WS"):$(dirname "$WS"):ro" "own workspace"
# Descendant mounts (like the standard container-ws) remain allowed: use a
# real dir inside the workspace and expect it to parse.
mkshare deep
expect_parse  "inside workspace allowed" "$WS/deep:$WS/deep:rw" "$WS/deep:$WS/deep:rw"

# --- 4. Symlink escape: a link to a denied target resolves and is refused; a
# link to a benign target resolves and is allowed (resolved path emitted).
# /etc exists on every target box, so this needs no privilege - only the
# ability to create a symlink.
mkshare linkto
ln -s /etc "$WS/linkto/up"
expect_refuse "symlink to reserved" "$WS/linkto/up:$WS/linkto/up:ro" "reserved"
mkshare target
ln -s "$WS/target" "$WS/linkto/good"
expect_parse  "symlink to benign resolves" "$WS/linkto/good:$WS/linkto/good:ro" "$WS/target:$WS/target:ro"

# --- 5. Owner/mode validation ------------------------------------------------
mkshare modeok
printf '%b\n' "$WS/modeok:$WS/modeok:ro" > "$WS/sandbox-mounts"
chmod 0666 "$WS/sandbox-mounts"
expect_refuse "world-writable config" "" "writable by group/other"
chmod 0644 "$WS/sandbox-mounts"
expect_parse "0644 config accepted" "$WS/modeok:$WS/modeok:ro" "$WS/modeok:$WS/modeok:ro"

# Foreign-owner refusal, testable without chown: pass a synthetic expected
# owner uid that never matches (login shells and this test both run unprivileged
# in CI, crossing a uid is not guaranteed). The validator compares the file's
# real owner against the expected owner argument; a mismatched expected uid
# must refuse, the real uid must accept.
printf '%b\n' "$WS/modeok:$WS/modeok:ro" > "$WS/sandbox-mounts"
chmod 0644 "$WS/sandbox-mounts"
expect_refuse_uid  "foreign-owner config (synthetic uid)" "owner uid"
expect_ok_uid      "real-owner config accepted (synthetic uid matches)"

echo
echo "PASS=$PASS FAIL=$FAIL"
[ "$FAIL" -eq 0 ]