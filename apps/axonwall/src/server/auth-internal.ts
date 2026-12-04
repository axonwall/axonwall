import * as crypto from 'node:crypto';
import * as fs from 'node:fs';
import * as net from 'node:net';
import * as path from 'node:path';

import {
  authenticateLdap,
  authenticateLocalAdmin,
  type LdapConfig,
  type AuthResult,
} from '@axonwall/lib/ldap';
import { type UserSession, DEFAULT_ROLES } from '@axonwall/lib/rbac';
import { callAgentApi } from './agent-client';
import {
  ensureDevRuntimeBootstrapped,
  getEtcConfigDir,
  getPersistConfigDir,
  getStateDir,
  isDevRuntime,
} from './dev-paths';
import { passwordChangeRequiredNow } from './auth-guard';
import { stampSessionEpoch } from './session-revocation';

export const LDAP_CONFIG: LdapConfig = {
  url: process.env.LDAP_URL || 'ldap://127.0.0.1:389',
  baseDn: process.env.LDAP_BASE_DN || 'dc=axonwall,dc=local',
  bindDn: process.env.LDAP_BIND_DN || 'cn=admin,dc=axonwall,dc=local',
  bindPassword: process.env.LDAP_BIND_PASSWORD || '',
  userSearchFilter: process.env.LDAP_USER_FILTER || '(&(objectClass=inetOrgPerson)(uid={{username}}))',
  groupSearchFilter: process.env.LDAP_GROUP_FILTER || '(&(objectClass=groupOfNames)(member={{userDn}}))',
  groupRoleMap: {
    admins: 'admin',
    operators: 'operator',
    auditors: 'readonly',
    'axonwall-admin': 'admin',
    'axonwall-operator': 'operator',
    'axonwall-readonly': 'readonly',
    'axonwall-vpn': 'vpn_user',
    vpn: 'vpn_user',
  },
};

function getMfaEnvPaths(): string[] {
  return Array.from(
    new Set([path.join(getPersistConfigDir(), 'mfa.env'), path.join(getEtcConfigDir(), 'mfa.env')])
  );
}

export function writeAuthFileSafe(filePath: string, content: string, mode = 0o600): void {
  const dir = path.dirname(filePath);
  if (!fs.existsSync(dir)) {
    fs.mkdirSync(dir, { recursive: true, mode: 0o775 });
  }
  const base = path.basename(filePath);
  const tmpPath = path.join(dir, `.${base}.${process.pid}.${crypto.randomBytes(6).toString('hex')}.tmp`);
  let fd: number | null = null;
  try {
    fd = fs.openSync(tmpPath, 'wx', mode);
    fs.writeFileSync(fd, content, 'utf8');
    try {
      fs.fsyncSync(fd);
    } catch {}
    fs.closeSync(fd);
    fd = null;
    try {
      fs.chmodSync(tmpPath, mode);
    } catch {}
    fs.renameSync(tmpPath, filePath);
  } catch (err) {
    if (fd !== null) {
      try {
        fs.closeSync(fd);
      } catch {}
    }
    try {
      if (fs.existsSync(tmpPath)) {
        fs.unlinkSync(tmpPath);
      }
    } catch {}
    throw err;
  }
}

export function readMfaEnv(): Map<string, string> {
  const values = new Map<string, string>();
  for (const mfaPath of getMfaEnvPaths()) {
    try {
      if (!fs.existsSync(mfaPath)) continue;
      for (const line of fs.readFileSync(mfaPath, 'utf-8').split('\n')) {
        const trimmed = line.trim();
        const eq = trimmed.indexOf('=');
        if (eq > 0 && !values.has(trimmed.substring(0, eq))) {
          values.set(trimmed.substring(0, eq), trimmed.substring(eq + 1));
        }
      }
    } catch {}
  }
  return values;
}

function normalizeIpLiteral(raw: string | null | undefined): string {
  if (!raw) return '';
  const trimmed = raw.trim();
  if (!trimmed) return '';
  const stripped =
    trimmed.startsWith('::ffff:') && net.isIPv4(trimmed.slice(7)) ? trimmed.slice(7) : trimmed;
  return net.isIP(stripped) ? stripped : '';
}

/**
 * Extracts a client IP from request headers only when behind an explicitly
 * trusted reverse proxy (`AXONWALL_TRUST_PROXY=1` or `true`), mirroring the
 * proxy gate in `middleware.ts` and `oidc.ts`.
 */
