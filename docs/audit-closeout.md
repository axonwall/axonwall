# Axonwall security audit — close-out (December 2026)

Read-only security audit of `axonwall/axonwall` at commit
`4e65186f` (2026-11-29/30): 74 findings — 3 Critical, 18 High,
27 Medium, 26 Low. 66 were filed as issues #171–#236 (B5 was
disproven on re-check and never filed; B30–B37 were fixed without
separate issues). Fixes landed in PR #241 (56 files, merged
2026-12-02) and PR #249 (the 2 workflow files, merged 2026-12-03).

## Outcome

- **66 issues filed, 58 closed, 8 left open.**
- #176 (C3, unsigned rolling releases) closed by PR #249.
- 49 issues closed with a fix comment on 2026-12-05 after each fix
  was verified present on `main`:
  - Slice A: #175, #177, #179, #185, #187, #191
  - Slice B: #180, #183, #190, #193, #197, #198, #201, #203, #207,
    #209, #213, #214, #216, #220, #222, #223, #225
  - Slice C: #171, #172, #178, #182, #186, #189, #194, #200, #204
  - Slice D: #174, #181, #184, #188, #195, #202, #206, #208, #210,
    #215, #217, #219, #221, #224, #229, #231, #232
- 8 issues closed by this PR (see below).
- 8 issues left open (see below) — each needs a step that is not a
  code change in this repo, or a follow-up still to be built.

## Closed by this PR

Merging this PR closes these 8 issues. Each fix was verified
present on `main` before closing.

| Issue | Finding | Fix (in PR #241, verified on `main`) |
|---|---|---|
| #211 | B14 — Privileged actions proceed unaudited when audit recording fails | Mutating tools call `requireAuditWritable` before acting and are denied when the audit log is not writable or the HMAC key is unloadable; a post-action audit failure is returned as an error, never `success: true`. |
| #227 | B23 — K3s BPF `profileId` unvalidated before manifest rendering | `profileId` (plus `workloadName`/`namespace`) is validated against the strict `isSafeVirtName` allowlist before the daemon call or offline render, and is JSON-escaped in the generated YAML. |
| #228 | B24 — `/metrics` readable with any valid mTLS client certificate alone | `/metrics` now requires both a valid fleet mTLS client certificate (`isMetricsMtlsAuthorized`) and the fleet-admin token (`verifyFleetAuth`); a certificate alone is denied 401. |
| #230 | B25 — No per-tool or concurrency limit in `server.ts` | Long-running daemon tools are capped at 2 concurrent runs per key per tool (`MCP_MAX_CONCURRENT_PER_KEY_TOOL`); further calls fail fast instead of piling up 120 s daemon calls. |
| #233 | B26 — Dev-mode auto-detection + fallback to the production daemon socket lets a dev controller drive prod | Dev mode now requires explicit `AXONWALL_DEV=1` (no more auto-detection from a missing `/etc/axonwall`); falling back to the production daemon socket requires explicit `AXONWALL_ALLOW_SYSTEM_SOCKET=1` and logs loudly. |
| #234 | B27 — Telemetry DNS guard is fail-open and check-then-fetch (TOCTOU) | The DNS guard fails closed on lookup error, and fetches dial the validated IP directly (`requestObservabilityPinned`) with Host/SNI preserved. |
| #235 | B28 — `mcp:telemetry:read` unlocks the audit trail and full firewall ruleset | `axonwall://firewall/ruleset-summary` and `axonwall://audit/mcp-trail` now require a firewall operator scope (`telemetry:read` no longer unlocks them), and the trail is filtered to the caller's own key. |
| #236 | B29 — `auditMetadata` stored verbatim, bypassing the secret redaction applied to args | `auditMetadata` is run through `redactSensitiveArgs` at every audit call site, the redaction regex is now substring-matching (so `bearerToken`/`agentToken`/`clientSecret` are caught), with the same redaction defence-in-depth inside `recordMcpAuditEntry`. |

## Left open — still needs work

| Issue | Finding | What remains |
|---|---|---|
| #173 | B1 — One shared ZTP token is both satellite-enrollment and fleet-admin credential | Code split is in `main`, but an operator must still provision the separate `AXONWALL_FLEET_ADMIN_TOKEN` (unset → 503 on fleet-admin routes). |
| #192 | A7 — Weak admin password policy | 12-char/complexity/current-password-reuse policy is in; password **history** is not implemented — reuse is checked only against the current password. Needs a history store (e.g. last N scrypt hashes) and a reuse check against it. |
| #196 | A8 — Backup restore still accepts v1 (AXB1) archives at 100k PBKDF2 | v1 restores are still accepted and no restore caller persists the re-encrypted v2 buffer. Wire the restore caller to replace the stored v1 file with `reencryptedBuffer`, or drop v1 support after a migration window. |
| #199 | D6 — Docs-bundle signature verification inert without a key | Verification is fail-closed in code, but no real Ed25519 release signing key is shipped — only `packaging/debian/release-signing.pub.placeholder`. Generate a keypair offline and provision the public key. |
| #205 | B11 — Audit hash chain is an unkeyed SHA-256 | HMAC-SHA256 chain is in `main`, but an operator must provision `/etc/axonwall/mcp-audit-hmac.key` (0600, controller-owner-only) and re-anchor the chain (old unkeyed hashes do not verify under HMAC). |
| #212 | D11 — No SECURITY.md / vulnerability-disclosure policy | `SECURITY.md` exists, but the disclosure contact is still a placeholder (`security@[MAINTAINER: fill in the real security contact address]`). Needs a real contact, or enabled GitHub private vulnerability reporting. |
| #218 | B18 — Fleet sync has no state version / sequence | Server-side enforcement is in `main` (missing `revision` → 400, stale → 409), but no sync caller was updated to send `revision`, so the end-to-end fix is not demonstrated. |
| #226 | D17 — Unpinned apt packages + broad pnpm cache `restore-keys` | `restore-keys` removed from both workflows in PR #249; apt packages are still unpinned (`build-iso.yml` notes they are intentionally NOT version-pinned). Capture real ubuntu-24.04 versions from a live runner (`apt-cache policy`) and pin them as `pkg=version`. |
