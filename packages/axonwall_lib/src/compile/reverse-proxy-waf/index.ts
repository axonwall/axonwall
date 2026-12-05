import type { ReverseProxyWafConfig } from '../../schemas/index.js';

function sanitizeToken(val: string, fallback: string): string {
  const cleaned = val.replace(/[^a-zA-Z0-9._:/-]/g, '').trim();
  return cleaned || fallback;
}

export function compileReverseProxyWaf(config?: ReverseProxyWafConfig): string | null {
  if (!config || !config.enabled) return null;
  const lines = ['# /etc/nginx/conf.d/axonwall-waf.conf - Managed by Axonwall Reverse Proxy & WAF Plugin'];
  for (const up of config.upstreams ?? []) {
    const serverName = sanitizeToken(up.serverName, 'localhost');
    const upstreamUrl = sanitizeToken(up.upstreamUrl, 'http://127.0.0.1:8080');
    const port = Number.isInteger(up.listenPort) ? up.listenPort : 443;
    lines.push('server {');
    lines.push(`    listen ${port}${up.ssl ? ' ssl' : ''};`);
    lines.push(`    server_name ${serverName};`);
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
