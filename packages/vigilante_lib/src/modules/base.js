import { execa } from 'execa';
import path from 'node:path';
import { execStream } from '../utils/exec.js';
import { applyK8sTlsSecret } from '../engine/certs.js';
import { ensureNamespace, getClusterContextArgs, getHelmContextArgs, getKubeExecutionEnv } from '../engine/k8s.js';
import { assertDnsLabel } from '../engine/config.js';
import { resolveChartValuesArgs, cleanupHelmTempValues } from '../engine/helm.js';

/**
 * BaseModule implements the shared Kubernetes/Helm lifecycle for all Vigilante modules.
 */
export class BaseModule {
  /**
   * @param {Object} metadata
   * @param {string} metadata.id - Unique identifier for the module
   * @param {string} metadata.name - Human-readable display name
   * @param {string} metadata.description - Description of package capabilities
   * @param {string} [metadata.category='general'] - Category (e.g. 'siem', 'ids', 'telemetry', 'analytics')
   * @param {string} [metadata.version='1.0.0'] - Module version
   * @param {string[]} [metadata.dependencies=[]] - IDs of dependent modules
   * @param {boolean} [metadata.defaultEnabled=true] - Whether pre-selected by default
   * @param {string} [metadata.namespace] - Default Kubernetes namespace
   * @param {string} [metadata.tlsSecretName] - Default TLS secret name
   * @param {Object|null} [metadata.helm=null] - Declarative Helm chart config for standard single-chart modules
   * @param {string|null} [metadata.statusLabelSelector=null] - Optional pod label selector for status()
   * @param {boolean} [metadata.validateStatusNamespace=false] - Validate namespace as DNS label in status()
   * @param {string|null} [metadata.deletePvcSelector=null] - Optional PVC label selector deleted during uninstall()
   */
  constructor({
    id,
    name,
    description,
    category = 'general',
    version = '1.0.0',
    dependencies = [],
    defaultEnabled = true,
    namespace = undefined,
    tlsSecretName = undefined,
    helm = null,
    statusLabelSelector = null,
    validateStatusNamespace = false,
    deletePvcSelector = null
  }) {
    if (!id || !name) {
      throw new Error('BaseModule must be initialized with at least an id and name.');
    }
    this.id = id;
    this.name = name;
    this.description = description;
    this.category = category;
    this.version = version;
    this.dependencies = dependencies;
    this.defaultEnabled = defaultEnabled;
    if (namespace !== undefined) {
      this.namespace = namespace;
      this.tlsSecretName = tlsSecretName ?? `${namespace}-tls`;
    } else if (tlsSecretName !== undefined) {
      this.tlsSecretName = tlsSecretName;
    }
    this.helm = helm;
    this.statusLabelSelector = statusLabelSelector;
    this.validateStatusNamespace = validateStatusNamespace;
    this.deletePvcSelector = deletePvcSelector;
  }

  /**
   * Resolve namespace, TLS secret, release name, and ingress host for a module invocation.
   */
  resolveTarget(
    { domain = 'vigilante.local', namespace = null, options = null } = {},
    {
      releaseBase = this.helm?.releaseBase || this.id,
      ingressSubdomain = this.helm?.ingressSubdomain || this.id,
      defaultNamespace = this.namespace
    } = {}
  ) {
    const targetNamespace = namespace || options?.namespace || defaultNamespace;
    const targetTlsSecret = `${targetNamespace}-tls`;
    const isStandardNs = targetNamespace === 'default' || targetNamespace === this.id;
    const releaseName = isStandardNs ? releaseBase : `${targetNamespace}-${releaseBase}`;
    const ingressHost = isStandardNs ? `${ingressSubdomain}.${domain}` : `${targetNamespace}-${ingressSubdomain}.${domain}`;
    return { targetNamespace, targetTlsSecret, isStandardNs, releaseName, ingressHost };
  }

