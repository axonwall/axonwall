import { NextRequest, NextResponse } from 'next/server';
import { cookies } from 'next/headers';
import { mintSupabaseToken } from '@axonwall/lib/ldap';
import { getSession } from '@/server/auth';
import { getJwtSecret, SESSION_COOKIE } from '@/server/auth-constants';
import { assertMeshSelfServicePermitted } from '@/server/auth-guard';
import { callAgentApiResponse } from '@/server/agent-client';
import {
  checkPasswordHistory,
  recordPasswordHistoryPassword,
  validateStrongPassword,
} from '@/server/auth-internal';
import { bumpUserSessionEpoch, stampSessionEpoch } from '@/server/session-revocation';
import { checkPluginApiGuard } from '@/server/plugin-guard';

export async function POST(req: NextRequest) {
  try {
    const session = await getSession();
    assertMeshSelfServicePermitted(session);
    const pluginGuard = await checkPluginApiGuard('headscale');
    if (pluginGuard) return pluginGuard;

    if (session.source !== 'local') {
      return NextResponse.json(
        {
          status: 'error',
          error:
            session.source === 'local_admin'
              ? 'Break-glass admin password must be changed from the Console Security modal'
              : 'Password changes for SSO/external directory accounts are managed by your identity provider',
        },
        { status: 403 }
      );
    }

    const body = await req.json().catch(() => ({}));
    const currentPassword = typeof body?.currentPassword === 'string' ? body.currentPassword : '';
    const newPassword = typeof body?.newPassword === 'string' ? body.newPassword : '';
    const confirmPassword = typeof body?.confirmPassword === 'string' ? body.confirmPassword : '';

    if (!currentPassword || !newPassword || !confirmPassword) {
      return NextResponse.json(
        { status: 'error', error: 'All password fields are required' },
        { status: 400 }
      );
    }
    if (newPassword !== confirmPassword) {
      return NextResponse.json(
        { status: 'error', error: 'New password and confirmation do not match' },
        { status: 400 }
      );
    }
    // Audit A7: same 12+ char / 3-of-4-classes / no-reuse policy as
    // the break-glass admin password (auth-internal.ts).
    const policyError = validateStrongPassword(newPassword, currentPassword);
    if (policyError) {
      return NextResponse.json({ status: 'error', error: policyError }, { status: 400 });
    }
    // Audit A7: reject reuse of any of the last 5 passwords (history
    // store in auth-internal.ts). Checked here, alongside the policy
    // check, before the daemon call — the same point at which
    // validateStrongPassword already rejects the current password, so
    // this adds no new oracle class: the daemon is the only place the
    // current password is verified, and verification and change are a
    // single daemon call with no verify-only endpoint.
    const historyError = checkPasswordHistory(newPassword, session.username, session.source);
    if (historyError) {
      return NextResponse.json({ status: 'error', error: historyError }, { status: 400 });
    }
    if (/[\r\n\x00]/.test(currentPassword)) {
      return NextResponse.json(
        { status: 'error', error: 'Password contains invalid control characters' },
        { status: 400 }
      );
    }

    const daemonRes = await callAgentApiResponse<{ success?: boolean; message?: string; error?: string }>(
      '/v1/system/users/change-password',
      'POST',
      {
        username: session.username,
        currentPassword,
        newPassword,
      }
    );

    if (!daemonRes) {
      return NextResponse.json(
        { status: 'error', error: 'Daemon unavailable: could not update password' },
        { status: 503 }
      );
    }
    if (!daemonRes.success) {
      const msg = daemonRes.error || daemonRes.message || 'Password update failed';
      const isAuthErr = /invalid credentials|verification failed|locked/i.test(msg);
      return NextResponse.json(
        { status: 'error', error: msg },
        { status: isAuthErr ? 401 : 400 }
      );
    }

    // Audit A7: record the outgoing password in history now that the
    // daemon change has succeeded, so reuse is rejected next time.
    // Rotation is best-effort (logged server-side on failure) and never
    // fails a change that already succeeded.
    recordPasswordHistoryPassword(session.username, session.source, currentPassword);

    // Audit A1: this route only serves 'local' sessions, so pass the
    // session's source to revoke the right epoch key.
    bumpUserSessionEpoch(session.username, session.source);
    const freshSession = { ...session };
    stampSessionEpoch(freshSession);
    const freshToken = await mintSupabaseToken(freshSession, getJwtSecret());
    const cookieStore = await cookies();
    cookieStore.set(SESSION_COOKIE, freshToken, {
      httpOnly: true,
      secure: process.env.NODE_ENV === 'production' && process.env.AXONWALL_INSECURE_HTTP !== '1',
      sameSite: 'lax',
      path: '/',
      maxAge: 8 * 3600,
    });

    return NextResponse.json({
      status: 'ok',
      message: daemonRes.message || 'Password updated successfully',
    });
  } catch (err: any) {
    const msg = err?.message || 'Password update failed';
    const status = msg === 'Unauthorized' ? 401 : msg.startsWith('Forbidden') ? 403 : 400;
    return NextResponse.json({ status: 'error', error: msg }, { status });
  }
}
