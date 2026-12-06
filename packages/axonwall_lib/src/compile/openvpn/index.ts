import type { OpenVpnConfig, OpenVpnServer } from '../../schemas/index.js';

export interface CompiledOpenVpnServer {
  name: string;
  devName: string;
  serverConf: string;
  ccdFiles: Record<string, string>; // filename -> content
  pkiFiles: Record<string, string>; // filename -> PEM/key content under /var/lib/axonwall/openvpn/<name>/
}

export interface CompiledOpenVpn {
  servers: CompiledOpenVpnServer[];
}

/**
 * Compiles OpenVpnConfig into OpenVPN 2.6 configuration files with Linux Kernel Data Channel Offload (DCO).
 * Also outputs Client-Specific Override (CSO) configuration files.
 */
export function compileOpenVpn(config?: OpenVpnConfig): CompiledOpenVpn {
  if (!config || !config.enabled || !config.servers || config.servers.length === 0) {
    return { servers: [] };
  }

  const servers: CompiledOpenVpnServer[] = [];
  const usedDevNames = new Set<string>();
  let enabledIdx = 0;

  for (const server of config.servers) {
    if (!server.enabled) continue;
    servers.push(compileSingleServer(server, enabledIdx, usedDevNames));
    enabledIdx++;
  }

  return { servers };
}

function sanitizeSingleToken(val: string | undefined, fallback: string): string {
  const cleaned = (val ?? '').replace(/[^a-zA-Z0-9_.:-]/g, '');
  return cleaned || fallback;
}

function resolveUniqueDevName(rawDevName: string | undefined, usedDevNames: Set<string>): string {
  let candidate = (rawDevName || 'ovpn-dco0').replace(/[^a-zA-Z0-9_-]/g, '') || 'ovpn-dco0';
  if (usedDevNames.has(candidate) && (!rawDevName || rawDevName === 'ovpn-dco0')) {
    let idx = 1;
    while (usedDevNames.has(`ovpn-dco${idx}`)) idx++;
    candidate = `ovpn-dco${idx}`;
  }
  usedDevNames.add(candidate);
  return candidate;
}

function compileSingleServer(
  server: OpenVpnServer,
  serverIdx: number,
  usedDevNames: Set<string>,
): CompiledOpenVpnServer {
  const safeName = server.name.replace(/[^a-zA-Z0-9_-]/g, '_');
  const safeCommentName = server.name.replace(/[\r\n]+/g, ' ').trim();
  const safeDevName = resolveUniqueDevName(server.devName, usedDevNames);
  const tunnelParts = server.tunnelNetwork.split('/');
  const networkIp = sanitizeSingleToken(tunnelParts[0], '10.8.0.0');
  const parsedTunnelPrefix = Number.parseInt(tunnelParts[1] ?? '', 10);
  const prefix = Number.isNaN(parsedTunnelPrefix) ? 24 : Math.max(0, Math.min(32, parsedTunnelPrefix));
  const netmask = cidrToNetmask(prefix);
  const safeCipher = sanitizeSingleToken(server.cipher, 'AES-256-GCM');
  const safeAuth = sanitizeSingleToken(server.authDigest, 'SHA256');
  const safeDevType = server.deviceType === 'tap' ? 'tap' : 'tun';
  const isCbcCipher = safeCipher.toUpperCase().includes('CBC');
  const effectiveDco = server.dcoEnabled !== false && safeDevType === 'tun' && !isCbcCipher;

  const lines: string[] = [
    `# Axonwall OpenVPN 2.6 Server: ${safeCommentName}`,
    `# Mode: ${effectiveDco ? 'Linux Kernel DCO (Data Channel Offload)' : 'Standard tun/tap'}`,
    `proto ${server.protocol === 'tcp' ? 'tcp-server' : 'udp'}`,
    `port ${server.port}`,
    `dev ${safeDevName}`,
    `dev-type ${safeDevType}`,
    'topology subnet',
    `server ${networkIp} ${netmask}`,
    `data-ciphers ${isCbcCipher ? `${safeCipher}:AES-256-GCM:CHACHA20-POLY1305` : `${safeCipher}:CHACHA20-POLY1305`}`,
    ...(isCbcCipher ? [`data-ciphers-fallback ${safeCipher}`] : []),
    `auth ${safeAuth}`,
    'keepalive 10 120',
    'persist-key',
    'persist-tun',
    `client-config-dir /etc/openvpn/ccd/${safeName}`,
  ];

  if (effectiveDco) {
    lines.push('# Kernel DCO optimization enabled (ovpn-dco)');
  } else {
    lines.push('disable-dco');
  }

  if (server.clientToClient) {
    lines.push('client-to-client');
  }

  if (server.duplicateCn) {
    lines.push('duplicate-cn');
  }

  if (server.localNetwork) {
    const localParts = server.localNetwork.split('/');
    const localIp = sanitizeSingleToken(localParts[0], '');
    const parsedLocalPrefix = Number.parseInt(localParts[1] ?? '', 10);
    const localPrefix = Number.isNaN(parsedLocalPrefix) ? 24 : Math.max(0, Math.min(32, parsedLocalPrefix));
    const localMask = cidrToNetmask(localPrefix);
    if (localIp) {
      lines.push(`push "route ${localIp} ${localMask}"`);
    }
  }

  if (server.caCert) {
    lines.push(`ca /var/lib/axonwall/openvpn/${safeName}/ca.crt`);
  }
  if (server.serverCert) {
    lines.push(`cert /var/lib/axonwall/openvpn/${safeName}/server.crt`);
  }
  if (server.serverKey) {
    lines.push(`key /var/lib/axonwall/openvpn/${safeName}/server.key`);
  }
  if (server.dhParams) {
    lines.push(`dh /var/lib/axonwall/openvpn/${safeName}/dh.pem`);
  } else {
    lines.push('dh none');
  }
  if (server.tlsCryptKey) {
    lines.push(`tls-crypt /var/lib/axonwall/openvpn/${safeName}/tls-crypt.key`);
  } else if (server.tlsAuthKey) {
    const dirSuffix = server.tlsAuthDirection === '0' || server.tlsAuthDirection === '1' ? ` ${server.tlsAuthDirection}` : '';
    lines.push(`tls-auth /var/lib/axonwall/openvpn/${safeName}/tls-auth.key${dirSuffix}`);
  }

  const statusPath = serverIdx === 0
    ? '/var/log/axonwall/openvpn-status.log'
    : `/var/log/axonwall/openvpn-${safeName}-status.log`;
  lines.push('verb 3');
  lines.push(`status ${statusPath} 10`);

  // Client-Specific Overrides (CSO)
  const ccdFiles: Record<string, string> = {};
  if (server.cso && server.cso.length > 0) {
    for (const cso of server.cso) {
      const safeCn = cso.commonName.replace(/[^a-zA-Z0-9_.-]/g, '_');
      if (!safeCn || safeCn.includes('..') || safeCn.startsWith('.')) {
        continue;
      }
      const csoLines: string[] = [`# Client Specific Override for ${safeCn}`];
      if (cso.assignedIp) {
        const safeAssignedIp = sanitizeSingleToken(cso.assignedIp, '');
        if (safeAssignedIp) {
          csoLines.push(`ifconfig-push ${safeAssignedIp} ${netmask}`);
        }
      }
      for (const route of cso.pushRoutes) {
        const routeParts = route.split('/');
        const rIp = sanitizeSingleToken(routeParts[0], '');
        const parsedRoutePrefix = Number.parseInt(routeParts[1] ?? '', 10);
        const rPrefix = Number.isNaN(parsedRoutePrefix) ? 24 : Math.max(0, Math.min(32, parsedRoutePrefix));
        const rMask = cidrToNetmask(rPrefix);
        if (rIp) {
          csoLines.push(`push "route ${rIp} ${rMask}"`);
        }
      }
      ccdFiles[safeCn] = csoLines.join('\n') + '\n';
    }
  }

  const pkiFiles: Record<string, string> = {};
  if (server.caCert?.trim()) pkiFiles['ca.crt'] = server.caCert.trim() + '\n';
  if (server.serverCert?.trim()) pkiFiles['server.crt'] = server.serverCert.trim() + '\n';
  if (server.serverKey?.trim()) pkiFiles['server.key'] = server.serverKey.trim() + '\n';
  if (server.dhParams?.trim()) pkiFiles['dh.pem'] = server.dhParams.trim() + '\n';
  if (server.tlsCryptKey?.trim()) pkiFiles['tls-crypt.key'] = server.tlsCryptKey.trim() + '\n';
  if (server.tlsAuthKey?.trim()) pkiFiles['tls-auth.key'] = server.tlsAuthKey.trim() + '\n';

  return {
    name: safeName,
    devName: safeDevName,
    serverConf: lines.join('\n') + '\n',
    ccdFiles,
    pkiFiles,
  };
}

