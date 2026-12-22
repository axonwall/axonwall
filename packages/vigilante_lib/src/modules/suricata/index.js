import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { BaseModule } from '../base.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export class SuricataModule extends BaseModule {
  constructor() {
    super({
      id: 'suricata',
      name: 'Suricata Network IDS/IPS & Threat Engine',
      description: 'High-performance real-time network security monitoring, IDS/IPS, and signature threat detection',
      category: 'detection',
      version: '0.1.0',
      dependencies: [],
      defaultEnabled: false,
      namespace: 'suricata',
      helm: {
        dir: __dirname,
        deployLabel: 'Suricata Network IDS',
        successLabel: 'Suricata',
        uninstallLabel: 'Suricata'
      }
    });
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, ingressHost } = this.resolveTarget({ domain, namespace });
    return [
      {
        name: `Suricata Status Ingress (${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'Suricata NIDS status endpoint'
      }
    ];
  }
}