  /**
   * Ensure target namespace exists and optionally inject the Ingress TLS secret.
   */
  async prepareNamespaceAndTls({
    targetNamespace,
    targetTlsSecret,
    clusterName = 'vigilante-dev',
    certPath = null,
    keyPath = null,
    provider = null,
    useProvider = false,
    onLog = null
  }) {
    if (onLog) onLog(`[${this.id}] Preparing namespace '${targetNamespace}' on cluster '${clusterName}'...`);
    await ensureNamespace(targetNamespace, useProvider ? { clusterName, provider, onLog } : { onLog });

    if (certPath && keyPath) {
      if (onLog) onLog(`[${this.id}] Injecting TLS secret '${targetTlsSecret}' into namespace '${targetNamespace}'...`);
      await applyK8sTlsSecret(
        useProvider
          ? { namespace: targetNamespace, secretName: targetTlsSecret, certPath, keyPath, clusterName, provider, onLog }
          : { namespace: targetNamespace, secretName: targetTlsSecret, certPath, keyPath }
      );
    }
  }

  /**
   * Delete a non-system namespace if requested during uninstall.
   */
  async deleteTargetNamespace(targetNamespace, { clusterName = 'vigilante-dev', provider = null, onLog = null, ctxArgs = null, kubeEnv = null } = {}) {
    if (targetNamespace === 'default' || targetNamespace === 'kube-system') return;
    const env = kubeEnv || getKubeExecutionEnv();
    const args = ctxArgs || await getClusterContextArgs(clusterName, provider);
    if (onLog) onLog(`[${this.id}] Deleting namespace '${targetNamespace}'...`);
    try {
      await execa('kubectl', ['delete', 'namespace', targetNamespace, '--timeout=60s', ...args], { env });
    } catch {
      // Ignore if already deleted
    }
  }

  /**
   * Query pods in the module's target namespace and map them to normalized status entries.
   */
  async queryPods({ targetNamespace, clusterName = 'vigilante-dev', provider = null, labelSelector = this.statusLabelSelector } = {}) {
    const kubeEnv = getKubeExecutionEnv();
    const ctxArgs = await getClusterContextArgs(clusterName, provider);
    const args = ['get', 'pods', '-n', targetNamespace];
    if (labelSelector) args.push('-l', labelSelector);
    args.push(...ctxArgs, '--request-timeout=3s', '-o', 'json');

    const { stdout: podsJson } = await execa('kubectl', args, { env: kubeEnv });
    const parsed = JSON.parse(podsJson);
    const pods = (parsed.items || []).map(p => ({
      name: p.metadata.name,
      namespace: p.metadata.namespace || targetNamespace,
      phase: p.status.phase,
      ready: p.status.containerStatuses?.every(c => c.ready) || false,
      restarts: p.status.containerStatuses?.reduce((acc, c) => acc + c.restartCount, 0) || 0
    }));
    return { pods, ctxArgs, kubeEnv };
  }

  /**
   * Install the package onto the cluster using the declarative Helm config on `this.helm`.
   */
  async install({
    domain = 'vigilante.local',
    certPath = null,
    keyPath = null,
    clusterName = 'vigilante-dev',
    namespace = null,
    onLog = null,
    options = {}
  } = {}) {
    if (!this.helm) {
      throw new Error(`Module ${this.id} must implement the install() method.`);
    }

    const cfg = this.helm;
    const useProvider = Boolean(cfg.useProvider);
    const provider = useProvider ? (options?.provider || null) : null;
    const target = this.resolveTarget({ domain, namespace, options });
    const { targetNamespace, targetTlsSecret, releaseName, ingressHost } = target;
    const chartName = cfg.chartName || this.id;
    const chartPath = this.resolveHelmChartPath
      ? await this.resolveHelmChartPath({ options, onLog, target })
      : path.join(cfg.dir, 'charts', chartName);

    await this.prepareNamespaceAndTls({
      targetNamespace, targetTlsSecret, clusterName, certPath, keyPath, provider, useProvider, onLog
    });

    if (onLog) onLog(`[${this.id}] Deploying ${cfg.deployLabel || this.name} '${releaseName}' (Ingress: https://${ingressHost})...`);

    const kubeEnv = getKubeExecutionEnv();
    const helmCtxArgs = await getHelmContextArgs(clusterName, provider);
    const valuesArgs = await resolveChartValuesArgs({
      moduleId: this.id,
      chartName,
      defaultValuesPath: path.join(cfg.dir, 'values', cfg.valuesFile || `${chartName}.yaml`),
      customValuesPath: options?.customValuesPath || options?.values,
      customValuesDir: options?.customValuesDir || options?.valuesDir,
      domain,
      tlsSecretName: targetTlsSecret,
      namespace: targetNamespace,
      clusterName,
      ...(cfg.ingressPlaceholder ? { replacements: { '{{INGRESS_HOST}}': ingressHost } } : {}),
      onLog
    });

    const hookCtx = { domain, certPath, keyPath, clusterName, provider, options, onLog, ...target };
    let hookResult = null;
    try {
      hookResult = this.beforeHelmInstall ? await this.beforeHelmInstall(hookCtx) : null;
      const helmArgs = [
        'upgrade', '--install',
        ...(cfg.wait === false ? [] : ['--wait']),
        releaseName, chartPath,
        ...helmCtxArgs,
        '--namespace', targetNamespace,
        ...(cfg.timeout ? ['--timeout', options?.timeout || cfg.timeout] : []),
        ...(hookResult?.preValuesArgs || []),
        ...valuesArgs,
        ...(hookResult?.postValuesArgs || []),
        ...(cfg.setIngress === false ? [] : [
          '--set', `ingress.hosts[0].host=${ingressHost}`,
          '--set', `ingress.tls[0].secretName=${targetTlsSecret}`,
          '--set', `ingress.tls[0].hosts[0]=${ingressHost}`
        ])
      ];
      await execStream('helm', helmArgs, { onLog, env: kubeEnv });
      if (onLog) onLog(`[${this.id}] Successfully deployed ${cfg.successLabel || this.name} in namespace '${targetNamespace}'! Ingress: https://${ingressHost}`);
      if (this.afterHelmInstall) await this.afterHelmInstall({ ...hookCtx, hookResult });
    } finally {
      await cleanupHelmTempValues(valuesArgs);
      if (hookResult?.cleanup) await hookResult.cleanup();
    }
  }

