#!/bin/sh
# Permanent regression test for R5-D-H2 (btrfs rollback must be atomic).
#
# Preserves the round-5 hunt reproduction as a script-level test: `btrfs`,
# `mount`, `umount` and `findmnt` are stubbed, and only `resolve_btrfs_device`
# in the copied script is patched to return a fake device — the rollback
# logic under test is verbatim from axonwall-btrfs-grub.
#
# Cases:
#   1. snapshot creation fails (ENOSPC stand-in) -> old @ survives untouched,
#      no @_pre_rollback_* is created, no @_rollback_new_* is left behind.
#   2. snapshot creation succeeds -> @ is swapped, old @ preserved as
#      @_pre_rollback_*, new @ carries the snapshot content.
#   3. target snapshot has no initrd (not bootable, R5-D-L3) -> rollback is
#      refused and @ is untouched.
#
# Usage: sh packaging/iso/tests/test-btrfs-grub-rollback.sh
# Exit 0 when all cases pass, 1 otherwise.
set -u

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
SRC_SCRIPT="${SCRIPT_DIR}/../config/includes.chroot/usr/local/bin/axonwall-btrfs-grub"
[ -f "$SRC_SCRIPT" ] || { echo "FAIL: source script not found: $SRC_SCRIPT" >&2; exit 1; }

FAILURES=0
note() { printf '%s\n' "$*"; }
fail() { FAILURES=$((FAILURES + 1)); printf 'FAIL: %s\n' "$*" >&2; }

# setup_case <snap_id> <with_initrd:1|0> — builds a fresh fake tree + stubs.
setup_case() {
  _snap_id="$1"
  _with_initrd="$2"
  CASE_DIR="$(mktemp -d /tmp/btrfs-rollback-test.XXXXXX)"
  export FAKE_TOP="${CASE_DIR}/top"
  export CASE_BIN="${CASE_DIR}/bin"
  mkdir -p "${FAKE_TOP}/@" "${FAKE_TOP}/@snapshots/${_snap_id}/snapshot/boot" "${CASE_BIN}"
  printf 'old-root\n' > "${FAKE_TOP}/@/marker"
  printf 'snapshot-root\n' > "${FAKE_TOP}/@snapshots/${_snap_id}/snapshot/marker"
  printf 'vmlinuz\n' > "${FAKE_TOP}/@snapshots/${_snap_id}/snapshot/boot/vmlinuz"
  if [ "$_with_initrd" = "1" ]; then
    printf 'initrd\n' > "${FAKE_TOP}/@snapshots/${_snap_id}/snapshot/boot/initrd.img"
  fi

  cat > "${CASE_BIN}/btrfs" << 'STUB_EOF'
#!/bin/sh
# Stub btrfs: subvolume show/snapshot/delete against the fake top tree.
# SNAPSHOT_FAIL=1 makes `subvolume snapshot` fail (ENOSPC stand-in).
case "$1 $2" in
  "subvolume show")
    [ -e "$3" ] || exit 1
    exit 0
    ;;
  "subvolume snapshot")
    if [ "${SNAPSHOT_FAIL:-0}" = "1" ]; then
      echo "stub: no space left on device" >&2
      exit 1
    fi
    cp -r "$3" "$4" || exit 1
    exit 0
    ;;
  "subvolume delete")
    rm -rf "$3"
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
STUB_EOF
  cat > "${CASE_BIN}/mount" << 'STUB_EOF'
#!/bin/sh
# Stub mount: point the mountpoint at the fake top tree via symlink.
# Last argument is the mountpoint.
_mountpoint=""
for _a in "$@"; do _mountpoint="$_a"; done
rmdir "$_mountpoint" 2>/dev/null || true
ln -s "$FAKE_TOP" "$_mountpoint"
STUB_EOF
  cat > "${CASE_BIN}/umount" << 'STUB_EOF'
#!/bin/sh
exit 0
STUB_EOF
  cat > "${CASE_BIN}/findmnt" << 'STUB_EOF'
#!/bin/sh
exit 1
STUB_EOF
  chmod +x "${CASE_BIN}/btrfs" "${CASE_BIN}/mount" "${CASE_BIN}/umount" "${CASE_BIN}/findmnt"

  # Copy the real script, patching ONLY resolve_btrfs_device to return the
  # fake device (same method as the round-5 hunt reproduction).
  TEST_SCRIPT="${CASE_DIR}/grub-test"
  cp "$SRC_SCRIPT" "$TEST_SCRIPT"
  chmod +x "$TEST_SCRIPT"
  # Replace the body of resolve_btrfs_device with a stub returning /dev/fakebtrfs.
  # The function spans from its definition to the closing brace on its own line.
  awk '
    /^resolve_btrfs_device\(\) \{/ { print; print "  printf \"%s\" \"/dev/fakebtrfs\""; print "  return 0"; print "}"; skip=1; next }
    skip==1 && /^\}/ { skip=0; next }
    skip==1 { next }
    { print }
  ' "$SRC_SCRIPT" > "${TEST_SCRIPT}.tmp" && mv "${TEST_SCRIPT}.tmp" "$TEST_SCRIPT"
  chmod +x "$TEST_SCRIPT"
  export PATH="${CASE_BIN}:/usr/bin:/bin"
}

