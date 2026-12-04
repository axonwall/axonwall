import crypto from 'crypto';
import { DesiredStateSchema, type DesiredState } from '@axonwall/lib/schemas';
import { getSession } from './auth';
import { assertActionPermitted, assertInteractiveSession } from './auth-guard';
import { redactDesiredStateSecrets } from './redact-secrets';

const BACKUP_MAGIC = Buffer.from('AXB1'); // Axonwall Encrypted Backup Version 1 (PBKDF2 100k)
const BACKUP_MAGIC_V2 = Buffer.from('AXB2'); // Version 2 (PBKDF2 600k, current OWASP guidance)
const PBKDF2_ITERATIONS_V1 = 100000;
const PBKDF2_ITERATIONS = 600000;

export interface BackupMetadata {
  id: string;
  timestamp: string;
  version: number;
  hostname: string;
  rulesCount: number;
  interfacesCount: number;
  encrypted: boolean;
}

/**
 * Creates an enterprise-grade AES-256-GCM encrypted backup archive of the firewall configuration.
 */
export async function createEncryptedBackup(
  state: DesiredState,
  passphrase: string
): Promise<{ id: string; buffer: Buffer; metadata: BackupMetadata }> {
  const session = await getSession();
  assertInteractiveSession(session);
  assertActionPermitted(session, 'admin');

  if (!passphrase || passphrase.length < 8) {
    throw new Error('Passphrase must be at least 8 characters long for AES-256-GCM encryption');
  }

  const backupId = `axonwall-backup-${new Date().toISOString().replace(/[:.]/g, '-')}`;
  const metadata: BackupMetadata = {
    id: backupId,
    timestamp: new Date().toISOString(),
    version: state.version,
    hostname: state.system.hostname,
    rulesCount: state.rules.length,
    interfacesCount: state.interfaces.length,
    encrypted: true,
  };

  const payload = JSON.stringify({ metadata, state }, null, 2);

  // Derive 256-bit key from passphrase using PBKDF2 with 600,000
  // iterations (audit B-16; version 1 backups used 100,000, see the
  // magic-based dispatch in restoreEncryptedBackup).
  const salt = crypto.randomBytes(16);
  const key = crypto.pbkdf2Sync(passphrase, salt, PBKDF2_ITERATIONS, 32, 'sha256');
  const iv = crypto.randomBytes(12);

  const cipher = crypto.createCipheriv('aes-256-gcm', key, iv);
  const encrypted = Buffer.concat([cipher.update(payload, 'utf8'), cipher.final()]);
  const tag = cipher.getAuthTag();

  // File Layout: [MAGIC: 4B][SALT: 16B][IV: 12B][TAG: 16B][CIPHERTEXT: N B]
  const buffer = Buffer.concat([BACKUP_MAGIC_V2, salt, iv, tag, encrypted]);

  return { id: backupId, buffer, metadata };
}

/**
 * Decrypts and verifies an AES-256-GCM encrypted backup archive.
 */
export async function restoreEncryptedBackup(
  buffer: Buffer,
  passphrase: string
): Promise<{ metadata: BackupMetadata; state: DesiredState; wasV1?: boolean; reencryptedBuffer?: Buffer }> {
  const session = await getSession();
  assertInteractiveSession(session);
  assertActionPermitted(session, 'admin');

  if (buffer.length < 48) {
    throw new Error('Invalid backup file: file truncated or too small');
  }
  if (buffer.length > 10 * 1024 * 1024) {
    throw new Error('Backup file exceeds maximum allowed size (10 MB)');
  }

  const magic = buffer.subarray(0, 4);
  let iterations: number;
  if (magic.equals(BACKUP_MAGIC_V2)) {
    iterations = PBKDF2_ITERATIONS;
  } else if (magic.equals(BACKUP_MAGIC)) {
    iterations = PBKDF2_ITERATIONS_V1;
  } else {
    throw new Error('Invalid backup header: unrecognized magic bytes. Expected AXB1 or AXB2.');
  }

  const salt = buffer.subarray(4, 20);
  const iv = buffer.subarray(20, 32);
  const tag = buffer.subarray(32, 48);
  const ciphertext = buffer.subarray(48);

  const key = crypto.pbkdf2Sync(passphrase, salt, iterations, 32, 'sha256');

  try {
    const decipher = crypto.createDecipheriv('aes-256-gcm', key, iv);
    decipher.setAuthTag(tag);
    const decrypted = Buffer.concat([decipher.update(ciphertext), decipher.final()]);
    const parsed = JSON.parse(decrypted.toString('utf8'));
    const validatedState = DesiredStateSchema.parse(parsed.state);
    if (magic.equals(BACKUP_MAGIC)) {
      // Audit A8: v1 archives still derive their key with only 100k
      // PBKDF2 iterations (v2 uses 600k) and must not be re-planted
      // silently. The restore still succeeds (removing v1 support
      // outright would strand existing backups), but the caller is
      // told — and handed a fresh v2 archive of the same state and
      // passphrase, so it can overwrite the v1 file immediately.
      // TODO(follow-up): drop v1 support after a migration window.
      console.warn(
        '[backup] Restoring a v1 (AXB1) backup — 100k PBKDF2 iterations are deprecated; ' +
          're-encrypting as v2 (600k). Replace the stored backup file with the returned reencryptedBuffer.'
      );
      const reencryptedBuffer = (await createEncryptedBackup(validatedState, passphrase)).buffer;
      return {
        metadata: parsed.metadata,
        state: validatedState,
        wasV1: true,
        reencryptedBuffer,
      };
    }
    return {
      metadata: parsed.metadata,
      state: validatedState,
    };
  } catch (err: any) {
    if (err?.name === 'ZodError') {
      throw new Error(`Corrupted backup archive: state failed schema validation (${err.message})`);
    }
    throw new Error('Decryption failed: incorrect passphrase or corrupted backup archive');
  }
}

/**
 * Formats a clean human-readable GitOps YAML snapshot for automated version control.
 */
export function generateGitOpsSnapshot(state: DesiredState): { filename: string; content: string } {
  const timestamp = new Date().toISOString();
  // Audit D1: redact a clone before serializing — the snapshot is
  // config-only; a rollback cannot restore secrets from it.
  const redacted = redactDesiredStateSecrets(state);
  const content = `# Axonwall GitOps Firewall State Snapshot
# Generated: ${timestamp}
# Hostname: ${state.system.hostname}.${state.system.domain}
# Version: ${state.version}
# NOTE: secrets are redacted (Audit D1) — this snapshot is config-only
# and cannot restore credentials on rollback.

${JSON.stringify(redacted, null, 2)}
`;
  return {
    filename: `axonwall-state-${state.system.hostname}.json`,
    content,
  };
}
