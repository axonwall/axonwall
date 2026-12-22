import { execa } from 'execa';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import fs from 'node:fs/promises';
import { BaseModule } from '../base.js';
import { execStream } from '../../utils/exec.js';
import { ensureGeneratedK8sSecret, generateStrongSecret, getClusterContextArgs, getHelmContextArgs, getKubeExecutionEnv } from '../../engine/k8s.js';
import { resolveChartValuesArgs, cleanupHelmTempValues } from '../../engine/helm.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export class OpenSearchModule extends BaseModule {
  constructor() {
    super({
      id: 'opensearch',
      name: 'OpenSearch SIEM',
      description: 'OpenSearch Analytics Cluster, Security Dashboards & Threat Ingestion Pipeline',
      category: 'siem',
      version: '1.0.0',
      dependencies: [],
      defaultEnabled: true
    });
  }

  async install({
    domain = 'vigilante.local',
    certPath = null,
    keyPath = null,
    clusterName = 'vigilante-dev',
    namespace = 'default',
    onLog = null,
    options = {}
  } = {}) {
    const { targetNamespace, targetTlsSecret, isStandardNs, releaseName: osRelease, ingressHost: dashboardHost } =
      this.resolveTarget({ domain, namespace, options }, { defaultNamespace: 'default', ingressSubdomain: 'siem' });
    const dashboardsRelease = isStandardNs ? 'opensearch-dashboards' : `${targetNamespace}-opensearch-dashboards`;

    await this.prepareNamespaceAndTls({ targetNamespace, targetTlsSecret, clusterName, certPath, keyPath, onLog });

    const kubeEnv = getKubeExecutionEnv();
    const helmCtxArgs = await getHelmContextArgs(clusterName);
    const ctxArgs = await getClusterContextArgs(clusterName);
    if (onLog) onLog('[opensearch] Configuring OpenSearch Helm repository...');
    await execa('helm', ['repo', 'add', 'opensearch', 'https://opensearch-project.github.io/helm-charts/'], { env: kubeEnv });
    await execa('helm', ['repo', 'update', 'opensearch'], { env: kubeEnv });

    if (onLog) onLog(`[opensearch] Deploying OpenSearch cluster '${osRelease}' in namespace '${targetNamespace}'...`);
    const adminSecretName = `${osRelease}-admin-secret`;
    await ensureGeneratedK8sSecret({
      namespace: targetNamespace,
      secretName: adminSecretName,
      clusterName,
      keys: { OPENSEARCH_INITIAL_ADMIN_PASSWORD: () => generateStrongSecret({ requireComplex: true }) }
    });

    const sharedValues = {
      moduleId: this.id,
      customValuesPath: options?.customValuesPath || options?.values,
      customValuesDir: options?.customValuesDir || options?.valuesDir,
      domain, tlsSecretName: targetTlsSecret, namespace: targetNamespace, clusterName, onLog
    };
    const osValuesArgs = await resolveChartValuesArgs({
      ...sharedValues, chartName: 'opensearch',
      defaultValuesPath: path.join(__dirname, 'values', 'opensearch.yaml'),
      replacements: { '{{OPENSEARCH_ADMIN_SECRET}}': adminSecretName }
    });
    const dashboardsValuesArgs = await resolveChartValuesArgs({
      ...sharedValues, chartName: 'opensearch-dashboards',
      defaultValuesPath: path.join(__dirname, 'values', 'opensearch-dashboards.yaml')
    });

    const timeout = options?.timeout || '10m';
    try {
      await execStream('helm', ['upgrade', '--install', '--wait', osRelease, 'opensearch/opensearch', ...helmCtxArgs, '--namespace', targetNamespace, '--timeout', timeout, ...osValuesArgs], { onLog, env: kubeEnv });
      if (onLog) onLog(`[opensearch] Deploying Dashboards '${dashboardsRelease}' (Ingress: https://${dashboardHost})...`);
      await execStream('helm', ['upgrade', '--install', '--wait', dashboardsRelease, 'opensearch/opensearch-dashboards', ...helmCtxArgs, '--namespace', targetNamespace, '--timeout', timeout, ...dashboardsValuesArgs], { onLog, env: kubeEnv });
    } finally {
      await cleanupHelmTempValues(osValuesArgs);
      await cleanupHelmTempValues(dashboardsValuesArgs);
    }

    const rulesManifestPath = path.join(__dirname, 'manifests', 'network-threat-pipeline.yaml');
    try {
      await fs.access(rulesManifestPath);
      if (onLog) onLog(`[opensearch] Applying SIGMA network threat detection rules ConfigMap to '${targetNamespace}'...`);
      await execa('kubectl', ['apply', '-f', rulesManifestPath, '-n', targetNamespace, ...ctxArgs], { env: kubeEnv });
    } catch {
      // Manifest application error is non-fatal
    }

    if (onLog) onLog(`[opensearch] Successfully deployed OpenSearch SIEM in namespace '${targetNamespace}'! Ingress: https://${dashboardHost}`);
  }

  async uninstall({ clusterName = 'vigilante-dev', namespace = null, onLog = null, deleteNamespace = false } = {}) {
    const { targetNamespace, isStandardNs, releaseName: osRelease } = this.resolveTarget({ namespace });
    const dashboardsRelease = isStandardNs ? 'opensearch-dashboards' : `${targetNamespace}-opensearch-dashboards`;
    const kubeEnv = getKubeExecutionEnv();
    const helmCtxArgs = await getHelmContextArgs(clusterName);
    const ctxArgs = await getClusterContextArgs(clusterName);

    for (const [label, rel] of [['OpenSearch Dashboards', dashboardsRelease], ['OpenSearch core cluster', osRelease]]) {
      if (onLog) onLog(`[opensearch] Uninstalling ${label} from namespace '${targetNamespace}'...`);
      try {
        await execa('helm', ['uninstall', rel, '-n', targetNamespace, ...helmCtxArgs], { env: kubeEnv });
      } catch {
        // Ignore if not present
      }
    }

    if (deleteNamespace) {
      await this.deleteTargetNamespace(targetNamespace, { clusterName, onLog, ctxArgs, kubeEnv });
    }
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, ingressHost } = this.resolveTarget({ domain, namespace }, { ingressSubdomain: 'siem' });
    return [
      {
        name: `OpenSearch SIEM Dashboard (${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'Web console for security event monitoring, MITRE threat mapping & dashboards'
      },
      {
        name: `OpenSearch REST API (Internal, ${targetNamespace})`,
        url: `http://opensearch-cluster-master.${targetNamespace}.svc.cluster.local:9200`,
        namespace: targetNamespace,
        description: 'SIEM indices and ECS threat event ingestion API'
      }
    ];
  }

  async simulateThreats({
    clusterName = 'vigilante-dev',
    namespace = null,
    scenarioId = null,
    playbook = null,
    customDir = null,
    onLog = null
  } = {}) {
    const targetNamespace = namespace || this.namespace;
    const { executeThreatPlaybook } = await import('../../engine/threats.js');
    return executeThreatPlaybook({
      playbook: playbook || scenarioId || 'recon-sweep',
      namespace: targetNamespace,
      clusterName,
      customDir,
      onLog
    });
  }
}
