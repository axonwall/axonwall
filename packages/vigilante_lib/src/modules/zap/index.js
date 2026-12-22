import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { BaseModule } from '../base.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export class ZAPModule extends BaseModule {
  constructor() {
    super({
      id: 'zap',
      name: 'OWASP ZAP DAST Scanner Daemon',
      description: 'OWASP Zed Attack Proxy web vulnerability scanner with active crawler and REST API',
      category: 'recon',
      version: '0.1.0',
      dependencies: [],
      defaultEnabled: false,
      namespace: 'zap',
      helm: {
        dir: __dirname,
        deployLabel: 'OWASP ZAP Daemon',
        successLabel: 'OWASP ZAP',
        uninstallLabel: 'OWASP ZAP'
      }
    });
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, ingressHost } = this.resolveTarget({ domain, namespace });
    return [
      {
        name: `OWASP ZAP Web UI & REST API (${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'OWASP ZAP web proxy interface and automated scanner API'
      }
    ];
  }
}
