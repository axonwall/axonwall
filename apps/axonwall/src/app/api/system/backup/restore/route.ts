import { NextRequest, NextResponse } from 'next/server';
import { getSession } from '@/server/auth';
import { assertActionPermitted, assertInteractiveSession } from '@/server/auth-guard';
import { restoreEncryptedBackup, sanitizeBackupId } from '@/server/backup';
import { applyDesiredState } from '@/server/agent';
import { DesiredStateSchema } from '@axonwall/lib/schemas';

export async function POST(request: NextRequest) {
  const session = await getSession();
  try {
    assertInteractiveSession(session);
    assertActionPermitted(session, 'admin');
  } catch (err: unknown) {
    const msg = err instanceof Error ? err.message : 'Unauthorized';
    return NextResponse.json(
      { success: false, error: msg },
      { status: msg === 'Unauthorized' ? 401 : 403 }
    );
  }

  try {
    const formData = await request.formData();
    const file = formData.get('file') as File | null;
    const passphrase = formData.get('passphrase') as string;

    if (!file) {
      return NextResponse.json({ success: false, error: 'No backup file provided' }, { status: 400 });
    }

    if (file.size > 10 * 1024 * 1024) {
      return NextResponse.json(
        { success: false, error: 'Backup file exceeds maximum allowed size (10 MB)' },
        { status: 413 }
      );
    }

    if (!passphrase) {
      return NextResponse.json({ success: false, error: 'Passphrase is required for decryption' }, { status: 400 });
    }

    const arrayBuffer = await file.arrayBuffer();
    const buffer = Buffer.from(arrayBuffer);

    // Audit A8 (#196): restoreEncryptedBackup returns wasV1 + a fresh v2
    // reencryptedBuffer for v1 (AXB1, 100k PBKDF2) archives. The previous
    // code destructured only { metadata, state }, silently dropping both,
    // so the weak v1 archive stayed in use. There is no server-side stored
    // backup file in this flow — the archive arrives as an operator upload
    // and lives on the operator's machine — so the server cannot overwrite
    // it directly. Instead the v2 archive is returned in the response (only
    // when wasV1 is true) so the operator/client can replace the stored v1
    // copy with it. The deprecation warning is still logged by
    // restoreEncryptedBackup in @/server/backup.
    const {
      metadata,
      state,
      wasV1,
      reencryptedBuffer,
      reencryptedBackupId,
      reencryptionSkippedReason,
    } = await restoreEncryptedBackup(buffer, passphrase);
    const parsedState = DesiredStateSchema.parse(state);
    await applyDesiredState(parsedState, 120);

    const safeBackupId = sanitizeBackupId(reencryptedBackupId ?? metadata?.id);
    return NextResponse.json(
      {
        success: true,
        message:
          wasV1 === true
            ? reencryptedBuffer
              ? `Successfully decrypted, validated, and applied backup ${metadata.id}. ` +
                'This was a deprecated v1 (100k PBKDF2) archive; a re-encrypted v2 (600k) replacement is ready to download. ' +
                'Save the v2 backup and delete the legacy v1 copy.'
              : `Successfully decrypted, validated, and applied backup ${metadata.id}. ` +
                (reencryptionSkippedReason ||
                  'This was a deprecated v1 archive; export a new v2 backup with at least an 8-character passphrase.')
            : `Successfully decrypted, validated, and applied backup ${metadata.id}.`,
        metadata,
        wasV1: wasV1 === true,
        ...(reencryptionSkippedReason ? { reencryptionSkippedReason } : {}),
        // Only present for v1 restores, when a re-encrypted v2 archive exists.
        ...(wasV1 === true && reencryptedBuffer
          ? {
              reencryptedBackupBase64: reencryptedBuffer.toString('base64'),
              reencryptedBackupFilename: `${safeBackupId}.axb`,
            }
          : {}),
        stateSummary: {
          hostname: parsedState.system.hostname,
          rulesCount: parsedState.rules.length,
          interfacesCount: parsedState.interfaces.length,
        },
      },
      { headers: { 'Cache-Control': 'no-store' } }
    );
  } catch (err: any) {
    const msg = err?.message || 'Restore failed';
    const status = /too many requests|rate limit/i.test(msg)
      ? 429
      : /timed out/i.test(msg)
        ? 504
        : /unreachable|unavailable/i.test(msg)
          ? 503
          : 400;
    return NextResponse.json(
      { success: false, error: msg },
      { status, headers: { 'Cache-Control': 'no-store' } }
    );
  }
}
