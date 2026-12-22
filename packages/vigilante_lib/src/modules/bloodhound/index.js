import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { BaseModule } from '../base.js';
import { ensureGeneratedK8sSecret, generateStrongSecret } from '../../engine/k8s.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export class BloodHoundModule extends BaseModule {
  constructor() {
    super({
      id: 'bloodhound',
      name: 'BloodHound CE Attack Path & Identity Graph',
      description: 'Active Directory and cloud security attack path analysis using Neo4j graph theory',
      category: 'recon',
      version: '0.1.0',
      dependencies: [],
      defaultEnabled: false,
      namespace: 'bloodhound',
      helm: {
        dir: __dirname,
        deployLabel: 'BloodHound CE',
        successLabel: 'BloodHound',
        uninstallLabel: 'BloodHound'
      }
    });
  }

  async beforeHelmInstall({ targetNamespace, releaseName, clusterName }) {
    const secretName = `${releaseName}-secrets`;
    await ensureGeneratedK8sSecret({
      namespace: targetNamespace,
      secretName,
      clusterName,
      keys: {
        POSTGRES_PASSWORD: () => generateStrongSecret(),
        NEO4J_PASSWORD: () => generateStrongSecret(),
        NEO4J_AUTH: (s) => `neo4j/${s.NEO4J_PASSWORD}`,
        ADMIN_PASSWORD: () => generateStrongSecret(),
        BHE_DATABASE_CONNECTION: (s) =>
          `postgresql://bloodhound:${s.POSTGRES_PASSWORD}@${releaseName}-postgres:5432/bloodhound?sslmode=disable`,
        BHE_NEO4J_CONNECTION: (s) =>
          `neo4j://neo4j:${s.NEO4J_PASSWORD}@${releaseName}-neo4j:7687`
      }
    });
    return { preValuesArgs: ['--set', `existingSecret=${secretName}`] };
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, ingressHost } = this.resolveTarget({ domain, namespace });
    return [
      {
        name: `BloodHound CE Web Dashboard (${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'BloodHound CE attack path and Active Directory relationship graph UI'
      }
    ];
  }
}
