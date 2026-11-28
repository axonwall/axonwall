#!/bin/sh
# Regression test for R5-D-M3 (minimal d-i purge must be verified).
#
# Extracts purge_debian_packages() verbatim from the finish-install hook
# and runs it against a fake target root with stubbed chroot/dpkg-query/
# apt-get/dpkg. Cases:
#   1. apt-get fails, dpkg fallback purges everything -> PURGE_REMAINING empty.
#   2. one package ("suricata") survives both attempts -> PURGE_REMAINING
#      names it (the minimal block aborts the install on this).
#
# Usage: sh packaging/iso/tests/test-minimal-purge.sh
set -u

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
HOOK="${SCRIPT_DIR}/../config/includes.installer/usr/lib/finish-install.d/10axonwall-ab-setup"
[ -f "$HOOK" ] || { echo "FAIL: hook not found: $HOOK" >&2; exit 1; }

FAILURES=0
fail() { FAILURES=$((FAILURES + 1)); printf 'FAIL: %s\n' "$*" >&2; }

CASE_DIR="$(mktemp -d /tmp/minimal-purge-test.XXXXXX)"
FAKE_ROOT="${CASE_DIR}/target"
STUB_BIN="${CASE_DIR}/bin"
mkdir -p "${FAKE_ROOT}/usr/bin" "$STUB_BIN"
printf 'suricata\nkea-dhcp4-server\n' > "${FAKE_ROOT}/installed.txt"
touch "${FAKE_ROOT}/stubborn.txt"

# chroot stub: run <root><cmd> with the remaining args.
cat > "${STUB_BIN}/chroot" << 'EOF'
#!/bin/sh
_root="$1"; shift
_cmd="$1"; shift
exec "${_root}${_cmd}" "$@"
EOF
# dpkg-query stub: report "install ok installed" iff the package is listed.
cat > "${STUB_BIN}/dpkg-query" << 'EOF'
#!/bin/sh
# args: -W -f=${Status} <pkg>; package is the last argument.
_pkg=""
for _a in "$@"; do _pkg="$_a"; done
if grep -qx "$_pkg" "${FAKE_ROOT_STATE}/installed.txt" 2>/dev/null; then
  printf 'install ok installed\n'
else
  printf 'deinstall ok config-files\n'
fi
EOF
# apt-get stub: always fail (forces the dpkg fallback path).
cat > "${STUB_BIN}/apt-get" << 'EOF'
#!/bin/sh
echo "stub apt-get: simulated failure" >&2
exit 1
EOF
# dpkg stub: --purge removes every named package except stubborn ones.
cat > "${STUB_BIN}/dpkg" << 'EOF'
#!/bin/sh
if [ "$1" = "--purge" ]; then
  shift
  for _p in "$@"; do
    if grep -qx "$_p" "${FAKE_ROOT_STATE}/stubborn.txt" 2>/dev/null; then
      echo "stub dpkg: cannot purge stubborn package $_p" >&2
      continue
    fi
    grep -vx "$_p" "${FAKE_ROOT_STATE}/installed.txt" > "${FAKE_ROOT_STATE}/installed.txt.tmp" 2>/dev/null || true
    mv "${FAKE_ROOT_STATE}/installed.txt.tmp" "${FAKE_ROOT_STATE}/installed.txt"
  done
  exit 0
fi
# bare `dpkg` invocation: the hook only checks [ -x .../dpkg ], so succeed.
exit 0
EOF
chmod +x "${STUB_BIN}/chroot" "${STUB_BIN}/dpkg-query" "${STUB_BIN}/apt-get" "${STUB_BIN}/dpkg"
# The fake binaries must also exist under the fake root (chroot stub maps
# /usr/bin/<cmd> to <root>/usr/bin/<cmd>).
for _b in dpkg-query apt-get dpkg; do cp "${STUB_BIN}/${_b}" "${FAKE_ROOT}/usr/bin/${_b}"; done
chmod +x "${FAKE_ROOT}/usr/bin/dpkg-query" "${FAKE_ROOT}/usr/bin/apt-get" "${FAKE_ROOT}/usr/bin/dpkg"

# Extract purge_debian_packages() verbatim from the hook.
FUNC_FILE="${CASE_DIR}/purge_fn.sh"
awk '/^purge_debian_packages\(\) \{/{flag=1} flag{print} flag && /^\}/{exit}' "$HOOK" > "$FUNC_FILE"
grep -q '^purge_debian_packages() {' "$FUNC_FILE" || { echo "FAIL: could not extract purge_debian_packages from hook" >&2; exit 1; }

export PATH="${STUB_BIN}:/usr/bin:/bin"
export FAKE_ROOT_STATE="$FAKE_ROOT"
# shellcheck disable=SC1090
. "$FUNC_FILE"

# Case 1: everything purges.
purge_debian_packages "$FAKE_ROOT" suricata kea-dhcp4-server
if [ -n "$PURGE_REMAINING" ]; then fail "case 1: PURGE_REMAINING should be empty, got '${PURGE_REMAINING}'"; fi
printf 'case 1 (full purge): %s\n' "$([ "$FAILURES" -eq 0 ] && echo PASS || echo 'see FAIL above')"

# Case 2: suricata survives.
printf 'suricata\nkea-dhcp4-server\n' > "${FAKE_ROOT}/installed.txt"
printf 'suricata\n' > "${FAKE_ROOT}/stubborn.txt"
purge_debian_packages "$FAKE_ROOT" suricata kea-dhcp4-server
case " $PURGE_REMAINING " in
  *" suricata "*) ;;
  *) fail "case 2: PURGE_REMAINING should name suricata, got '${PURGE_REMAINING}'" ;;
esac
case " $PURGE_REMAINING " in
  *" kea-dhcp4-server "*) fail "case 2: PURGE_REMAINING must not name purged kea-dhcp4-server, got '${PURGE_REMAINING}'" ;;
esac
printf 'case 2 (stubborn package reported): %s\n' "$([ "$FAILURES" -eq 0 ] && echo PASS || echo 'see FAIL above')"

rm -rf "$CASE_DIR"
if [ "$FAILURES" -ne 0 ]; then
  printf '%s failure(s)\n' "$FAILURES" >&2
  exit 1
fi
printf 'All minimal purge tests passed.\n'
exit 0