/**
 * Generates client .ovpn configuration file for road warrior export.
 */
export function generateClientOvpnProfile(params: {
  serverHost: string;
  serverPort: number;
  protocol?: 'udp' | 'tcp';
  cipher?: string;
  caCert?: string;
  clientCert?: string;
  clientKey?: string;
}): string {
  const proto = params.protocol === 'tcp' ? 'tcp' : 'udp';
  const cipher = sanitizeSingleToken(params.cipher, 'AES-256-GCM');
  const safeHost = sanitizeSingleToken(params.serverHost, '127.0.0.1');
  const safePort = Number.isFinite(params.serverPort)
    ? Math.max(1, Math.min(65535, Math.trunc(params.serverPort)))
    : 1194;

  const lines: string[] = [
    'client',
    `dev tun`,
    `proto ${proto}`,
    `remote ${safeHost} ${safePort}`,
    'resolv-retry infinite',
    'nobind',
    'persist-key',
    'persist-tun',
    'remote-cert-tls server',
    `data-ciphers ${cipher}:CHACHA20-POLY1305`,
    'verb 3',
  ];

const PEM_BLOCK_SEQUENCE_REGEX =
  /^(?:\s*-----BEGIN [A-Z0-9 ]+-----\r?\n[A-Za-z0-9+/=\r\n]+?\r?\n-----END [A-Z0-9 ]+-----\s*)+$/;

function validatePemBlock(raw: string, label: string): string {
  const trimmed = String(raw).replace(/\0/g, '').trim();
  if (!trimmed || /[<>]/.test(trimmed) || !PEM_BLOCK_SEQUENCE_REGEX.test(trimmed)) {
    throw new Error(`Invalid PEM block for OpenVPN ${label}`);
  }
  return trimmed;
}

  if (params.caCert) {
    lines.push('<ca>', validatePemBlock(params.caCert, 'caCert'), '</ca>');
  }
  if (params.clientCert) {
    lines.push('<cert>', validatePemBlock(params.clientCert, 'clientCert'), '</cert>');
  }
  if (params.clientKey) {
    lines.push('<key>', validatePemBlock(params.clientKey, 'clientKey'), '</key>');
  }

  return lines.join('\n') + '\n';
}

function cidrToNetmask(prefix: number): string {
  let rem = Number.isNaN(prefix) ? 24 : Math.max(0, Math.min(32, prefix));
  const mask = [];
  for (let i = 0; i < 4; i++) {
    const n = Math.max(0, Math.min(rem, 8));
    mask.push(256 - Math.pow(2, 8 - n));
    rem -= n;
  }
  return mask.join('.');
}
