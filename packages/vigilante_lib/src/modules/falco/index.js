import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { BaseModule } from '../base.js';
import {
  BUILTIN_FALCO_RULES,
  validateFalcoRule,
  simulateFalcoEvent,
  aggregateFalcoMetrics,
  evaluateFalcoSoarAction
} from '../../engine/falco.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export class FalcoModule extends BaseModule {
  constructor() {
    super({
      id: 'falco',
      name: 'Falco eBPF Runtime Threat Sensor',
      description: 'Cloud-native runtime threat detection and behavioral alerting powered by eBPF and Falcosidekick',
      category: 'detection',
      version: '0.1.0',
      dependencies: [],
      defaultEnabled: false,
      namespace: 'falco',
      statusLabelSelector: 'app.kubernetes.io/name=falco',
      helm: {
        dir: __dirname,
        deployLabel: 'Falco eBPF sensor',
        successLabel: 'Falco',
        uninstallLabel: 'Falco'
      }
    });
  }

  getRules() {
    return BUILTIN_FALCO_RULES;
  }

  validateRule(ruleDef) {
    return validateFalcoRule(ruleDef);
  }

  simulateEvent(scenarioId = 'shell-spawn', overrides = {}) {
    return simulateFalcoEvent(scenarioId, overrides);
  }

  getMetrics(events = []) {
    return aggregateFalcoMetrics(events);
  }

  evaluateSoar(event) {
    return evaluateFalcoSoarAction(event);
  }

  getDriverInfo() {
    return {
      kind: 'modern_ebpf',
      driver: 'falco_modern_ebpf',
      description: 'Kernel-space ring-buffer probes without out-of-tree kernel modules',
      probeSource: 'CO-RE (Compile Once - Run Everywhere) BTF vmlinux',
      bufferCpus: 2,
      syscallCategories: ['process', 'filesystem', 'network', 'k8s_audit', 'kernel']
    };
  }

  async getEndpoints({ domain = 'vigilante.local', namespace = null } = {}) {
    const { targetNamespace, ingressHost } = this.resolveTarget({ domain, namespace });
    return [
      {
        name: `Falcosidekick UI (${targetNamespace})`,
        url: `https://${ingressHost}`,
        namespace: targetNamespace,
        description: 'Falcosidekick runtime alert visualization dashboard'
      },
      {
        name: `Falcosidekick Event Endpoint (Internal, ${targetNamespace})`,
        url: `falco.${targetNamespace}.svc.cluster.local:2801`,
        namespace: targetNamespace,
        description: 'Internal HTTP event sink for Falco security events'
      }
    ];
  }
}
