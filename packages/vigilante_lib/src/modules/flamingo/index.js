import { execa } from 'execa';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { BaseModule } from '../base.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export class FlamingoModule extends BaseModule {
  constructor() {
    super({
      id: 'flamingo',
      name: 'Flamingo Credential Harvester',
      description: 'Network credential harvester capturing credentials sprayed across SSH, HTTP/HTTPS, LDAP, DNS, FTP, and SNMP',
      category: 'recon',
      version: '0.1.0',
      dependencies: [],
      defaultEnabled: false,
      namespace: 'flamingo',
      statusLabelSelector: 'app.kubernetes.io/name=flamingo',
      deletePvcSelector: 'app.kubernetes.io/name=flamingo',
      helm: {
        dir: __dirname,
        wait: false,
        deployLabel: 'Flamingo Credential Harvester',
        successLabel: 'Flamingo',
        uninstallLabel: 'Flamingo Credential Harvester'
      }
    });
  }

  async beforeHelmInstall({ clusterName, onLog }) {
    try {
      const { stdout: imgExists } = await execa('docker', ['images', '-q', 'ghcr.io/joshuacox/flamingo:latest']);
      if (imgExists && imgExists.trim()) {
        if (onLog) onLog(`[flamingo] Importing local image 'ghcr.io/joshuacox/flamingo:latest' into k3d cluster '${clusterName}'...`);
        await execa('k3d', ['image', 'import', 'ghcr.io/joshuacox/flamingo:latest', '-c', clusterName]);
      }
    } catch {
      // Ignore if docker or k3d is not available in environment
    }
  }

  async afterHelmInstall({ onLog }) {
    if (onLog) {
      onLog('[flamingo] Protocol listeners active: SSH (22), HTTP/S (80/443), LDAP/S (389/636), DNS (53), FTP (21), SNMP (161)');
    }
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, ingressHost } = this.resolveTarget({ domain, namespace });
    const serviceHost = `flamingo.${targetNamespace}.svc.cluster.local`;

    return [
      {
        name: `Flamingo Web / HTTP Ingress (${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'Flamingo HTTP/HTTPS credential harvester ingress endpoint'
      },
      {
        name: `Flamingo SSH Listener (Internal, ${targetNamespace})`,
        url: `${serviceHost}:22`,
        namespace: targetNamespace,
        description: 'Internal SSH credential harvester (TCP 22)'
      },
      {
        name: `Flamingo LDAP Listener (Internal, ${targetNamespace})`,
        url: `${serviceHost}:389`,
        namespace: targetNamespace,
        description: 'Internal LDAP/LDAPS credential harvester (TCP 389/636)'
      },
      {
        name: `Flamingo DNS Listener (Internal, ${targetNamespace})`,
        url: `${serviceHost}:53`,
        namespace: targetNamespace,
        description: 'Internal DNS credential & query harvester (UDP/TCP 53)'
      },
      {
        name: `Flamingo FTP Listener (Internal, ${targetNamespace})`,
        url: `${serviceHost}:21`,
        namespace: targetNamespace,
        description: 'Internal FTP credential harvester (TCP 21)'
      },
      {
        name: `Flamingo SNMP Listener (Internal, ${targetNamespace})`,
        url: `${serviceHost}:161`,
        namespace: targetNamespace,
        description: 'Internal SNMP community string harvester (UDP 161)'
      }
    ];
  }
}
