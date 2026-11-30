#!/bin/sh
# Non-destructive unit tests for axonwall-k3s-verify's node-name handling
# (D-L7 / R5-E-S1).
#
# The membership proof (`agent_node_joined`) looks up `get node <name>`
# with the kubelet kubeconfig. The node name is the configured
# `node-name` in the agent's k3s config.yaml when one is set — it is
# NOT necessarily the box hostname. These tests exercise the real
# `agent_node_name()` function, extracted verbatim from the script
# (not a copy), against temp config files with a stubbed `hostname`.
# The live-cluster half — that the kubelet kubeconfig authorises
# `get node <own-name>` — cannot be proven in the sandbox and stays a
# disclosed live-check gap.
set -eu

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
VERIFY="${REPO_ROOT}/packaging/k3s-storage/axonwall-k3s-verify"

TEST_TMP="$(mktemp -d "${TMPDIR:-/tmp}/test-axonwall-k3s-verify.XXXXXX")"
cleanup() {
  rm -rf "${TEST_TMP}"
}
trap cleanup EXIT INT TERM

PASS_COUNT=0
FAIL_COUNT=0

pass() {
  PASS_COUNT=$((PASS_COUNT + 1))
  printf '[PASS] %s\n' "$1"
}

fail() {
  FAIL_COUNT=$((FAIL_COUNT + 1))
  printf '[FAIL] %s\n' "$1" >&2
}

assert_eq() {
  _got="$1"
  _exp="$2"
  _msg="$3"
  if [ "$_got" = "$_exp" ]; then
    pass "$_msg"
  else
    fail "$_msg (got='${_got}', expected='${_exp}')"
  fi
}

echo "=== axonwall-k3s-verify Node-Name Test Suite ==="

# ------------------------------------------------------------------------------
# 1. Syntax check
# ------------------------------------------------------------------------------
if sh -n "$VERIFY"; then
  pass "sh -n syntax check passes"
else
  fail "sh -n syntax check failed"
fi

# ------------------------------------------------------------------------------
# 2. agent_node_name() — extracted verbatim from the script under test
# ------------------------------------------------------------------------------
sed -n '/^agent_node_name() {/,/^}/p' "$VERIFY" > "${TEST_TMP}/agent_node_name.sh"
if [ -s "${TEST_TMP}/agent_node_name.sh" ]; then
  pass "agent_node_name() extracted from axonwall-k3s-verify"
else
  fail "agent_node_name() not found in axonwall-k3s-verify"
fi
# shellcheck disable=SC1091
. "${TEST_TMP}/agent_node_name.sh"

# Stub hostname: the fallback path must return this, never the real host.
hostname() { printf '%s' "fakehost"; }

# 2a. Configured node-name wins over hostname.
printf '%s\n' 'server: https://10.0.0.1:6443' 'node-name: k3s-agent-01' 'token: secret' > "${TEST_TMP}/cfg-named.yaml"
K3S_AGENT_CONFIG="${TEST_TMP}/cfg-named.yaml"
assert_eq "$(agent_node_name)" "k3s-agent-01" "configured node-name wins over hostname"

# 2b. Quoted node-name is unquoted.
printf '%s\n' 'node-name: "k3s-agent-02"' > "${TEST_TMP}/cfg-quoted.yaml"
K3S_AGENT_CONFIG="${TEST_TMP}/cfg-quoted.yaml"
assert_eq "$(agent_node_name)" "k3s-agent-02" "quoted node-name is unquoted"

# 2c. Indented node-name (nested YAML) is honoured.
printf '%s\n' '  node-name: k3s-agent-03' > "${TEST_TMP}/cfg-indented.yaml"
K3S_AGENT_CONFIG="${TEST_TMP}/cfg-indented.yaml"
assert_eq "$(agent_node_name)" "k3s-agent-03" "indented node-name is honoured"

# 2d. No node-name key falls back to hostname.
printf '%s\n' 'server: https://10.0.0.1:6443' 'token: secret' > "${TEST_TMP}/cfg-plain.yaml"
K3S_AGENT_CONFIG="${TEST_TMP}/cfg-plain.yaml"
assert_eq "$(agent_node_name)" "fakehost" "no node-name falls back to hostname"

# 2e. Missing config file falls back to hostname.
K3S_AGENT_CONFIG="${TEST_TMP}/cfg-missing.yaml"
assert_eq "$(agent_node_name)" "fakehost" "missing config falls back to hostname"

# 2f. Empty config file falls back to hostname.
: > "${TEST_TMP}/cfg-empty.yaml"
K3S_AGENT_CONFIG="${TEST_TMP}/cfg-empty.yaml"
assert_eq "$(agent_node_name)" "fakehost" "empty config falls back to hostname"

# 2g. The membership proof uses agent_node_name(), not hostname directly.
if grep -q '_node="$(agent_node_name)"' "$VERIFY" && ! grep -q 'get node "$(hostname' "$VERIFY"; then
  pass "agent_node_joined looks up the configured node name, not hostname"
else
  fail "agent_node_joined does not use agent_node_name()"
fi

echo "=== Results: PASS: ${PASS_COUNT}  FAIL: ${FAIL_COUNT} ==="
[ "$FAIL_COUNT" -eq 0 ]
