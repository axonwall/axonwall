import type { ReverseProxyWafConfig } from '../../schemas/index.js';

function sanitizeToken(val: string, fallback: string): string {
  const cleaned = val.replace(/[^a-zA-Z0-9._:/-]/g, '').trim();
  return cleaned || fallback;
}

const RESERVED_CERT_STEMS = new Set(['ca', 'hub', 'release-signing', 'release_signing']);

export function resolveWafSslCertStem(raw?: string): string {
  const stem = String(raw || '')
    .trim()
    .replace(/[^a-zA-Z0-9_-]/g, '_')
    .replace(/^_+|_+$/g, '');
  if (!stem || RESERVED_CERT_STEMS.has(stem.toLowerCase())) {
    return 'axonwall-waf-default';
  }
  return stem;
}

export function compileReverseProxyWaf(config?: ReverseProxyWafConfig): string | null {
  if (!config || !config.enabled) return null;
  const lines = ['# /etc/nginx/conf.d/axonwall-waf.conf - Managed by Axonwall Reverse Proxy & WAF Plugin'];
  for (const up of config.upstreams ?? []) {
    const serverName = sanitizeToken(up.serverName, 'localhost');
    const upstreamUrl = sanitizeToken(up.upstreamUrl, 'http://127.0.0.1:8080');
    const port = Number.isInteger(up.listenPort) ? up.listenPort : 443;
    const certStem = resolveWafSslCertStem(up.certName);
    lines.push('server {');
    lines.push(`    listen ${port}${up.ssl ? ' ssl' : ''};`);
    lines.push(`    server_name ${serverName};`);
    if (up.ssl) {
      lines.push(`    ssl_certificate /etc/axonwall/certs/${certStem}.pem;`);
      lines.push(`    ssl_certificate_key /etc/axonwall/certs/${certStem}.pem;`);
    }
    if (up.wafEnabled) {
      lines.push('    # WAF filtering enabled');
      lines.push('    if ($request_uri ~* "(\\.\\./|<script|union.*select)") { return 403; }');
    }
    lines.push('    location / {');
    lines.push(`        proxy_pass ${upstreamUrl};`);
    lines.push('        proxy_set_header Host $host;');
    lines.push('        proxy_set_header X-Real-IP $remote_addr;');
    lines.push('    }');
    lines.push('}');
  }
  return lines.join('\n') + '\n';
}