export function extractClientIpFromHeaders(reqHeaders: Pick<Headers, 'get'>): string | undefined {
  const trustProxy =
    process.env.AXONWALL_TRUST_PROXY === '1' || process.env.AXONWALL_TRUST_PROXY === 'true';
  if (!trustProxy) {
    return undefined;
  }
  const rawXff = reqHeaders.get('x-forwarded-for');
  if (rawXff) {
    const parts = rawXff
      .split(',')
      .map((p) => normalizeIpLiteral(p))
      .filter(Boolean);
    const rightmost = parts[parts.length - 1];
    if (rightmost) return rightmost;
  }
  const realIp = normalizeIpLiteral(reqHeaders.get('x-real-ip'));
  return realIp || undefined;
}

/**
 * Resolves the local admin TOTP secret, always preferring on-disk mfa.env
 * over process.env. An explicit LOCAL_ADMIN_MFA_DISABLED=1 marker in mfa.env
 * suppresses process.env.LOCAL_ADMIN_MFA_SECRET (without being tripped by
 * per-user MFA_SECRET_LOCAL_* / MFA_SECRET_LDAP_* or LAST_STEP entries).
 */
export function getMfaSecret(): string | undefined {
  const mfaEnv = readMfaEnv();
  const disabled = mfaEnv.get('LOCAL_ADMIN_MFA_DISABLED')?.trim().toLowerCase();
  if (disabled === '1' || disabled === 'true') {
    return undefined;
  }
  const diskSecret = mfaEnv.get('LOCAL_ADMIN_MFA_SECRET')?.trim();
  if (diskSecret) {
    return diskSecret;
  }
  return process.env.LOCAL_ADMIN_MFA_SECRET?.trim() || undefined;
}

export function writeMfaEnv(updates: Record<string, string | undefined>): void {
  const values = readMfaEnv();
  for (const [k, v] of Object.entries(updates)) {
    if (v === undefined) values.delete(k);
    else values.set(k, v);
  }
  const entries = [...values.entries()].map(([k, v]) => `${k}=${v}`);
  const content = entries.length > 0 ? entries.join('\n') + '\n' : '';
  let written = 0;
  let lastErr: unknown;
  for (const mfaPath of getMfaEnvPaths()) {
    try {
      writeAuthFileSafe(mfaPath, content, 0o600);
      written += 1;
    } catch (err) {
      lastErr = err;
    }
  }
  if (written === 0) {
    throw lastErr instanceof Error
      ? lastErr
      : new Error('Unable to persist mfa.env to any configured axonwall directory');
  }
}

export function disableLocalAdminMfa(): void {
  writeMfaEnv({
    LOCAL_ADMIN_MFA_DISABLED: '1',
    LOCAL_ADMIN_MFA_SECRET: undefined,
    LOCAL_ADMIN_MFA_LAST_STEP: undefined,
  });
}

export function totpPlugins() {
  const { NobleCryptoPlugin, ScureBase32Plugin } = require('otplib');
  return { crypto: new NobleCryptoPlugin(), base32: new ScureBase32Plugin() };
}

// Audit A3: per-user MFA secrets for 'local' and 'ldap' accounts, stored
// in mfa.env alongside the break-glass admin's LOCAL_ADMIN_MFA_SECRET.
// Keys encode the normalized lowercase username bijectively in uppercase hex
// so usernames differing only in punctuation (e.g. alice-bob vs alice_bob vs
// alice.bob) never collide.
function userMfaKey(username: string, source: string, kind: 'SECRET' | 'LAST_STEP'): string {
  const norm = username.trim().toLowerCase();
  const hexUser = Buffer.from(norm, 'utf8').toString('hex').toUpperCase();
  const safeSource = source.trim().toUpperCase().replace(/[^A-Z0-9]/g, '_');
  return `MFA_${kind}_${safeSource}_${hexUser}`;
}

export function userMfaLastStepKey(username: string, source: string): string {
  return userMfaKey(username, source, 'LAST_STEP');
}

export function getUserMfaSecret(username: string, source: string): string | undefined {
  if (source === 'local_admin') return getMfaSecret();
  const secret = readMfaEnv().get(userMfaKey(username, source, 'SECRET'));
  return secret && secret.trim() ? secret.trim() : undefined;
}

