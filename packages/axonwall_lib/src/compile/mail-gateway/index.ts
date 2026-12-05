import type { MailGatewayConfig } from '../../schemas/index.js';

export interface CompiledMailGateway {
  mainCf: string;
  rspamdEnabled: boolean;
}

function sanitizeScalar(val: string, fallback: string): string {
  const cleaned = val.replace(/[\r\n\x00#;]/g, '').trim();
  return cleaned || fallback;
}

export function compileMailGateway(config?: MailGatewayConfig): CompiledMailGateway | null {
  if (!config || !config.enabled) return null;
  const myhostname = sanitizeScalar(config.myhostname, 'mail.axonwall.local');
  const mydomain = sanitizeScalar(config.mydomain, 'axonwall.local');
  const mynetworks = (config.mynetworks ?? ['127.0.0.0/8']).map((n) => sanitizeScalar(n, '')).filter(Boolean).join(', ');
  const relayDomains = (config.relayDomains ?? []).map((d) => sanitizeScalar(d, '')).filter(Boolean).join(', ');

  const lines = [
    '# /etc/postfix/main.cf - Managed by Axonwall Mail Gateway Plugin',
    `myhostname = ${myhostname}`,
    `mydomain = ${mydomain}`,
    `mynetworks = ${mynetworks || '127.0.0.0/8'}`,
    ...(relayDomains ? [`relay_domains = ${relayDomains}`] : []),
    'inet_interfaces = all',
    'smtpd_tls_security_level = may',
    ...(config.rspamdEnabled ? ['smtpd_milters = inet:127.0.0.1:11332', 'non_smtpd_milters = inet:127.0.0.1:11332', 'milter_default_action = accept'] : []),
  ];

  return {
    mainCf: lines.join('\n') + '\n',
    rspamdEnabled: Boolean(config.rspamdEnabled),
  };
}
