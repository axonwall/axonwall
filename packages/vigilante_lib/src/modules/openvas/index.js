import { execa } from 'execa';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { BaseModule } from '../base.js';
import { ensureGeneratedK8sSecret, generateStrongSecret, getClusterContextArgs, getKubeExecutionEnv } from '../../engine/k8s.js';
import { assertDnsLabel } from '../../engine/config.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export class OpenVASModule extends BaseModule {
  constructor() {
    super({
      id: 'openvas',
      name: 'OpenVAS / Greenbone Community Edition',
      description: 'Greenbone Vulnerability Management (GVM) Suite with OpenVAS Scanner, GSAD Web UI & GMP API',
      category: 'scanner',
      version: '24.10.0',
      dependencies: [],
      defaultEnabled: false,
      namespace: 'openvas',
      statusLabelSelector: 'app.kubernetes.io/name=openvas',
      validateStatusNamespace: true,
      helm: {
        dir: __dirname,
        wait: false,
        timeout: '10m',
        setIngress: false,
        deployLabel: 'Greenbone Community Edition',
        successLabel: 'OpenVAS / Greenbone',
        uninstallLabel: 'Greenbone Community Edition'
      }
    });
  }

  async beforeHelmInstall({ targetNamespace, releaseName, clusterName }) {
    const secretName = `${releaseName}-admin`;
    await ensureGeneratedK8sSecret({
      namespace: targetNamespace,
      secretName,
      clusterName,
      keys: {
        username: 'admin',
        password: () => generateStrongSecret(),
        postgresPassword: () => generateStrongSecret()
      }
    });
    return { preValuesArgs: ['--set', `existingSecret=${secretName}`] };
  }

  async afterHelmInstall({ clusterName, targetNamespace, releaseName, onLog }) {
    if (!onLog) return;
    try {
      const creds = await this.getCredentials({ clusterName, namespace: targetNamespace });
      if (creds) {
        onLog(`[openvas] Greenbone Security Assistant login: ${creds.username} / [stored in secret ${releaseName}-admin]`);
      }
    } catch {
      // Ignore if credentials secret is not yet readable
    }
  }

  /**
   * Retrieve administrative credentials from the OpenVAS secret.
   */
  async getCredentials({ clusterName = 'vigilante-dev', namespace = null } = {}) {
    const targetNamespace = assertDnsLabel(namespace || this.namespace, 'namespace');
    const isStandardNs = targetNamespace === 'default' || targetNamespace === 'openvas';
    const secretName = isStandardNs ? 'openvas-admin' : `${targetNamespace}-openvas-admin`;

    try {
      const kubeEnv = getKubeExecutionEnv();
      const ctxArgs = await getClusterContextArgs(clusterName);
      const { stdout: b64Data } = await execa('kubectl', [
        'get', 'secret', secretName,
        '-n', targetNamespace,
        ...ctxArgs,
        '--request-timeout=5s',
        '-o', 'jsonpath={.data.username}|{.data.password}'
      ], { env: kubeEnv });

      if (!b64Data || !b64Data.includes('|')) return null;
      const [b64User, b64Pass] = b64Data.split('|');
      return {
        username: Buffer.from(b64User, 'base64').toString('utf8'),
        password: Buffer.from(b64Pass, 'base64').toString('utf8')
      };
    } catch {
      return null;
    }
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, isStandardNs, ingressHost } = this.resolveTarget({ domain, namespace });
    const gvmUrl = isStandardNs ? `https://gvm.${domain}` : `https://${targetNamespace}-gvm.${domain}`;

    return [
      {
        name: `Greenbone Security Assistant (GSAD, ${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'Greenbone web interface for vulnerability audits, scan management & CVE reports'
      },
      {
        name: `GVM Ingress Alias (${targetNamespace})`,
        url: gvmUrl,
        namespace: targetNamespace,
        description: 'Direct alias for Greenbone Vulnerability Management Web UI'
      },
      {
        name: `OpenVAS Daemon API (Internal, ${targetNamespace})`,
        url: `http://openvas-service.${targetNamespace}.svc.cluster.local:81`,
        namespace: targetNamespace,
        description: 'OpenVAS REST API daemon for vulnerability checks and scanner control'
      },
      {
        name: `GSAD Web Service (Internal, ${targetNamespace})`,
        url: `http://openvas-service.${targetNamespace}.svc.cluster.local:9392`,
        namespace: targetNamespace,
        description: 'Internal HTTP service for GSAD web console'
      }
    ];
  }
}