export function writeUserMfaSecret(username: string, source: string, secret: string): void {
  const cleanSecret = secret.trim();
  if (source === 'local_admin') {
    if (!cleanSecret) {
      disableLocalAdminMfa();
      return;
    }
    writeMfaEnv({
      LOCAL_ADMIN_MFA_SECRET: cleanSecret,
      LOCAL_ADMIN_MFA_LAST_STEP: '0',
      LOCAL_ADMIN_MFA_DISABLED: undefined,
    });
    return;
  }
  if (!cleanSecret) {
    writeMfaEnv({
      [userMfaKey(username, source, 'SECRET')]: undefined,
      [userMfaKey(username, source, 'LAST_STEP')]: undefined,
    });
    return;
  }
  writeMfaEnv({
    [userMfaKey(username, source, 'SECRET')]: cleanSecret,
    [userMfaKey(username, source, 'LAST_STEP')]: '0',
  });
}

export async function verifyTotpCode(
  secret: string,
  token: string,
  lastStepKey = 'LOCAL_ADMIN_MFA_LAST_STEP'
): Promise<boolean> {
  const { verify } = require('otplib');
  const lastStep = Number(readMfaEnv().get(lastStepKey) || 0);
  const options: Record<string, unknown> = { secret, token, ...totpPlugins(), epochTolerance: 30 };
  if (lastStep > 0) options.afterTimeStep = lastStep;
  const result = await verify(options);
  if (!result.valid) return false;
  if (typeof result.timeStep === 'number' && result.timeStep > lastStep) {
    try {
      writeMfaEnv({ [lastStepKey]: String(result.timeStep) });
    } catch {}
  }
  return true;
}

// Audit A7: shared password-strength rule for the break-glass admin
// (auth.ts) and self-service directory passwords (mesh/self/password).
// Minimum 12 characters, at least 3 of 4 character classes, never the
// current password again, never containing the default 'axonwall'.
// There is no password-history store yet, so reuse is checked only
// against the current password; a history store is a follow-up.
export function validateStrongPassword(password: string, currentPassword?: string): string | null {
  if (typeof password !== 'string' || password.length < 12) {
    return 'New password must be at least 12 characters long';
  }
  if (/[\r\n\x00]/.test(password)) {
    return 'Password contains invalid control characters';
  }
  const classes = [
    /[a-z]/.test(password),
    /[A-Z]/.test(password),
    /[0-9]/.test(password),
    /[^a-zA-Z0-9]/.test(password),
  ].filter(Boolean).length;
  if (classes < 3) {
    return 'New password must use at least 3 of: lowercase, uppercase, digits, symbols';
  }
  if (password.toLowerCase().includes('axonwall')) {
    return 'You cannot reuse the default password';
  }
  if (currentPassword && password === currentPassword) {
    return 'New password must be different from the current password';
  }
  return null;
}

const LOGIN_MAX_FAILURES = 5;
const LOGIN_LOCKOUT_MS = 5 * 60 * 1000;
const LOGIN_FAILURE_MAX_ENTRIES = 2000;
const loginFailures = new Map<string, { count: number; lockedUntil: number; lastAttemptAt: number }>();
const loginChains = new Map<string, Promise<void>>();
const loginInFlightCounts = new Map<string, number>();

// Audit A4: the same counter, keyed by client IP. A per-username lockout
// alone lets an attacker spray one password across thousands of
// usernames (and lets anyone lock the break-glass admin out at will);
// a per-IP lockout throttles the spray itself. The IP is supplied by
// extractClientIpFromHeaders (when AXONWALL_TRUST_PROXY=1/true).
const loginIpFailures = new Map<string, { count: number; lockedUntil: number; lastAttemptAt: number }>();
const loginIpInFlightCounts = new Map<string, number>();

export type AuthAttemptResult = AuthResult & { statusCode?: number };

export function resetLoginFailuresForTests(): void {
  loginFailures.clear();
  loginIpFailures.clear();
  loginInFlightCounts.clear();
  loginIpInFlightCounts.clear();
  loginChains.clear();
}

