import path from 'node:path';
import { fileURLToPath } from 'node:url';
import fs from 'node:fs/promises';
import os from 'node:os';
import { VigilBaseModule } from '../vigil-soc/index.js';
import { loadConfig, saveConfig } from '../../engine/config.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export const DEFAULT_VIGIL_LOCAL_CHART_PATH = '/opt/vigil/infra/helm/vigil';

export class VigilLocalModule extends VigilBaseModule {
  constructor() {
    super({
      id: 'vigil-local',
      name: 'Vigil AI SOC (Local Source / Dev)',
      description: 'Vigil Autonomous AI-Native SOC Platform installed directly from local checkout',
      category: 'soc',
      version: '0.6.0',
      dependencies: ['opensearch'],
      defaultEnabled: false,
      namespace: 'vigil-local',
      helm: {
        dir: __dirname,
        chartName: 'vigil',
        releaseBase: 'vigil-local',
        ingressSubdomain: 'vigil-local',
        wait: false,
        timeout: '10m',
        setIngress: false,
        useProvider: true,
        ingressPlaceholder: true,
        deployLabel: 'local Vigil AI SOC',
        successLabel: 'Vigil AI SOC (Local)',
        uninstallLabel: 'Vigil AI SOC (Local)'
      }
    });
  }

  get description() {
    return `Vigil Autonomous AI-Native SOC Platform installed directly from local checkout at ${this.getChartPath()}`;
  }

  set description(val) {
    this._description = val;
  }

  getChartPath() {
    const cfg = loadConfig();
    return process.env.VIGIL_LOCAL_CHART_PATH ||
      cfg?.modules?.vigilLocal?.chartPath ||
      cfg?.vigilLocalChartPath ||
      DEFAULT_VIGIL_LOCAL_CHART_PATH;
  }

  async setChartPath(newPath) {
    if (!newPath || typeof newPath !== 'string') {
      throw new Error('Chart path must be a non-empty string');
    }
    const cleanInput = newPath.trim();
    const expanded = cleanInput.startsWith('~') ? path.join(os.homedir(), cleanInput.slice(1)) : cleanInput;
    const resolved = path.resolve(expanded);

    const cfg = loadConfig();
    cfg.modules = cfg.modules || {};
    cfg.modules.vigilLocal = cfg.modules.vigilLocal || {};
    cfg.modules.vigilLocal.chartPath = resolved;
    cfg.vigilLocalChartPath = resolved;
    await saveConfig(cfg);

    let exists = false;
    try {
      await fs.access(path.join(resolved, 'Chart.yaml'));
      exists = true;
    } catch {
      exists = false;
    }

    return { path: resolved, exists };
  }

  async resolveLocalChartPath(options = {}) {
    const candidatePath = options?.chartPath || this.getChartPath();
    const expanded = candidatePath.startsWith('~') ? path.join(os.homedir(), candidatePath.slice(1)) : candidatePath;
    const resolved = path.resolve(expanded);

    try {
      await fs.access(path.join(resolved, 'Chart.yaml'));
      return resolved;
    } catch {
      throw new Error(
        `Local Vigil Helm chart not found at '${resolved}'. ` +
        `Please ensure the repository is checked out or configure 'vigilLocalChartPath' in config.yaml.`
      );
    }
  }

  async resolveHelmChartPath({ options, onLog }) {
    const chartPath = await this.resolveLocalChartPath(options);
    if (onLog) onLog(`[vigil-local] Resolved local Vigil Helm chart: ${chartPath}`);
    return chartPath;
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, ingressHost } = this.resolveTarget({ domain, namespace });
    return [
      {
        name: `Vigil AI SOC Platform (Local, ${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'Vigil autonomous AI SOC investigation platform running from local repository checkout'
      },
      {
        name: `Vigil Backend API (Local, ${targetNamespace})`,
        url: `http://vigil-backend.${targetNamespace}.svc.cluster.local:6987`,
        namespace: targetNamespace,
        description: 'Vigil REST API & real-time investigation endpoints'
      }
    ];
  }
}
