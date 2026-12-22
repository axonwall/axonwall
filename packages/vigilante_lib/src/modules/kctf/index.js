import { execa } from 'execa';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import fs from 'node:fs/promises';
import { BaseModule } from '../base.js';
import { getClusterContextArgs, getKubeExecutionEnv } from '../../engine/k8s.js';
import { renderTemplate } from '../../engine/helm.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export class KCTFModule extends BaseModule {
  constructor() {
    super({
      id: 'kctf',
      name: 'kCTF (Capture The Flag Platform)',
      description: 'Google kCTF Challenge Infrastructure & Isolation Platform with nsjail, PoW & Ingress',
      category: 'ctf',
      version: '1.0.0',
      dependencies: [],
      defaultEnabled: false,
      namespace: 'kctf'
    });
  }

  async install({
    domain = 'vigilante.local',
    certPath = null,
    keyPath = null,
    clusterName = 'vigilante-dev',
    namespace = null,
    onLog = null,
    options = {}
  } = {}) {
    const { targetNamespace, targetTlsSecret, isStandardNs, ingressHost } = this.resolveTarget({ domain, namespace, options });
    const ctfHost = isStandardNs ? `ctf.${domain}` : `${targetNamespace}-ctf.${domain}`;

    await this.prepareNamespaceAndTls({ targetNamespace, targetTlsSecret, clusterName, certPath, keyPath, onLog });

    const kubeEnv = getKubeExecutionEnv();
    const ctxArgs = await getClusterContextArgs(clusterName);
    const applyManifest = async (file, { rawFile = false, namespaced = true, render = false, logMsg, errPrefix }) => {
      try {
        const mPath = path.join(__dirname, 'manifests', file);
        if (rawFile) {
          await fs.access(mPath);
          if (onLog) onLog(logMsg);
          await execa('kubectl', ['apply', '-f', mPath, ...ctxArgs], { env: kubeEnv });
          return;
        }
        let content = await fs.readFile(mPath, 'utf8');
        if (render) {
          content = renderTemplate(content, { domain, tlsSecretName: targetTlsSecret, namespace: targetNamespace, clusterName });
        }
        content = content.replace(/namespace: kctf/g, `namespace: ${targetNamespace}`);
        if (onLog) onLog(logMsg);
        const args = namespaced ? ['apply', ...ctxArgs, '-n', targetNamespace, '-f', '-'] : ['apply', ...ctxArgs, '-f', '-'];
        await execa('kubectl', args, { input: content, env: kubeEnv });
      } catch (err) {
        if (onLog) onLog(`${errPrefix}: ${err.message}`);
      }
    };

    await applyManifest('00-crd-challenges.yaml', {
      rawFile: true,
      logMsg: '[kctf] Applying kctf.dev/v1 Challenge CustomResourceDefinition (CRD)...',
      errPrefix: '[kctf] Warning: Could not apply CRD'
    });
    await applyManifest('01-rbac.yaml', {
      namespaced: false,
      logMsg: `[kctf] Applying Controller RBAC in namespace '${targetNamespace}'...`,
      errPrefix: '[kctf] Warning: Could not apply RBAC'
    });
    await applyManifest('02-kctf-portal.yaml', {
      render: true,
      logMsg: `[kctf] Deploying kCTF Challenge Explorer & Web Portal (Ingress: https://${ingressHost})...`,
      errPrefix: '[kctf] Warning: Could not deploy portal'
    });
    await applyManifest('03-sample-challenges.yaml', {
      logMsg: '[kctf] Deploying built-in starter CTF challenges (web-flag-leak, pwn-nsjail-echo)...',
      errPrefix: '[kctf] Note: Starter challenges skipped or already present'
    });

    if (onLog) {
      onLog(`[kctf] Successfully deployed kCTF Platform in namespace '${targetNamespace}'! Web: https://${ingressHost} | Event: https://${ctfHost}`);
    }
  }

  async uninstall({ clusterName = 'vigilante-dev', namespace = null, onLog = null, deleteNamespace = false } = {}) {
    const targetNamespace = namespace || this.namespace;
    const kubeEnv = getKubeExecutionEnv();
    const ctxArgs = await getClusterContextArgs(clusterName);

    if (onLog) onLog(`[kctf] Uninstalling kCTF Platform from namespace '${targetNamespace}'...`);

    for (const file of ['03-sample-challenges.yaml', '02-kctf-portal.yaml', '01-rbac.yaml']) {
      try {
        await execa('kubectl', ['delete', '-f', path.join(__dirname, 'manifests', file), '-n', targetNamespace, ...ctxArgs, '--ignore-not-found=true'], { env: kubeEnv });
      } catch {
        // Ignore deletion errors
      }
    }

    if (deleteNamespace) {
      await this.deleteTargetNamespace(targetNamespace, { clusterName, onLog, ctxArgs, kubeEnv });
    }
  }

  async status({ domain = 'vigilante.local', clusterName = 'vigilante-dev', namespace = null } = {}) {
    const targetNamespace = namespace || this.namespace;

    try {
      const { pods, ctxArgs, kubeEnv } = await this.queryPods({ targetNamespace, clusterName });

      let challenges = [];
      try {
        const { stdout: chalJson } = await execa('kubectl', [
          'get', 'challenges.kctf.dev', '-n', targetNamespace, ...ctxArgs, '--request-timeout=3s', '-o', 'json'
        ], { env: kubeEnv });
        challenges = (JSON.parse(chalJson).items || []).map(c => ({
          name: c.metadata.name,
          category: c.spec?.category || 'misc',
          deployed: c.spec?.deployed ?? true,
          pow: c.spec?.powDifficultySeconds || 0,
          ports: c.spec?.network?.ports || []
        }));
      } catch {
        // CRD not applied yet
      }

      const isInstalled = pods.length > 0;
      const allReady = isInstalled && pods.every(p => p.ready || p.phase === 'Succeeded');

      return {
        id: this.id,
        name: this.name,
        namespace: targetNamespace,
        installed: isInstalled,
        status: allReady ? 'Ready' : isInstalled ? 'Deploying / Running' : 'Not Installed',
        pods,
        challenges,
        endpoints: await this.getEndpoints({ domain, namespace: targetNamespace })
      };
    } catch {
      return {
        id: this.id,
        name: this.name,
        namespace: targetNamespace,
        installed: false,
        status: 'Not Installed',
        pods: [],
        challenges: [],
        endpoints: []
      };
    }
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, isStandardNs, ingressHost } = this.resolveTarget({ domain, namespace });
    const ctfUrl = isStandardNs ? `https://ctf.${domain}` : `https://${targetNamespace}-ctf.${domain}`;

    return [
      {
        name: `kCTF Challenge Explorer & Web Portal (${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'Web dashboard listing active challenges, port bindings, categories, and connection guides'
      },
      {
        name: `kCTF Event Ingress Endpoint (${targetNamespace})`,
        url: ctfUrl,
        namespace: targetNamespace,
        description: 'Direct competitor ingress hostname for CTF challenge routing and reverse proxy'
      },
      {
        name: `kCTF Pwn Sandbox (pwn-nsjail-echo)`,
        url: `nc ${domain} 31337`,
        namespace: targetNamespace,
        description: 'Sample sandboxed TCP binary running isolated via nsjail container'
      }
    ];
  }

  async listChallenges({ clusterName = 'vigilante-dev', namespace = null } = {}) {
    const targetNamespace = namespace || this.namespace;
    try {
      const kubeEnv = getKubeExecutionEnv();
      const ctxArgs = await getClusterContextArgs(clusterName);
      const { stdout } = await execa('kubectl', [
        'get', 'challenges.kctf.dev', '-n', targetNamespace, ...ctxArgs, '-o', 'json'
      ], { env: kubeEnv });
      return (JSON.parse(stdout).items || []).map(item => ({
        name: item.metadata.name,
        category: item.spec?.category || 'misc',
        deployed: item.spec?.deployed ?? true,
        powDifficultySeconds: item.spec?.powDifficultySeconds || 0,
        ports: item.spec?.network?.ports || [],
        createdAt: item.metadata.creationTimestamp
      }));
    } catch {
      return [];
    }
  }
}