run_case() {
  _snap_id="$1"
  _desc="$2"
  if [ "${SNAPSHOT_FAIL:-0}" = "1" ]; then
    SNAPSHOT_FAIL=1 "$TEST_SCRIPT" rollback "$_snap_id" > "${CASE_DIR}/out.log" 2>&1
  else
    "$TEST_SCRIPT" rollback "$_snap_id" > "${CASE_DIR}/out.log" 2>&1
  fi
  echo "$?"
}

# --- Case 1: snapshot creation fails -> old @ survives, nothing moved away.
setup_case 1 1
SNAPSHOT_FAIL=1
_rc="$(run_case 1 'snapshot failure')"
if [ "$_rc" -eq 0 ]; then fail "case 1: rollback unexpectedly succeeded with failing snapshot"; fi
if [ ! -f "${FAKE_TOP}/@/marker" ]; then fail "case 1: old @ is gone after failed snapshot (R5-D-H2)"; fi
if [ "$(cat "${FAKE_TOP}/@/marker" 2>/dev/null)" != "old-root" ]; then fail "case 1: old @ content changed after failed snapshot"; fi
if ls -d "${FAKE_TOP}"/@_pre_rollback_* >/dev/null 2>&1; then fail "case 1: @_pre_rollback_* created even though snapshot failed"; fi
if ls -d "${FAKE_TOP}"/@_rollback_new_* >/dev/null 2>&1; then fail "case 1: @_rollback_new_* left behind after failed snapshot"; fi
note "case 1 (snapshot failure leaves @ untouched): $([ "$FAILURES" -eq 0 ] && echo PASS || echo 'see FAIL above')"
rm -rf "$CASE_DIR"

# --- Case 2: success -> @ swapped, old @ preserved.
setup_case 1 1
unset SNAPSHOT_FAIL
_rc="$(run_case 1 'successful rollback')"
if [ "$_rc" -ne 0 ]; then fail "case 2: rollback failed unexpectedly (see ${CASE_DIR}/out.log)"; cat "${CASE_DIR}/out.log" >&2; fi
if [ ! -f "${FAKE_TOP}/@/marker" ] || [ "$(cat "${FAKE_TOP}/@/marker" 2>/dev/null)" != "snapshot-root" ]; then fail "case 2: @ does not carry the snapshot content after rollback"; fi
if ! ls -d "${FAKE_TOP}"/@_pre_rollback_* >/dev/null 2>&1; then fail "case 2: old @ was not preserved as @_pre_rollback_*"; fi
if ls -d "${FAKE_TOP}"/@_rollback_new_* >/dev/null 2>&1; then fail "case 2: @_rollback_new_* left behind after successful rollback"; fi
note "case 2 (successful rollback swaps @, preserves old @): $([ "$FAILURES" -eq 0 ] && echo PASS || echo 'see FAIL above')"
rm -rf "$CASE_DIR"

# --- Case 3: non-bootable target (no initrd) -> refused, @ untouched.
setup_case 2 0
unset SNAPSHOT_FAIL
_rc="$(run_case 2 'non-bootable target')"
if [ "$_rc" -eq 0 ]; then fail "case 3: rollback of non-bootable snapshot unexpectedly succeeded"; fi
if [ ! -f "${FAKE_TOP}/@/marker" ] || [ "$(cat "${FAKE_TOP}/@/marker" 2>/dev/null)" != "old-root" ]; then fail "case 3: @ changed after refused rollback of non-bootable snapshot"; fi
if ls -d "${FAKE_TOP}"/@_pre_rollback_* >/dev/null 2>&1; then fail "case 3: @_pre_rollback_* created for refused rollback"; fi
note "case 3 (non-bootable snapshot refused, @ untouched): $([ "$FAILURES" -eq 0 ] && echo PASS || echo 'see FAIL above')"
rm -rf "$CASE_DIR"

if [ "$FAILURES" -ne 0 ]; then
  printf '%s failure(s)\n' "$FAILURES" >&2
  exit 1
fi
printf 'All btrfs rollback tests passed.\n'
exit 0
