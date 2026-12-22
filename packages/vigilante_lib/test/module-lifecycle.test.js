import { describe, it, beforeEach, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import {
  BaseModule,
  globalModuleRegistry,
  SuricataModule,
  BloodHoundModule,
  FalcoModule,
  FlamingoModule,
  OpenVASModule,
  VigilSOCModule,
  VigilLocalModule,
  KCTFModule
} from '../src/index.js';
import { OpenSearchModule } from '../src/modules/opensearch/index.js';

async function createFakeBinDir() {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'vigilante-mod-test-'));
  const logFile = path.join(dir, 'invocations.jsonl');

  const writeBin = async (name, body) => {
    const file = path.join(dir, name);
    await fs.writeFile(file, `#!/usr/bin/env node\n${body}\n`, { mode: 0o755 });
  };

  const logSnippet = `
    const fs = require('node:fs');
    const logPath = process.env.VIGIL_TEST_LOG;
    let stdin = '';
    if (!process.stdin.isTTY) { try { stdin = fs.readFileSync(0, 'utf8'); } catch {} }
    fs.appendFileSync(logPath, JSON.stringify({ bin: ${JSON.stringify('__BIN__')}, args: process.argv.slice(2), stdin }) + '\\n');
  `;

  await writeBin('kubectl', `
    ${logSnippet.replace('__BIN__', 'kubectl')}
    const raw = process.argv.slice(2);
    const args = raw[0] === '--context' ? raw.slice(2) : raw;
    if (args[0] === 'config' && args[1] === 'get-contexts') {
      process.stdout.write('k3d-vigilante-dev\\nk3s\\n');
    } else if (args[0] === 'get' && args[1] === 'pods') {
      process.stdout.write(process.env.VIGIL_TEST_PODS || '{"items":[]}');
    } else if (args[0] === 'get' && args[1] === 'challenges.kctf.dev') {
      process.stdout.write(process.env.VIGIL_TEST_CHALLENGES || '{"items":[]}');
    } else if (args[0] === 'get' && args[1] === 'secret') {
      process.exit(1);
    }
  `);

  await writeBin('helm', logSnippet.replace('__BIN__', 'helm'));

  return { dir, logFile };
}

async function readInvocations(logFile) {
  const raw = await fs.readFile(logFile, 'utf8').catch(() => '');
  return raw.trim().split('\n').filter(Boolean).map(line => JSON.parse(line));
}

