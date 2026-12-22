import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { BaseModule } from '../base.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export class WazuhModule extends BaseModule {
  constructor() {
    super({
      id: 'wazuh',
      name: 'Wazuh XDR/SIEM',
      description: 'Wazuh open-source XDR/SIEM with indexer, manager, and dashboard for a local lab',
      category: 'siem',
      version: '4.14.7',
      dependencies: [],
      defaultEnabled: false,
      namespace: 'wazuh',
      deletePvcSelector: 'app.kubernetes.io/name=wazuh',
      helm: {
        dir: __dirname,
        wait: false,
        deployLabel: 'Wazuh XDR/SIEM',
        successLabel: 'Wazuh',
        uninstallLabel: 'Wazuh XDR/SIEM'
      }
    });
  }

  async afterHelmInstall({ onLog }) {
    if (onLog) {
      onLog('[wazuh] Dashboard login (upstream single-node demo): admin / SecretPassword');
    }
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, ingressHost } = this.resolveTarget({ domain, namespace });
    const indexerHost = `wazuh-indexer.${targetNamespace}.svc.cluster.local`;
    const managerHost = `wazuh-manager.${targetNamespace}.svc.cluster.local`;

    return [
      {
        name: `Wazuh Dashboard (${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'Wazuh open-source XDR/SIEM dashboard (lab login admin / SecretPassword)'
      },
      {
        name: `Wazuh Indexer API (Internal, ${targetNamespace})`,
        url: `https://${indexerHost}:9200`,
        namespace: targetNamespace,
        description: 'Wazuh indexer REST API used by the dashboard and manager Filebeat'
      },
      {
        name: `Wazuh Manager API (Internal, ${targetNamespace})`,
        url: `https://${managerHost}:55000`,
        namespace: targetNamespace,
        description: 'Wazuh manager API (lab user wazuh-wui)'
      },
      {
        name: `Wazuh Agent Events (Internal, ${targetNamespace})`,
        url: `${managerHost}:1514`,
        namespace: targetNamespace,
        description: 'Agent event channel (TCP 1514) for enrolling lab agents inside the cluster'
      },
      {
        name: `Wazuh Agent Enrollment (Internal, ${targetNamespace})`,
        url: `${managerHost}:1515`,
        namespace: targetNamespace,
        description: 'Agent registration service (authd, TCP 1515)'
      }
    ];
  }
}
