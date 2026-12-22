import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { BaseModule } from '../base.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export class ZeekModule extends BaseModule {
  constructor() {
    super({
      id: 'zeek',
      name: 'Zeek Network Security Monitor & Analyzer',
      description: 'Structured behavioral protocol analysis, network connection forensics, and traffic metadata logging',
      category: 'detection',
      version: '0.1.0',
      dependencies: [],
      defaultEnabled: false,
      namespace: 'zeek',
      helm: {
        dir: __dirname,
        deployLabel: 'Zeek NSM',
        successLabel: 'Zeek',
        uninstallLabel: 'Zeek'
      }
    });
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, ingressHost } = this.resolveTarget({ domain, namespace });
    return [
      {
        name: `Zeek Log Ingress (${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'Zeek NSM structured log inspection endpoint'
      }
    ];
  }
}
