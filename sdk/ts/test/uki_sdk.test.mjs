import test from 'node:test';
import assert from 'node:assert/strict';
import {
  UkiApiPathSchema,
  UkiDesiredConfigSchema,
  translateDesiredStateToUkiConfig,
} from '../dist/index.js';

test('translates Ecosystem OS DesiredState into standalone UkiDesiredConfig', () => {
  const cfg = translateDesiredStateToUkiConfig(
    {
      hostedEdge: {
        enabled: true,
        wan: { device: 'ens3' },
        lan: { device: 'ens4' },
        portForwards: [
          { proto: 'tcp', wanPort: 443, targetIp: '10.10.0.2', targetPort: 443, comment: 'https-proxy' },
        ],
        plugins: ['ebpf-threat-harvester'],
      },
      rules: [
        { action: 'pass', protocol: 'tcp', destinationPort: '22', description: 'allow-ssh', enabled: true },
      ],
    },
    { confirmTimeoutSec: 60 },
  );

  const parsed = UkiDesiredConfigSchema.parse(cfg);
  assert.equal(parsed.wanInterface, 'ens3');
  assert.equal(parsed.lanInterface, 'ens4');
  assert.equal(parsed.firewall?.portForwards?.length, 1);
  assert.equal(parsed.firewall?.rules?.[0]?.dstPort, 22);
  assert.equal(parsed.harvester?.enabled, true);
  assert.equal(parsed.confirmTimeoutSec, 60);
});

test('validates UKI API paths fail-closed against traversal and schemes', () => {
  assert.equal(UkiApiPathSchema.safeParse('/openapi.json').success, true);
  assert.equal(UkiApiPathSchema.safeParse('/api/v1/config/compile').success, true);
  assert.equal(UkiApiPathSchema.safeParse('/api/v1/../secret').success, false);
  assert.equal(UkiApiPathSchema.safeParse('https://evil.example/api/v1/status').success, false);
  assert.equal(UkiApiPathSchema.safeParse('/etc/passwd').success, false);
});