describe('Vigilante BaseModule shared Kubernetes/Helm lifecycle', () => {
  const savedEnv = {};
  const envKeys = ['PATH', 'VIGIL_TEST_LOG', 'VIGIL_TEST_PODS', 'VIGIL_TEST_CHALLENGES', 'KUBECONFIG', 'XDG_CONFIG_HOME'];
  let tmpDir;
  let logFile;

  beforeEach(async () => {
    ({ dir: tmpDir, logFile } = await createFakeBinDir());
    for (const k of envKeys) savedEnv[k] = process.env[k];
    process.env.PATH = `${tmpDir}:${process.env.PATH || ''}`;
    process.env.VIGIL_TEST_LOG = logFile;
    process.env.KUBECONFIG = path.join(tmpDir, 'kubeconfig');
    process.env.XDG_CONFIG_HOME = path.join(tmpDir, 'xdg');
    delete process.env.VIGIL_TEST_PODS;
    delete process.env.VIGIL_TEST_CHALLENGES;
  });

  afterEach(async () => {
    for (const k of envKeys) {
      if (savedEnv[k] === undefined) delete process.env[k];
      else process.env[k] = savedEnv[k];
    }
    await fs.rm(tmpDir, { recursive: true, force: true });
  });

  it('registers all 12 modules with expected namespaces and standard/custom endpoints', async () => {
    const mods = globalModuleRegistry.getAll();
    assert.equal(mods.length, 12);

    for (const mod of mods) {
      const stdEps = await mod.getEndpoints({ domain: 'lab.local', namespace: 'default' });
      const customEps = await mod.getEndpoints({ domain: 'lab.local', namespace: 'tenant-a' });
      assert.ok(stdEps.length >= 1, `${mod.id} should return endpoints`);
      assert.ok(stdEps[0].url.includes('.lab.local'), `${mod.id} standard URL should include domain`);
      assert.ok(customEps[0].url.includes('tenant-a-'), `${mod.id} custom ns URL should prefix namespace`);
    }

    assert.equal(globalModuleRegistry.get('opensearch').namespace, undefined);
    assert.equal(globalModuleRegistry.get('suricata').tlsSecretName, 'suricata-tls');
  });

  it('throws on bare BaseModule without helm config for install() and uninstall()', async () => {
    const bare = new BaseModule({ id: 'bare', name: 'Bare Module', description: 'test' });
    await assert.rejects(() => bare.install(), /must implement the install\(\) method/);
    await assert.rejects(() => bare.uninstall(), /must implement the uninstall\(\) method/);
  });

  it('runs standard Helm install/uninstall with --wait, ingress --set, and temp-values cleanup', async () => {
    const mod = new SuricataModule();
    await mod.install({ domain: 'lab.local', namespace: 'soc-a', clusterName: 'vigilante-dev' });
    await mod.uninstall({ namespace: 'soc-a', clusterName: 'vigilante-dev' });

    const calls = await readInvocations(logFile);
    const helmCall = calls.find(c => c.bin === 'helm' && c.args[0] === 'upgrade');
    assert.ok(helmCall);
    assert.ok(helmCall.args.includes('--wait'));
    assert.ok(helmCall.args.includes('soc-a-suricata'));
    assert.ok(helmCall.args.includes('ingress.hosts[0].host=soc-a-suricata.lab.local'));
    assert.ok(helmCall.args.includes('ingress.tls[0].secretName=soc-a-tls'));
    assert.ok(calls.some(c => c.bin === 'helm' && c.args[0] === 'uninstall' && c.args[1] === 'soc-a-suricata'));

    const fIdx = helmCall.args.indexOf('-f');
    assert.ok(fIdx !== -1);
    await assert.rejects(() => fs.access(helmCall.args[fIdx + 1]), /ENOENT/);
  });

  it('creates generated secrets for BloodHound and OpenVAS and honors --timeout / no-ingress flags', async () => {
    await new BloodHoundModule().install({ domain: 'lab.local', namespace: 'bloodhound' });
    await new OpenVASModule().install({ domain: 'lab.local', namespace: 'openvas' });

    const calls = await readInvocations(logFile);
    const helmCalls = calls.filter(c => c.bin === 'helm' && c.args[0] === 'upgrade');
    assert.equal(helmCalls.length, 2);

    const [bh, ovas] = helmCalls;
    assert.ok(bh.args.includes('--wait'));
    assert.ok(bh.args.indexOf('existingSecret=bloodhound-secrets') < bh.args.indexOf('-f'));
    assert.ok(bh.args.includes('ingress.hosts[0].host=bloodhound.lab.local'));

    assert.equal(ovas.args.includes('--wait'), false);
    assert.ok(ovas.args.includes('--timeout'));
    assert.ok(ovas.args.includes('10m'));
    assert.ok(ovas.args.indexOf('existingSecret=openvas-admin') < ovas.args.indexOf('-f'));
    assert.equal(ovas.args.some(a => a.startsWith('ingress.hosts[0].host=')), false);
  });

  it('deletes PVCs and non-system namespaces on uninstall while protecting default and kube-system', async () => {
    const mod = new FlamingoModule();
    await mod.uninstall({ namespace: 'flamingo-custom', deleteNamespace: true });
    await mod.uninstall({ namespace: 'default', deleteNamespace: true });
    await mod.uninstall({ namespace: 'kube-system', deleteNamespace: true });

    const calls = await readInvocations(logFile);
    assert.ok(calls.some(c => c.bin === 'helm' && c.args[0] === 'uninstall' && c.args[1] === 'flamingo-custom-flamingo'));
    assert.ok(calls.some(c => c.bin === 'kubectl' && c.args[0] === 'delete' && c.args[1] === 'pvc' && c.args.includes('app.kubernetes.io/name=flamingo')));
    assert.ok(calls.some(c => c.bin === 'kubectl' && c.args[0] === 'delete' && c.args[1] === 'namespace' && c.args[2] === 'flamingo-custom'));
    assert.equal(calls.some(c => c.bin === 'kubectl' && c.args[0] === 'delete' && c.args[1] === 'namespace' && c.args[2] === 'default'), false);
    assert.equal(calls.some(c => c.bin === 'kubectl' && c.args[0] === 'delete' && c.args[1] === 'namespace' && c.args[2] === 'kube-system'), false);
  });

  it('shares Vigil lifecycle across VigilSOCModule and VigilLocalModule and fails fast on missing local chart', async () => {
    const localMod = new VigilLocalModule();
    await assert.rejects(
      () => localMod.install({ options: { chartPath: path.join(tmpDir, 'missing-chart'), skipLdapSync: true } }),
      /Local Vigil Helm chart not found/
    );
    assert.equal((await readInvocations(logFile)).length, 0);

    const fakeChart = path.join(tmpDir, 'local-vigil-chart');
    await fs.mkdir(fakeChart, { recursive: true });
    await fs.writeFile(path.join(fakeChart, 'Chart.yaml'), 'apiVersion: v2\nname: vigil\nversion: 0.1.0\n');

    await new VigilSOCModule().install({ domain: 'lab.local', options: { skipLdapSync: true, provider: 'k3s' } });
    await localMod.install({ domain: 'lab.local', options: { chartPath: fakeChart, skipLdapSync: true, provider: 'k3s' } });

    const helmCalls = (await readInvocations(logFile)).filter(c => c.bin === 'helm' && c.args[0] === 'upgrade');
    assert.equal(helmCalls.length, 2);
    assert.ok(helmCalls[0].args.includes('vigil'));
    assert.ok(helmCalls[0].args.includes('secrets.existingSecret=vigil-secrets'));
    assert.ok(helmCalls[0].args.includes('--kube-context') && helmCalls[0].args.includes('k3s'));
    assert.ok(helmCalls[1].args.includes('vigil-local'));
    assert.ok(helmCalls[1].args.includes(fakeChart));
    assert.ok(helmCalls[1].args.includes('secrets.existingSecret=vigil-local-secrets'));
    assert.ok(helmCalls[1].args.includes('--kube-context') && helmCalls[1].args.includes('k3s'));
  });

  it('parses pod readiness, label selectors, OpenVAS namespace validation, and kCTF challenges in status()', async () => {
    process.env.VIGIL_TEST_PODS = JSON.stringify({
      items: [{ metadata: { name: 'pod-1' }, status: { phase: 'Running', containerStatuses: [{ ready: true, restartCount: 1 }] } }]
    });
    const falcoSt = await new FalcoModule().status({ domain: 'lab.local' });
    assert.equal(falcoSt.installed, true);
    assert.equal(falcoSt.status, 'Ready');
    assert.equal(falcoSt.pods[0].restarts, 1);

    const calls = await readInvocations(logFile);
    assert.ok(calls.some(c => c.bin === 'kubectl' && c.args.includes('-l') && c.args.includes('app.kubernetes.io/name=falco')));

    await assert.rejects(() => new OpenVASModule().status({ namespace: '../bad' }), /Invalid namespace/);

    process.env.VIGIL_TEST_PODS = JSON.stringify({
      items: [{ metadata: { name: 'kctf-1' }, status: { phase: 'Pending', containerStatuses: [{ ready: false, restartCount: 0 }] } }]
    });
    process.env.VIGIL_TEST_CHALLENGES = JSON.stringify({
      items: [{ metadata: { name: 'web-flag' }, spec: { category: 'web', deployed: true, powDifficultySeconds: 5 } }]
    });
    const kctfSt = await new KCTFModule().status({ domain: 'lab.local' });
    assert.equal(kctfSt.status, 'Deploying / Running');
    assert.equal(kctfSt.challenges.length, 1);
    assert.equal(kctfSt.challenges[0].name, 'web-flag');
  });

  it('exercises OpenSearch multi-release install/uninstall and kCTF manifest install/uninstall', async () => {
    const osMod = new OpenSearchModule();
    await osMod.install({ domain: 'lab.local', namespace: 'siem-a' });
    await osMod.uninstall({ namespace: 'siem-a', deleteNamespace: true });

    const kctfMod = new KCTFModule();
    await kctfMod.install({ domain: 'lab.local', namespace: 'ctf-a' });
    await kctfMod.uninstall({ namespace: 'ctf-a', deleteNamespace: true });

    const calls = await readInvocations(logFile);
    const osUpgrades = calls.filter(c => c.bin === 'helm' && c.args[0] === 'upgrade');
    assert.equal(osUpgrades.length, 2);
    assert.ok(osUpgrades[0].args.includes('siem-a-opensearch'));
    assert.ok(osUpgrades[1].args.includes('siem-a-opensearch-dashboards'));
    assert.ok(calls.some(c => c.bin === 'helm' && c.args[0] === 'uninstall' && c.args[1] === 'siem-a-opensearch-dashboards'));
    assert.ok(calls.some(c => c.bin === 'helm' && c.args[0] === 'uninstall' && c.args[1] === 'siem-a-opensearch'));

    const rbacApply = calls.find(c => c.bin === 'kubectl' && c.args[0] === 'apply' && c.args.includes('-f') && c.stdin.includes('RoleBinding'));
    assert.ok(rbacApply, 'kCTF RBAC manifest should be applied via stdin');
    assert.ok(rbacApply.stdin.includes('namespace: ctf-a'), 'kCTF RBAC should rewrite namespace: kctf');
    assert.ok(calls.some(c => c.bin === 'kubectl' && c.args[0] === 'delete' && c.args[1] === 'namespace' && c.args[2] === 'ctf-a'));
  });
});
