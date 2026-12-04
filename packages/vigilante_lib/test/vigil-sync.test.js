import { describe, it } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import vm from 'node:vm';
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { load as yamlLoad, loadAll as yamlLoadAll } from 'js-yaml';

import {
  formatHostPort,
  resolvePodReachableLdapTarget,
  buildDexManifests,
  buildInClusterSyncScriptSource,
  buildVigilSyncCronJobManifests
} from '../src/engine/vigil-sync.js';
import {
  readArgOption,
  resolveDefaultReleaseName,
  resolveDefaultIngressHost,
  runVigilCli
} from '../src/cli/vigil.js';

const execFileAsync = promisify(execFile);

describe('vigil-sync & vigil CLI hardening', () => {
  it('formatHostPort brackets IPv6 literals without double-bracketing', () => {
    assert.equal(formatHostPort('127.0.0.1', 389), '127.0.0.1:389');
    assert.equal(formatHostPort('ldap.example.com', 636), 'ldap.example.com:636');
    assert.equal(formatHostPort('::1', 636), '[::1]:636');
    assert.equal(formatHostPort('[::1]', 636), '[::1]:636');
    assert.equal(formatHostPort('2001:db8::10', 1389), '[2001:db8::10]:1389');
  });

  it('resolvePodReachableLdapTarget preserves IPv6 brackets and rewrites loopback for k3d', () => {
    const k3dTarget = resolvePodReachableLdapTarget(
      { uri: 'ldap://[::1]:1389', startTls: false },
      'k3d'
    );
    assert.equal(k3dTarget.host, 'host.k3d.internal');
    assert.equal(k3dTarget.port, 1389);
    assert.equal(k3dTarget.uri, 'ldap://host.k3d.internal:1389');

    const ipv6Target = resolvePodReachableLdapTarget(
      { uri: 'ldaps://[fd00:abcd::42]:636', startTls: false },
      'k3s'
    );
    assert.equal(ipv6Target.host, 'fd00:abcd::42');
    assert.equal(ipv6Target.port, 636);
    assert.equal(ipv6Target.uri, 'ldaps://[fd00:abcd::42]:636');
  });

  it('buildDexManifests configures uniqueMember matcher and brackets IPv6 LDAP hosts', () => {
    const manifestsYaml = buildDexManifests({
      namespace: 'vigil-local',
      ingressHost: 'vigil-local.axonwall.local',
      tlsSecretName: 'vigil-local-tls',
      ldapCfg: {
        baseDN: 'dc=axonwall,dc=local',
        userSearchBase: 'ou=users,dc=axonwall,dc=local',
        groupSearchBase: 'ou=groups,dc=axonwall,dc=local',
        bindDN: 'cn=readonly,dc=axonwall,dc=local',
        bindPassword: 'secret',
        tlsRejectUnauthorized: true
      },
      podLdapTarget: {
        host: '2001:db8::42',
        port: 636,
        useTls: true,
        startTls: false,
        insecureNoSSL: false
      },
      clientSecret: 'dex-client-secret'
    });

    const docs = [];
    yamlLoadAll(manifestsYaml, doc => {
      if (doc) docs.push(doc);
    });
    const configMap = docs.find(d => d?.kind === 'ConfigMap' && d?.metadata?.name === 'vigil-dex-config');
    assert.ok(configMap, 'Dex ConfigMap manifest must exist');
    const dexCfg = yamlLoad(configMap.data['config.yaml']);
    const ldapCfg = dexCfg.connectors[0].config;
    assert.equal(ldapCfg.host, '[2001:db8::42]:636');
    assert.deepEqual(ldapCfg.groupSearch.userMatchers, [
      { userAttr: 'uid', groupAttr: 'memberUid' },
      { userAttr: 'DN', groupAttr: 'member' },
      { userAttr: 'DN', groupAttr: 'uniqueMember' }
    ]);
  });

  it('buildVigilSyncCronJobManifests sets activeDeadlineSeconds and passes IPv6 target cleanly', () => {
    const manifestsYaml = buildVigilSyncCronJobManifests({
      namespace: 'vigil-soc',
      backendServiceName: 'vigil-backend',
      ldapCfg: { baseDN: 'dc=axonwall,dc=local', bindPassword: 'pw' },
      podLdapTarget: { uri: 'ldaps://[2001:db8::42]:636' },
      scimToken: 'scim-secret'
    });

    const docs = [];
    yamlLoadAll(manifestsYaml, doc => {
      if (doc) docs.push(doc);
    });
    const cron = docs.find(d => d?.kind === 'CronJob');
    assert.ok(cron, 'CronJob manifest must exist');
    assert.equal(cron.spec.jobTemplate.spec.activeDeadlineSeconds, 110);
  });

  it('buildInClusterSyncScriptSource bounds-checks BER lengths, strips IPv6 brackets, and is syntactically valid ESM', async () => {
    const script = buildInClusterSyncScriptSource();
    assert.match(script, /LDAP_TIMEOUT_MS = 15000/);
    assert.match(script, /AbortSignal\.timeout\(20000\)/);
    assert.match(script, /replace\(\/\^\\\[\|\\\]\$\/g, ''\)/);

    const match = script.match(/function berDecLen[\s\S]*?function encodeFilter/);
    assert.ok(match, 'berDecLen/berDecEl helpers must exist');
    const fnSource = match[0].replace(/\nfunction encodeFilter$/, '');
    const ctx = vm.createContext({ Buffer });
    vm.runInContext(`${fnSource}\nthis.berDecLen = berDecLen; this.berDecEl = berDecEl;`, ctx);

    assert.equal(ctx.berDecLen(Buffer.from([0x84, 0x00, 0x01]), 0), null);
    assert.equal(ctx.berDecLen(Buffer.from([0x85, 0x01, 0x02, 0x03, 0x04, 0x05]), 0), null);
    assert.equal(ctx.berDecEl(Buffer.from([0x30, 0x10, 0x01, 0x02]), 0), null);

    const tmpDir = await fs.mkdtemp(path.join(os.tmpdir(), 'vigil-sync-syntax-'));
    try {
      const scriptPath = path.join(tmpDir, 'sync.mjs');
      await fs.writeFile(scriptPath, script, 'utf8');
      await execFileAsync(process.execPath, ['--check', scriptPath]);
    } finally {
      await fs.rm(tmpDir, { recursive: true, force: true });
    }
  });

  it('vigil CLI guards missing/flag-prefixed values, supports --ingress-host and vigil-local naming, and runs directly', async () => {
    assert.throws(() => readArgOption(['--namespace'], {}, 'namespace', 'n'), /Missing value/);
    assert.throws(() => readArgOption(['--namespace', '--remint'], {}, 'namespace', 'n'), /Missing value/);
    assert.equal(readArgOption(['--namespace=custom'], {}, 'namespace', 'n'), 'custom');
    assert.equal(readArgOption([], { namespace: true }, 'namespace', 'n', 'fallback'), 'fallback');

    assert.equal(resolveDefaultReleaseName('vigil-local', null), 'vigil-local');
    assert.equal(resolveDefaultReleaseName('soc-dev', null, true), 'soc-dev-vigil-local');
    assert.equal(resolveDefaultIngressHost('vigil-local', 'axonwall.local'), 'vigil-local.axonwall.local');
    assert.equal(
      resolveDefaultIngressHost('vigil-soc', 'axonwall.local', 'soc.example.com'),
      'soc.example.com'
    );

    const exitCode = await runVigilCli(['bootstrap', '--namespace', '--remint']);
    assert.equal(exitCode, 1);

    const cliPath = path.resolve(import.meta.dirname, '../src/cli/vigil.js');
    const { stdout } = await execFileAsync(cliPath, ['--help']);
    assert.match(stdout, /--ingress-host/);
    assert.match(stdout, /--local/);
  });

  it('vigil-local and vigil-soc values templates parameterize {{INGRESS_HOST}}', async () => {
    const localYaml = await fs.readFile(
      path.resolve(import.meta.dirname, '../src/modules/vigil-local/values/vigil.yaml'),
      'utf8'
    );
    const socYaml = await fs.readFile(
      path.resolve(import.meta.dirname, '../src/modules/vigil-soc/values/vigil.yaml'),
      'utf8'
    );
    assert.match(localYaml, /\{\{INGRESS_HOST\}\}/);
    assert.doesNotMatch(localYaml, /vigil\.\{\{DOMAIN\}\}/);
    assert.match(socYaml, /\{\{INGRESS_HOST\}\}/);
    assert.doesNotMatch(socYaml, /vigil\.\{\{DOMAIN\}\}/);
  });
});
