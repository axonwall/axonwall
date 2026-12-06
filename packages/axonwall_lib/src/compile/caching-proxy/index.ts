import type { CachingProxyConfig } from '../../schemas/index.js';

function sanitizeCidr(val: string): string {
  return val.replace(/[^0-9a-fA-F.:/]/g, '').trim();
}

export function compileCachingProxy(config?: CachingProxyConfig): string | null {
  if (!config || !config.enabled) return null;
  const port = Number.isInteger(config.listenPort) ? config.listenPort : 3128;
  const subnets = (config.allowedSubnets ?? ['10.0.0.0/8']).map(sanitizeCidr).filter(Boolean);
  const lines = [
    '# /etc/squid/squid.conf - Managed by Axonwall Caching Proxy Plugin',
    ...(config.transparent ? [`http_port 127.0.0.1:${port === 3129 ? 3128 : 3129}`] : []),
    `http_port ${port}${config.transparent ? ' intercept' : ''}`,
    `cache_dir ufs /var/spool/squid ${config.cacheSizeMb || 1024} 16 256`,
    'acl localnet src ' + (subnets.join(' ') || '10.0.0.0/8'),
    'http_access allow localnet',
    'http_access allow localhost',
    'http_access deny all',
  ];
  return lines.join('\n') + '\n';
}