function pruneExpiredLoginFailures(now: number) {
  for (const [k, rec] of loginFailures) {
    const expiredLockout = rec.lockedUntil > 0 && rec.lockedUntil <= now;
    const staleUnlocked = rec.lockedUntil === 0 && now - rec.lastAttemptAt >= LOGIN_LOCKOUT_MS;
    if (expiredLockout || staleUnlocked) {
      loginFailures.delete(k);
    }
  }
  for (const [k, rec] of loginIpFailures) {
    const expiredLockout = rec.lockedUntil > 0 && rec.lockedUntil <= now;
    const staleUnlocked = rec.lockedUntil === 0 && now - rec.lastAttemptAt >= LOGIN_LOCKOUT_MS;
    if (expiredLockout || staleUnlocked) {
      loginIpFailures.delete(k);
    }
  }
}

// Audit A4: lockout state used to live only in a process-local Map, so
// a restart cleared every lockout. Persist it (best-effort) to the
// same state/etc dirs as the session-epoch files, mirroring the
// appliance's other file-backed auth state. A disk failure must never
// break login itself, so all of this swallows errors.
type LoginFailureRecord = { count: number; lockedUntil: number; lastAttemptAt: number };

function getLoginFailurePaths(): string[] {
  return Array.from(
    new Set([
      path.join(getStateDir(), 'login-failures.json'),
      path.join(getEtcConfigDir(), 'login-failures.json'),
    ])
  );
}

function loadLoginFailuresFromDisk(): void {
  const now = Date.now();
  for (const p of getLoginFailurePaths()) {
    try {
      const parsed = JSON.parse(fs.readFileSync(p, 'utf-8')) as {
        users?: Record<string, LoginFailureRecord>;
        ips?: Record<string, LoginFailureRecord>;
      };
      if (!parsed || typeof parsed !== 'object') continue;
      for (const [mapName, target] of [
        ['users', loginFailures],
        ['ips', loginIpFailures],
      ] as const) {
        const records = parsed[mapName];
        if (!records || typeof records !== 'object') continue;
        for (const [k, rec] of Object.entries(records)) {
          if (!rec || typeof rec.count !== 'number' || typeof rec.lockedUntil !== 'number') continue;
          if (rec.lockedUntil > 0 && rec.lockedUntil <= now) continue;
          const existing = target.get(k);
          if (!existing || rec.lockedUntil > existing.lockedUntil || rec.count > existing.count) {
            target.set(k, {
              count: rec.count,
              lockedUntil: rec.lockedUntil,
              lastAttemptAt: rec.lastAttemptAt || now,
            });
          }
        }
      }
    } catch {}
  }
  pruneExpiredLoginFailures(now);
}

function persistLoginFailures(): void {
  try {
    pruneExpiredLoginFailures(Date.now());
    const payload =
      JSON.stringify({
        users: Object.fromEntries(loginFailures),
        ips: Object.fromEntries(loginIpFailures),
      }) + '\n';
    for (const p of getLoginFailurePaths()) {
      try {
        writeAuthFileSafe(p, payload, 0o660);
      } catch {}
    }
  } catch {}
}

async function withSerializedAuthKey<T>(key: string, fn: () => Promise<T>): Promise<T> {
  const prev = loginChains.get(key) ?? Promise.resolve();
  let release!: () => void;
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  const tail = prev.then(
    () => gate,
    () => gate
  );
  loginChains.set(key, tail);
  await prev;
  try {
    return await fn();
  } finally {
    release();
    if (loginChains.get(key) === tail) {
      loginChains.delete(key);
    }
  }
}