  /**
   * Uninstall the package and optionally clean up PVCs and namespace.
   */
  async uninstall({ clusterName = 'vigilante-dev', namespace = null, onLog = null, deleteNamespace = false, options = {} } = {}) {
    if (!this.helm) {
      throw new Error(`Module ${this.id} must implement the uninstall() method.`);
    }

    const useProvider = Boolean(this.helm.useProvider);
    const provider = useProvider ? (options?.provider || null) : null;
    const { targetNamespace, releaseName } = this.resolveTarget({ namespace });
    const kubeEnv = getKubeExecutionEnv();
    const helmCtxArgs = await getHelmContextArgs(clusterName, provider);
    const ctxArgs = await getClusterContextArgs(clusterName, provider);

    if (onLog) onLog(`[${this.id}] Uninstalling ${this.helm.uninstallLabel || this.name} from namespace '${targetNamespace}'...`);

    if (this.beforeHelmUninstall) {
      await this.beforeHelmUninstall({ targetNamespace, releaseName, clusterName, provider, onLog, options });
    }

    try {
      await execa('helm', ['uninstall', releaseName, '-n', targetNamespace, ...helmCtxArgs], { env: kubeEnv });
    } catch {
      // Ignore if already uninstalled
    }

    if (this.deletePvcSelector) {
      try {
        await execa('kubectl', [
          'delete', 'pvc', '-n', targetNamespace, '-l', this.deletePvcSelector, ...ctxArgs, '--ignore-not-found=true'
        ], { env: kubeEnv });
      } catch {
        // Ignore if the API is unreachable
      }
    }

    if (deleteNamespace) {
      await this.deleteTargetNamespace(targetNamespace, { clusterName, provider, onLog, ctxArgs, kubeEnv });
    }
  }

  /**
   * Check installation and health status of the module.
   */
  async status({ domain = 'vigilante.local', clusterName = 'vigilante-dev', namespace = null, options = {} } = {}) {
    const rawNs = namespace || this.namespace;
    const targetNamespace = this.validateStatusNamespace ? assertDnsLabel(rawNs, 'namespace') : rawNs;
    const provider = this.helm?.useProvider ? (options?.provider || null) : null;

    try {
      const { pods } = await this.queryPods({ targetNamespace, clusterName, provider });
      const isInstalled = pods.length > 0;
      const allReady = isInstalled && pods.every(p => p.ready || p.phase === 'Succeeded');

      return {
        id: this.id,
        name: this.name,
        namespace: targetNamespace,
        installed: isInstalled,
        status: allReady ? 'Ready' : isInstalled ? 'Deploying / Degraded' : 'Not Installed',
        pods,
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
        endpoints: []
      };
    }
  }

  /**
   * Get list of accessible web / API endpoints for this module.
   */
  async getEndpoints(context) {
    return [];
  }
}
