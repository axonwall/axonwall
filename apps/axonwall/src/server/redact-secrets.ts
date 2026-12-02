// Shared secret redactor for DesiredState-shaped data.
//
// Moved out of agent.ts: that file starts with 'use server', so every
// export in it is a Server Action — and Server Actions must be async.
// This redactor is synchronous, so exporting it from agent.ts broke the
// Next.js production build ("Server Actions must be async functions").
// A plain module has no such constraint, and it is the shared home the
// Audit D1 follow-up TODO in backup.ts already pointed at: agent.ts,
// gitops-internal.ts, and (eventually) backup.ts all redact with the
// same key pattern, mask, and non-redact list.

export const REDACT_MASK = '********';

const RECURSIVE_SECRET_KEY_PATTERN =
  /(?:password|passphrase|secret|token|salt|apiKey|accessKey|accessKeyId|presharedKey|psk|privateKey|encryptionKey|hmacKey|secretKey|mtlsKey|serverKey|caKey|tlsAuthKey|authKey|authPass|privPass|cryptoPass|webhookUrl|customUpdateUrl|externalDatastoreEndpoint)(?:Base64|Pem)?$/i;
const SENSITIVE_URI_PARAM_PATTERN =
  /^(?:token|secret|password|pass|apikey|api_key|access_key|secret_key|key|sig|signature|auth)$/i;
const NON_REDACT_KEY_NAMES = new Set([
  'keyPreview',
  'publicKey',
  'sshPublicKey',
  'peerPublicKey',
  'passwordPolicy',
  'tokenType',
  'saltLength',
  'keyType',
  'keySize',
]);

function redactCredentialUri(value: string): string {
  if (!value.includes('://')) {
    return value;
  }
  try {
    const parsed = new URL(value);
    if (parsed.username || parsed.password) {
      return REDACT_MASK;
    }
    let changed = false;
    for (const [k] of parsed.searchParams.entries()) {
      if (SENSITIVE_URI_PARAM_PATTERN.test(k)) {
        parsed.searchParams.set(k, REDACT_MASK);
        changed = true;
      }
    }
    return changed ? parsed.toString() : value;
  } catch {
    if (/^[a-zA-Z][a-zA-Z0-9+.-]*:\/\/[^/@\s]+@/.test(value)) {
      return REDACT_MASK;
    }
    return value;
  }
}

export function redactSecretsRecursively(node: unknown, visited = new Set<object>()): void {
  if (!node || typeof node !== 'object') {
    return;
  }
  if (visited.has(node)) {
    return;
  }
  visited.add(node);

  if (Array.isArray(node)) {
    for (let i = 0; i < node.length; i++) {
      const item = node[i];
      if (typeof item === 'string' && item !== REDACT_MASK) {
        node[i] = redactCredentialUri(item);
      } else if (item && typeof item === 'object') {
        redactSecretsRecursively(item, visited);
      }
    }
    return;
  }

  const record = node as Record<string, unknown>;
  for (const [key, val] of Object.entries(record)) {
    if (typeof val === 'string') {
      if (val.length === 0 || val === REDACT_MASK) {
        continue;
      }
      if (!NON_REDACT_KEY_NAMES.has(key) && RECURSIVE_SECRET_KEY_PATTERN.test(key)) {
        record[key] = REDACT_MASK;
      } else {
        record[key] = redactCredentialUri(val);
      }
    } else if (val && typeof val === 'object') {
      redactSecretsRecursively(val, visited);
    }
  }
}