export async function performAuthentication(
  username: string,
  password: string,
  totpCode?: string,
  // Audit A4: client IP for the per-IP lockout (login route supplies
  // it; server actions pass undefined). Never trust it for identity —
  // it only throttles guessing.
  clientIp?: string
): Promise<AuthAttemptResult> {
  if (typeof username !== 'string' || typeof password !== 'string') {
    return { success: false, error: 'Username and password are required' };
  }
  const key = username.toLowerCase();
  const ipKey = typeof clientIp === 'string' && clientIp.trim() ? clientIp.trim() : undefined;
  const now = Date.now();
  // Audit A4: reload persisted lockouts so a restart does not clear them.
  loadLoginFailuresFromDisk();
  pruneExpiredLoginFailures(now);

  const initialRecord = loginFailures.get(key);
  if (initialRecord && initialRecord.lockedUntil > now) {
    return {
      success: false,
      statusCode: 429,
      error: 'Too many failed sign-in attempts. Try again in a few minutes.',
    };
  }
  // Audit A4: per-IP lockout, checked alongside the per-username one.
  const initialIpRecord = ipKey ? loginIpFailures.get(ipKey) : undefined;
  if (initialIpRecord && initialIpRecord.lockedUntil > now) {
    return {
      success: false,
      statusCode: 429,
      error: 'Too many failed sign-in attempts. Try again in a few minutes.',
    };
  }
  if (!initialRecord && loginFailures.size >= LOGIN_FAILURE_MAX_ENTRIES) {
    return {
      success: false,
      statusCode: 429,
      error: 'Too many authentication attempts. Try again in a few minutes.',
    };
  }
  if (ipKey && !initialIpRecord && loginIpFailures.size >= LOGIN_FAILURE_MAX_ENTRIES) {
    return {
      success: false,
      statusCode: 429,
      error: 'Too many authentication attempts. Try again in a few minutes.',
    };
  }

  const activeCount = initialRecord && initialRecord.lockedUntil === 0 ? initialRecord.count : 0;
  const inFlight = loginInFlightCounts.get(key) ?? 0;
  if (!loginInFlightCounts.has(key) && loginInFlightCounts.size >= LOGIN_FAILURE_MAX_ENTRIES) {
    return {
      success: false,
      statusCode: 429,
      error: 'Too many authentication attempts. Try again in a few minutes.',
    };
  }
  if (activeCount + inFlight >= LOGIN_MAX_FAILURES) {
    return {
      success: false,
      statusCode: 429,
      error: 'Too many failed sign-in attempts. Try again in a few minutes.',
    };
  }

  const ipActiveCount = initialIpRecord && initialIpRecord.lockedUntil === 0 ? initialIpRecord.count : 0;
  const ipInFlight = ipKey ? (loginIpInFlightCounts.get(ipKey) ?? 0) : 0;
  if (ipKey) {
    if (!loginIpInFlightCounts.has(ipKey) && loginIpInFlightCounts.size >= LOGIN_FAILURE_MAX_ENTRIES) {
      return {
        success: false,
        statusCode: 429,
        error: 'Too many authentication attempts. Try again in a few minutes.',
      };
    }
    if (ipActiveCount + ipInFlight >= LOGIN_MAX_FAILURES) {
      return {
        success: false,
        statusCode: 429,
        error: 'Too many failed sign-in attempts. Try again in a few minutes.',
      };
    }
  }

  loginInFlightCounts.set(key, inFlight + 1);
  if (ipKey) {
    loginIpInFlightCounts.set(ipKey, ipInFlight + 1);
  }
  try {
    return await withSerializedAuthKey(key, async () => {
      const preNow = Date.now();
      pruneExpiredLoginFailures(preNow);
      const currentRec = loginFailures.get(key);
      if (currentRec && currentRec.lockedUntil > preNow) {
        return {
          success: false,
          statusCode: 429,
          error: 'Too many failed sign-in attempts. Try again in a few minutes.',
        };
      }
      const currentIpRec = ipKey ? loginIpFailures.get(ipKey) : undefined;
      if (currentIpRec && currentIpRec.lockedUntil > preNow) {
        return {
          success: false,
          statusCode: 429,
          error: 'Too many failed sign-in attempts. Try again in a few minutes.',
        };
      }
      if (!currentRec && loginFailures.size >= LOGIN_FAILURE_MAX_ENTRIES) {
        return {
          success: false,
          statusCode: 429,
          error: 'Too many authentication attempts. Try again in a few minutes.',
        };
      }
      if (ipKey && !currentIpRec && loginIpFailures.size >= LOGIN_FAILURE_MAX_ENTRIES) {
        return {
          success: false,
          statusCode: 429,
          error: 'Too many authentication attempts. Try again in a few minutes.',
        };
      }

      const result = await performAuthenticationInner(username, password, totpCode);
      const postNow = Date.now();
      const latestRecord = loginFailures.get(key);
      if (latestRecord && latestRecord.lockedUntil > postNow) {
        return {
          success: false,
          statusCode: 429,
          error: 'Too many failed sign-in attempts. Try again in a few minutes.',
        };
      }
      const latestIpRecord = ipKey ? loginIpFailures.get(ipKey) : undefined;
      if (latestIpRecord && latestIpRecord.lockedUntil > postNow) {
        return {
          success: false,
          statusCode: 429,
          error: 'Too many failed sign-in attempts. Try again in a few minutes.',
        };
      }
      if (result.success) {
        loginFailures.delete(key);
        // Audit A4: a success clears the username lockout (existing
        // behaviour) and persists that clearing; the per-IP record is
        // deliberately NOT cleared — one valid login must not reset
        // the spray throttle for every other username from that IP.
        persistLoginFailures();
      } else {
        pruneExpiredLoginFailures(postNow);
        if (!loginFailures.has(key) && loginFailures.size >= LOGIN_FAILURE_MAX_ENTRIES) {
          return {
            success: false,
            statusCode: 429,
            error: 'Too many authentication attempts. Try again in a few minutes.',
          };
        }
        if (ipKey && !loginIpFailures.has(ipKey) && loginIpFailures.size >= LOGIN_FAILURE_MAX_ENTRIES) {
          return {
            success: false,
            statusCode: 429,
            error: 'Too many authentication attempts. Try again in a few minutes.',
          };
        }
        // W-M4: once a prior lockout expires (lockedUntil > 0 && lockedUntil <= postNow),
        // reset the failure counter instead of immediately re-locking on the next typo.
        const freshLatest = loginFailures.get(key);
        const activeUnexpiredCount =
          freshLatest && freshLatest.lockedUntil === 0 ? freshLatest.count : 0;
        const count = activeUnexpiredCount + 1;
        loginFailures.delete(key);
        loginFailures.set(key, {
          count,
          lockedUntil: count >= LOGIN_MAX_FAILURES ? postNow + LOGIN_LOCKOUT_MS : 0,
          lastAttemptAt: postNow,
        });
        // Audit A4: the same failure counts against the client IP, so
        // spraying many usernames from one IP trips the IP lockout
        // even though no single username reaches 5 failures.
        if (ipKey) {
          const ipLatest = loginIpFailures.get(ipKey);
          const ipStillLocked = Boolean(ipLatest && ipLatest.lockedUntil > postNow);
          const ipActiveCountNow =
            ipLatest && (ipLatest.lockedUntil === 0 || ipStillLocked) ? ipLatest.count : 0;
          const ipCount = ipActiveCountNow + 1;
          const computedLockUntil = ipCount >= LOGIN_MAX_FAILURES ? postNow + LOGIN_LOCKOUT_MS : 0;
          const lockedUntil = ipStillLocked
            ? Math.max(ipLatest!.lockedUntil, computedLockUntil)
            : computedLockUntil;
          loginIpFailures.delete(ipKey);
          loginIpFailures.set(ipKey, {
            count: ipCount,
            lockedUntil,
            lastAttemptAt: postNow,
          });
        }
        persistLoginFailures();
      }
      return result;
    });
  } finally {
    const remaining = (loginInFlightCounts.get(key) ?? 1) - 1;
    if (remaining <= 0) {
      loginInFlightCounts.delete(key);
    } else {
      loginInFlightCounts.set(key, remaining);
    }
    if (ipKey) {
      const ipRemaining = (loginIpInFlightCounts.get(ipKey) ?? 1) - 1;
      if (ipRemaining <= 0) {
        loginIpInFlightCounts.delete(ipKey);
      } else {
        loginIpInFlightCounts.set(ipKey, ipRemaining);
      }
    }
  }
}

