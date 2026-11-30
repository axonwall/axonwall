# Axonwall Vault Edition — Operator Guide

The Vault Edition is a single-purpose appliance: it receives backups over
S3 and cannot give them up early — not to a compromised backup client, not
to the operator's own mistake, and not to a delete request from any S3
client, including the vault admin. This guide covers collecting the
credentials, connecting Kopia and restic, changing retention, the restore
drill, and the two caveats that define what the vault does **not** protect
against.

## What the vault is (and is not)

- One S3 endpoint: `https://<vault>:8333`, one bucket by default
  (`backups`), Object Lock enabled at creation, versioning on, default
  retention **Compliance, 30 days**.
- The store is SeaweedFS 4.48. The S3 gateway is the only client-reachable
  service: the master (9333), volume (8080), and filer (8888) admin
  listeners bind to loopback only, the filer HTTP surface is disabled, and
  the firewall admits only SSH (22) and S3 (8333).
- There is no web UI, no firewall daemon, no controller, and no headscale
  on a vault. Administration is the local console (`axonwall-console`),
  SSH, and the three vault tools: `axonwall-vault-status`,
  `axonwall-vault-provision`, and `axonwall-vault-firstboot`.
- **The root-on-box caveat, stated plainly:** Object Lock is enforced at
  the S3 API layer only. Root on the vault — or control of the vault's
  clock — defeats it: root can delete the underlying files, and a wrong
  clock makes retention dates meaningless. The vault's guarantee comes
  from a hardened, minimal, single-purpose box whose admin domain is
  separate from every backup client, plus write-only client credentials.
  It is not cryptography, and it is not a substitute for a second copy
  (see [Independent copy](#independent-copy)).

## First boot

On first boot the vault provisions itself, once, gated by the
`/etc/axonwall/.vault-firstboot` marker (the marker is removed only after
provisioning succeeds, so a failed run retries on the next boot):

1. **TLS.** The appliance CA and hub leaf are minted on-box
   (`axonwall-rotate-hub-cert --ensure`); the leaf is renewed by the
   `axonwall-hub-cert-renew.timer`. Clients pin the CA certificate
   (`/etc/axonwall/certs/ca.crt`), which is stable across leaf renewals —
   never the leaf.
2. **Credentials.** `axonwall-vault-provision --write-config` generates the
   two S3 identities with a CSPRNG and writes them atomically, mode 0600:
   `vault-admin` (full S3 admin, stays on the box) and `backup-writer`
   (put-only, the only credential that ever leaves the box).
3. **Data device.** If `VAULT_DATA_DEVICE` is set in
   `/etc/axonwall/vault.env`, the dedicated device is used (ZFS
   `vaultdata` pool on Debian, ext4/btrfs on Alpine). A device carrying an
   existing filesystem signature is **refused** unless
   `VAULT_DATA_DEVICE_FORCE=1`. Without a data device, vault data lives
   on the root filesystem — fine for try-outs, not the supported layout.
4. **Bucket + proof.** `axonwall-vault-provision --ensure` creates the
   `backups` bucket with Object Lock and a Compliance 30-day default
   retention, then **proves** the posture live before declaring success:
   the writer can PUT with retention headers, the retention reads back,
   and both the writer *and* the admin get 403 on `DeleteObjectVersion`
   of a locked object.

Check that provisioning finished:

```
axonwall-vault-status
```

It prints the provisioned timestamp, the S3 endpoint state, the data
device and free space, and the bucket's Object Lock configuration. It uses
the admin credential over loopback only and prints no secrets. If the
endpoint is down or the bucket is unprovisioned, it says so and exits
non-zero. `axonwall-vault-provision --verify` re-runs the four live
posture probes on demand.

## Collecting credentials

All of this is done **on the vault, as root**. The writer credential is the
only one that leaves the box.

**Writer credential (for backup clients):**

```
cat /etc/axonwall/vault-writer.env
```

It contains two lines:

```
VAULT_WRITER_ACCESS_KEY=AXVW…
VAULT_WRITER_SECRET_KEY=…
```

Copy those two values into the client's configuration (Kopia or restic
below). Copy **only** these two values — never copy
`/etc/axonwall/seaweedfs-s3.json`, which also contains the admin secret,
and never copy `/etc/axonwall/vault-admin.env` off the box.

**Admin credential (stays on the box):**

`/etc/axonwall/vault-admin.env` (root, 0600) holds
`VAULT_ADMIN_ACCESS_KEY` / `VAULT_ADMIN_SECRET_KEY`. It is used by the
vault's own tools over loopback and by the retention change in
[Retention changes](#retention-changes). It is never given to a backup
client.

**CA certificate (for clients):**

```
cat /etc/axonwall/certs/ca.crt
```

Copy this to each backup client. It is a public certificate, not a key —
it is safe to copy. Clients must trust it (below) so they verify the
vault's TLS leaf; do not disable TLS verification.

**Initial admin password (console / SSH):**

If no administrator password was set at install time, firstboot generated
a random one and wrote it to `/etc/axonwall/initial-admin-password`
(root, 0600). It is also the initial **root** password. Read it from the
console, log in, and change it immediately — the console prompts for a
change on first login. Do not leave the generated password in place.

## Client setup — Kopia

Kopia is the cleanest pairing: it stamps each object with a Compliance
retention, so objects are locked even if the bucket default were absent.
Use the writer credential and the vault's CA certificate. Install
`ca.crt` into the client's system trust store first (Kopia verifies TLS
against the system bundle); do not use `--disable-tls-verification`.

```
kopia repository create s3 \
  --endpoint=https://<vault>:8333 \
  --bucket=backups \
  --region=us-east-1 \
  --access-key=<VAULT_WRITER_ACCESS_KEY> \
  --secret-access-key=<VAULT_WRITER_SECRET_KEY> \
  --retention-mode=COMPLIANCE \
  --retention-period=720h
```

`--retention-period=720h` is 30 days, matching the bucket default. Use the
same period as the bucket default (or the period you want for these
objects); the bucket default applies to any object Kopia writes without
an explicit retention.

Then snapshot as usual (`kopia snapshot create /path`). Kopia's
maintenance deletes (session-marker cleanup and compaction) become delete
markers in the versioned bucket: the object disappears from listings, but
the locked version stays on disk until its retention passes. That is the
vault working as designed, not a failure — see
[What the writer can and cannot do](#what-the-writer-can-and-cannot-do).

## Client setup — restic

```
export AWS_ACCESS_KEY_ID=<VAULT_WRITER_ACCESS_KEY>
export AWS_SECRET_ACCESS_KEY=<VAULT_WRITER_SECRET_KEY>
restic --cacert /path/to/ca.crt \
  -r s3:https://<vault>:8333/backups init
restic --cacert /path/to/ca.crt \
  -r s3:https://<vault>:8333/backups backup /path
```

`--cacert` points restic at the vault's CA certificate. Do not use
`--insecure-tls`. The repository password is restic's own encryption
password — keep it separate from the S3 credential.

**restic prune on a locked bucket:** `restic prune` deletes objects that
are no longer referenced. On the vault those deletes become delete
markers: the objects disappear from listings, but the locked versions
remain and **space is not reclaimed until each version's retention
expires**. Do not be surprised when the vault keeps growing after a
prune — the space comes back after retention passes, never before. This
is the price of immutability, and it is the reason Kopia (which stamps
retention per object and treats the bucket as append-only) is the
cleaner pairing.

## What the writer can and cannot do

The writer policy is the exact minimal set proven on the bench:
PutObject, GetObject, GetObjectVersion, ListBucket, ListBucketVersions,
PutObjectRetention, GetObjectRetention, PutObjectLegalHold,
GetObjectLegalHold, and the multipart-upload actions — plus
`DeleteObject`, which Kopia needs for session-marker cleanup.

- **Cannot** delete a version (`DeleteObjectVersion` → 403, for the
  writer *and* for the admin via the S3 API).
- **Cannot** delete the bucket, and cannot delete a non-empty bucket
  (`-s3.allowDeleteBucketNotEmpty=false`).
- **Cannot** bypass retention or remove a legal hold.
- **Can** place a delete marker (`DeleteObject` without a version id).
  A delete marker hides an object from listings but destroys nothing:
  the locked version survives, and the admin can remove the marker
  (which requires `DeleteObjectVersion`, an admin-only action) to make
  the object visible again. A compromised writer can hide every backup
  this way — an availability problem, not data loss — and the locked
  versions are still there to restore from.

## Retention changes (admin-only, on-box)

The bucket default retention is set at provisioning time from
`VAULT_RETENTION_DAYS` in `/etc/axonwall/vault.env` (default 30). Two
cases:

**Before first write** (the clean path): set the value in
`/etc/axonwall/vault.env` before firstboot runs, or before re-running
provisioning on a fresh vault:

```
# /etc/axonwall/vault.env
VAULT_RETENTION_DAYS=90
```

**After provisioning:** the provision tool deliberately refuses to
overwrite an existing, different default retention — changing it is a
conscious admin act, not a routine one. Raise it with the admin
credential via the S3 API, then record the same value in
`/etc/axonwall/vault.env` so the recorded intent matches the bucket.
From the vault (install the AWS CLI there first, `apt install awscli`,
so the admin credential never leaves the box):

```
. /etc/axonwall/vault-admin.env
AWS_ACCESS_KEY_ID="$VAULT_ADMIN_ACCESS_KEY" \
AWS_SECRET_ACCESS_KEY="$VAULT_ADMIN_SECRET_KEY" \
aws s3api put-object-lock-configuration \
  --bucket backups \
  --object-lock-configuration '{"ObjectLockEnabled":"Enabled","Rule":{"DefaultRetention":{"Mode":"COMPLIANCE","Days":90}}}' \
  --endpoint-url https://127.0.0.1:8333 \
  --ca-bundle /etc/axonwall/certs/ca.crt
```

Verify with `axonwall-vault-status` — it prints the bucket's current
default retention.

Three rules that Compliance mode enforces and no one can waive:

- The default can be **raised**; it cannot be lowered for objects
  already written. An object keeps the retention it was stamped with
  until that retention expires.
- Changing the bucket default affects only objects written **after**
  the change.
- Shortening retention, deleting a locked version, or bypassing a
  Compliance lock is refused by the store — there is no override, no
  back door, and no "admin bypass" via the S3 API. (Root on the box
  is the exception; see the caveat at the top.)

## Restore drill

Do this regularly — a backup you have never restored is a hope, not a
backup. The writer credential is sufficient: restore only needs
`GetObject`, which the writer has. No admin credential is involved.

**Kopia:**

```
kopia snapshot list
kopia restore k<snapshot-id> /tmp/restore-test
diff -r /tmp/restore-test /original/path   # or compare checksums
```

**restic:**

```
restic --cacert /path/to/ca.crt -r s3:https://<vault>:8333/backups snapshots
restic --cacert /path/to/ca.crt -r s3:https://<vault>:8333/backups \
  restore <snapshot-id> --target /tmp/restore-test
diff -r /tmp/restore-test /original/path   # or compare checksums
```

If an object was hidden behind a delete marker (see above), restore the
specific version: list versions (`kopia` and `restic` both read the
current version by default; the locked version is still in the bucket
and the admin can remove the marker to make it current again). After a
successful drill, delete the scratch restore directory — it is a live
copy of your data on an unprotected filesystem.

## Day-to-day operations

- **Health:** `axonwall-vault-status` (endpoint, bucket lock config,
  object count, disk). `axonwall-vault-provision --verify` re-proves
  the posture live.
- **Clock:** the vault runs chrony. S3 request signing and retention
  dates both depend on the clock — if clients start failing with
  signature errors, check the clock first (`axonwall-vault-status`
  prints the current UTC time).
- **Disk:** vault data lives in `/var/lib/axonwall/vault` (on the
  dedicated device if one was configured). Watch free space: a vault
  that fills up stops accepting writes, and locked versions cannot be
  deleted early to make room. Plan capacity for retention period ×
  ingest rate, plus headroom for delete markers.
- **Logs:** `journalctl -u seaweedfs` (Debian) or
  `/var/log/axonwall/seaweedfs.log` (Alpine).
- **Services (Debian):** `seaweedfs`, `axonwall-vault-firstboot`,
  `axonwall-vault-provision`, `axonwall-console`, `ssh`, `chrony`.
  (Alpine: the same three vault services under OpenRC, plus
  `nftables`.) The S3 gateway is the only network service besides SSH.

## Independent copy

A vault is **one copy**. It protects your backups against a compromised
client, a ransomware run on the backup source, and an operator's
mistake. It does not protect against the substrate threat: the vault's
own disk dying, the building burning, the box being stolen, or someone
getting root on the vault itself. For that threat you need a second,
independent copy:

- a **second vault** (different box, different location), or
- **B2 with Object Lock** (Backblaze B2 supports S3 Object Lock with
  Compliance mode — the same guarantee, on someone else's hardware).

Point the same Kopia/restic clients at both destinations. If the vault
is your only copy, you have an immutable backup and a single point of
failure at the same time.

## Reference

| Item | Value |
| --- | --- |
| S3 endpoint | `https://<vault>:8333` (TLS, appliance-CA leaf) |
| Bucket | `backups` (default; `VAULT_BUCKET` in `/etc/axonwall/vault.env`) |
| Region | `us-east-1` |
| Default retention | Compliance, 30 days (`VAULT_RETENTION_DAYS`) |
| Writer credential | `/etc/axonwall/vault-writer.env` (root, 0600) — the only credential that leaves the box |
| Admin credential | `/etc/axonwall/vault-admin.env` (root, 0600) — stays on the box |
| CA certificate | `/etc/axonwall/certs/ca.crt` (pin this; the leaf renews) |
| S3 identity config | `/etc/axonwall/seaweedfs-s3.json` (root:axonwall-vault, 0640) — never copy off the box |
| Data directory | `/var/lib/axonwall/vault` (0750, axonwall-vault) |
| Operator knobs | `/etc/axonwall/vault.env` (`VAULT_BUCKET`, `VAULT_RETENTION_DAYS`, `VAULT_DATA_DEVICE`, `VAULT_DATA_DEVICE_FORCE`, `VAULT_DATA_FS` on Alpine) |
| Firewall | `/etc/nftables.conf` — default-deny input; only SSH (22) and S3 (8333) admitted |
| Status / verify | `axonwall-vault-status`, `axonwall-vault-provision --verify` |
