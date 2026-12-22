import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { BaseModule } from '../base.js';
import { ensureGeneratedK8sSecret, generateStrongSecret } from '../../engine/k8s.js';
import {
  prepareVigilSocLdapPreHelm,
  finalizeVigilSocLdapPostHelm,
  cleanupVigilSocLdapIntegration
} from '../../engine/vigil-sync.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

/**
 * Shared lifecycle hooks for Vigil AI SOC deployments (packaged chart and local dev checkout).
 */
export class VigilBaseModule extends BaseModule {
  async beforeHelmInstall({ targetNamespace, releaseName, ingressHost, targetTlsSecret, certPath, clusterName, provider, options, onLog }) {
    let ldapPrep = { enabled: false, helmValuesFile: null, cleanup: async () => {} };
    if (!options?.skipLdapSync) {
      ldapPrep = await prepareVigilSocLdapPreHelm({
        namespace: targetNamespace,
        releaseName,
        ingressHost,
        tlsSecretName: targetTlsSecret,
        certPath,
        clusterName,
        provider,
        onLog
      });
    }

    const secretName = `${releaseName}-secrets`;
    try {
      await ensureGeneratedK8sSecret({
        namespace: targetNamespace,
        secretName,
        clusterName,
        clusterProvider: provider,
        keys: {
          POSTGRES_PASSWORD: () => generateStrongSecret(),
          JWT_SECRET_KEY: () => generateStrongSecret(),
          AGENT_INTERNAL_TOKEN: () => generateStrongSecret()
        }
      });
    } catch (err) {
      await ldapPrep.cleanup();
      throw err;
    }

    return {
      preValuesArgs: ['--set', `secrets.existingSecret=${secretName}`],
      postValuesArgs: ldapPrep.enabled && ldapPrep.helmValuesFile ? ['-f', ldapPrep.helmValuesFile] : [],
      ldapPrep,
      cleanup: ldapPrep.cleanup
    };
  }

  async afterHelmInstall({ targetNamespace, releaseName, ingressHost, domain, certPath, clusterName, provider, options, onLog, hookResult }) {
    const ldapPrep = hookResult?.ldapPrep;
    if (!ldapPrep?.enabled) return;

    try {
      await finalizeVigilSocLdapPostHelm({
        namespace: targetNamespace,
        releaseName,
        ingressHost,
        domain,
        certPath: ldapPrep.certPath || certPath,
        clusterName,
        provider,
        ldapCfg: ldapPrep.ldapCfg,
        podLdapTarget: ldapPrep.podLdapTarget,
        onLog
      });
    } catch (ldapErr) {
      if (options?.strictLdapSync) throw ldapErr;
      if (onLog) {
        onLog(`[${this.id}] Warning: Vigil OpenLDAP/SCIM sync failed (${ldapErr.message}); Helm release remains healthy.`);
      }
    }
  }

  async beforeHelmUninstall({ targetNamespace, clusterName, provider, onLog }) {
    try {
      await cleanupVigilSocLdapIntegration({ namespace: targetNamespace, clusterName, provider, onLog });
    } catch {
      // Ignore LDAP integration cleanup errors during uninstall
    }
  }

  async simulateThreats({ clusterName = 'vigilante-dev', namespace = null, onLog = null } = {}) {
    const targetNamespace = namespace || this.namespace;
    const { globalModuleRegistry } = await import('../registry.js');
    const osModule = globalModuleRegistry.get('opensearch');
    if (osModule && typeof osModule.simulateThreats === 'function') {
      return osModule.simulateThreats({ clusterName, namespace: targetNamespace, onLog });
    }
    throw new Error('OpenSearch module is required to simulate and ingest threat events.');
  }
}

export class VigilSOCModule extends VigilBaseModule {
  constructor() {
    super({
      id: 'vigil-soc',
      name: 'Vigil AI SOC',
      description: 'Vigil Autonomous AI-Native Security Operations Center Platform',
      category: 'soc',
      version: '1.0.0',
      dependencies: ['opensearch'],
      defaultEnabled: true,
      namespace: 'vigil-soc',
      helm: {
        dir: __dirname,
        chartName: 'vigil',
        releaseBase: 'vigil',
        ingressSubdomain: 'vigil',
        wait: false,
        timeout: '10m',
        setIngress: false,
        useProvider: true,
        ingressPlaceholder: true,
        deployLabel: 'Vigil AI SOC',
        successLabel: 'Vigil AI SOC',
        uninstallLabel: 'Vigil AI SOC'
      }
    });
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, ingressHost } = this.resolveTarget({ domain, namespace });
    return [
      {
        name: `Vigil AI SOC Platform (${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'Vigil autonomous AI SOC investigation & case management platform'
      },
      {
        name: `Vigil Backend API (Internal, ${targetNamespace})`,
        url: `http://vigil-backend.${targetNamespace}.svc.cluster.local:6987`,
        namespace: targetNamespace,
        description: 'Vigil REST API & real-time investigation endpoints'
      }
    ];
  }
}
