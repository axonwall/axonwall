import type { NetbootPxeConfig } from '../../schemas/index.js';

export function compileNetbootPxe(config?: NetbootPxeConfig): string | null {
  if (!config || !config.enabled) return null;
  const port = Number.isInteger(config.tftpPort) ? config.tftpPort : 69;
  const rootDir = (config.rootDir || '/srv/tftp').replace(/[\r\n\x00"';]/g, '').trim() || '/srv/tftp';
  return [
    '# /etc/default/tftpd-hpa - Managed by Axonwall Netboot/PXE Plugin',
    'TFTP_USERNAME="tftp"',
    `TFTP_DIRECTORY="${rootDir}"`,
    `TFTP_ADDRESS="0.0.0.0:${port}"`,
    'TFTP_OPTIONS="--secure"',
  ].join('\n') + '\n';
}