async function performAuthenticationInner(
  username: string,
  password: string,
  totpCode?: string
): Promise<AuthResult> {
  if (!username || !password) {
    return { success: false, error: 'Username and password are required' };
  }

  if (isDevRuntime()) {
    ensureDevRuntimeBootstrapped();
  }

  let localAdminUser = process.env.LOCAL_ADMIN_USER || 'admin';
  let localAdminPass = process.env.LOCAL_ADMIN_PASSWORD || '';

  const adminEnvPaths = Array.from(
    new Set([path.join(getPersistConfigDir(), 'admin.env'), path.join(getEtcConfigDir(), 'admin.env')])
  );
  for (const adminEnvPath of adminEnvPaths) {
    try {
      if (fs.existsSync(adminEnvPath)) {
        const content = fs.readFileSync(adminEnvPath, 'utf-8');
        for (const line of content.split('\n')) {
          const trimmed = line.trim();
          if (trimmed.startsWith('LOCAL_ADMIN_USER=')) {
            localAdminUser = trimmed.substring('LOCAL_ADMIN_USER='.length);
          } else if (trimmed.startsWith('LOCAL_ADMIN_PASSWORD=')) {
            localAdminPass = trimmed.substring('LOCAL_ADMIN_PASSWORD='.length);
          }
        }
        if (localAdminPass) break;
      }
    } catch {}
  }

  if (username === localAdminUser) {
    if (!localAdminPass) {
      return { success: false, error: 'Local administrator account is not configured' };
    }
    const authRes = authenticateLocalAdmin(username, password, localAdminUser, localAdminPass);
    if (!authRes.success) {
      return { success: false, error: 'Invalid username or password' };
    }

    const mfaSecret = getMfaSecret();
    if (mfaSecret && authRes.success) {
      if (!totpCode) {
        return { success: false, error: 'MFA Code (TOTP) is required for this account' };
      }
      if (!(await verifyTotpCode(mfaSecret, totpCode))) {
        return { success: false, error: 'Invalid MFA Code' };
      }
    }
    if (authRes.session) {
      authRes.session.passwordChangeRequired = passwordChangeRequiredNow();
      stampSessionEpoch(authRes.session);
    }
    return authRes;
  }

  try {
    const localUserAuth = await callAgentApi<{
      success: boolean;
      username: string;
      applianceRole: 'admin' | 'operator' | 'readonly' | 'vpn_user' | 'os_only';
      groups: string[];
      message?: string;
    }>('/v1/system/users/auth', 'POST', { username, password }, 2500);

    if (localUserAuth && localUserAuth.success) {
      const role = localUserAuth.applianceRole;
      if (role === 'os_only') {
        return { success: false, error: 'Local Linux user does not have Web Console administrative privileges' };
      }
      // Audit A3: MFA used to be checked only for the break-glass
      // admin. Directory (daemon-local) admins/operators with an
      // enrolled per-user TOTP secret must present it too; accounts
      // with no enrolment are unaffected until they enrol.
      if (role === 'admin' || role === 'operator') {
        const userMfaSecret = getUserMfaSecret(username, 'local');
        if (userMfaSecret) {
          if (!totpCode) {
            return { success: false, error: 'MFA Code (TOTP) is required for this account' };
          }
          if (!(await verifyTotpCode(userMfaSecret, totpCode, userMfaLastStepKey(username, 'local')))) {
            return { success: false, error: 'Invalid MFA Code' };
          }
        }
      }
      const roleDef = DEFAULT_ROLES[role];
      const privileges = roleDef ? Array.from(roleDef.privileges) : [];
      const session: UserSession = {
        userId: `local:${username}`,
        username,
        displayName: username,
        source: 'local',
        roles: [role],
        privileges,
        exp: Math.floor(Date.now() / 1000) + 8 * 3600,
      };
      stampSessionEpoch(session);
      return { success: true, session };
    }
  } catch {
    // Daemon auth check failed or timed out, continue to LDAP fallback
  }

  const isLdapEnabled =
    process.env.LDAP_ENABLED === 'true' ||
    (process.env.LDAP_URL ? !process.env.LDAP_URL.includes('127.0.0.1:389') : false);

  if (isLdapEnabled) {
    if (!LDAP_CONFIG.bindPassword) {
      return { success: false, error: 'LDAP is enabled but LDAP_BIND_PASSWORD is not configured on this appliance' };
    }
    try {
      const ldapRes = await authenticateLdap(LDAP_CONFIG, username, password);
      if (ldapRes.session) {
        // Audit A3: same per-user MFA rule as daemon-local accounts —
        // LDAP admins/operators with an enrolled TOTP secret must
        // present it; unenrolled accounts are unaffected until enrolment.
        const roles = ldapRes.session.roles || [];
        if (roles.includes('admin') || roles.includes('operator')) {
          const userMfaSecret = getUserMfaSecret(username, 'ldap');
          if (userMfaSecret) {
            if (!totpCode) {
              return { success: false, error: 'MFA Code (TOTP) is required for this account' };
            }
            if (
              !(await verifyTotpCode(userMfaSecret, totpCode, userMfaLastStepKey(username, 'ldap')))
            ) {
              return { success: false, error: 'Invalid MFA Code' };
            }
          }
        }
        stampSessionEpoch(ldapRes.session);
      }
      return ldapRes;
    } catch (err: any) {
      // Audit A5: never echo directory internals to the client — the
      // specific reason is a server-side log line only.
      console.error(`LDAP authentication failed for ${username}: ${err?.message || err}`);
      return { success: false, error: 'Invalid username or password' };
    }
  }

  return { success: false, error: 'Invalid username or password' };
}
