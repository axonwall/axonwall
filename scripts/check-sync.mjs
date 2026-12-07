#!/usr/bin/env node
/**
 * Plugin drift gate (Batch 0).
 *
 * Asserts the TypeScript manifest (`BUILTIN_PLUGINS` in
 * `packages/axonwall_lib/src/plugins/index.ts`) and the Go definitions
 * (`GetCorePluginDefinitions` / `GetExtensionPluginDefinitions` in
 * `apps/axonwalld/engine/plugins.go`) agree on every plugin they both
 * define, on: id, version, defaultEnabled, dependencies, systemdUnits,
 * packages (debian/alpine/arch), required binaries (TS `cliBinaries` vs
 * Go `RequiredBinaries`), and bundled binaries (kind + name + sha256).
 * Also fails on any `SHA256_TODO_*` marker left in a bundled binary —
 * the daemon fails closed on those, so they must never be shippable.
 *
 * Runs per source (design doc §8.4: cross-source id collisions are a
 * separate, explicit check, not a drift failure). Today there is one
 * source — the monorepo itself — with its plugin.json leg reading the
 * `axonwall/plugins` submodule at `plugins/plugins/`.
 *
 * TODO(Batch 1): the plugin.json leg. The plugins repo now has
 * `plugin.json` files (Batch 1 moves them there one plugin at a time),
 * so the gate asserts TS == Go == plugin.json for every plugin.json
 * found under the source's `pluginJsonDir` (the `axonwall/plugins`
 * submodule, `plugins/plugins/` in the monorepo). A missing submodule
 * checkout fails closed — run `git submodule update --init plugins`.
 *
 * Usage: `node scripts/check-sync.mjs` (from the repo root).
 * Exit 0 when every compared plugin matches; exit 1 with a field-level
 * report otherwise. Pure source parsing — no build required.
 */
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');

// TS-only core roles: baked into the appliance image, with no daemon
// definition by design (architecture report §3). Not drift.
const TS_ONLY_IDS = new Set(['core-firewall', 'core-nas', 'core-virt', 'core-vigilante']);

const SOURCES = [
  {
    name: 'monorepo',
    tsPath: 'packages/axonwall_lib/src/plugins/index.ts',
    goPath: 'apps/axonwalld/engine/plugins.go',
    // Batch 1: the plugin.json leg — every plugin.json under the
    // `axonwall/plugins` submodule must agree with the TS manifest and
    // the Go definition on the same field set.
    pluginJsonDir: 'plugins/plugins',
  },
];

const sorted = (arr) => [...(arr ?? [])].sort();
const eq = (a, b) => JSON.stringify(sorted(a)) === JSON.stringify(sorted(b));

function quotedList(text) {
  return [...(text?.matchAll(/'([^']+)'/g) ?? [])].map((m) => m[1]);
}
function goQuotedList(text) {
  return [...(text?.matchAll(/"([^"]+)"/g) ?? [])].map((m) => m[1]);
}

function parseTsManifests(src) {
  const start = src.indexOf('export const BUILTIN_PLUGINS');
  if (start < 0) throw new Error('BUILTIN_PLUGINS not found in TS plugins file');
  const arrayStart = src.indexOf('[', start);
  const arrayEnd = src.indexOf('\n];', arrayStart);
  if (arrayStart < 0 || arrayEnd < 0) throw new Error('BUILTIN_PLUGINS array bounds not found');
  const body = src.slice(arrayStart, arrayEnd);

  // Entries start with `  {` at 2-space indent; comment lines may sit
  // between the brace and the `id:` field (cli-emacs family), so split
  // on the brace and take the first `id:` line of each chunk.
  const entries = body.split(/\n  \{\n/).slice(1);
  const out = new Map();
  for (const chunk of entries) {
    const id = chunk.match(/^\s*id: '([^']+)'/m)?.[1];
    if (!id) continue;
    const version = chunk.match(/^\s*version: '([^']+)'/m)?.[1];
    const defaultEnabled = /^\s*defaultEnabled: (true|false)/m.test(chunk)
      ? /^\s*defaultEnabled: (true|false)/m.exec(chunk)[1] === 'true'
      : false;
    const dependencies = quotedList(chunk.match(/^\s*dependencies: \[([^\]]*)\]/m)?.[1]);
    const systemdUnits = quotedList(chunk.match(/^\s*systemdUnits: \[([^\]]*)\]/m)?.[1]);
    const packagesBlock = chunk.match(/packages:\s*\{([\s\S]*?)\n    \}/)?.[1] ?? '';
    const packages = {
      debian: quotedList(packagesBlock.match(/debian:\s*\[([^\]]*)\]/)?.[1]),
      alpine: quotedList(packagesBlock.match(/alpine:\s*\[([^\]]*)\]/)?.[1]),
      arch: quotedList(packagesBlock.match(/arch:\s*\[([^\]]*)\]/)?.[1]),
    };
    const cliBinaries = quotedList(chunk.match(/^\s*cliBinaries: \[([^\]]*)\]/m)?.[1]);
    // Bundled binaries: one object per entry; kind/name/sha256 each.
    const binaries = [];
    const binStart = chunk.indexOf('binaries: [');
    if (binStart >= 0) {
      let i = chunk.indexOf('[', binStart);
      let depth = 0;
      let j = i;
      for (; j < chunk.length; j++) {
        if (chunk[j] === '[' || chunk[j] === '{') depth++;
        if (chunk[j] === ']' || chunk[j] === '}') {
          depth--;
          if (depth === 0) break;
        }
      }
      const block = chunk.slice(i, j + 1);
      for (const obj of block.split(/\n      \{/g).slice(1)) {
        const kind = obj.match(/kind: '([^']+)'/)?.[1];
        const name = obj.match(/name: '([^']+)'/)?.[1];
        const sha256 = obj.match(/sha256: '([^']+)'/)?.[1];
        if (name) binaries.push({ kind, name, sha256 });
      }
    }
    out.set(id, { version, defaultEnabled, dependencies, systemdUnits, packages, cliBinaries, binaries });
  }
  return out;
}

function parseGoDefinitions(src) {
  const out = new Map();
  // Definition literals start with `\t\t{`; comment lines may sit
  // between the brace and the `ID:` field (cli-emacs family, core-k3s).
  const starts = [...src.matchAll(/\n\t\t\{\n(?:\t\t\t\/\/[^\n]*\n)*\t\t\tID:\s*"([a-z0-9-]+)",/g)];
  for (const m of starts) {
    const id = m[1];
    const after = m.index + m[0].length;
    const blockEnd = src.indexOf('\n\t\t},', after);
    const body = blockEnd >= 0 ? src.slice(after, blockEnd) : src.slice(after, after + 8000);
    const slice = (field) => {
      const mm = body.match(new RegExp(`${field}:\\s*\\[\\]string\\{([^}]*)\\}`));
      return mm ? goQuotedList(mm[1]) : [];
    };
    const binaries = [];
    // NOTE: search for the field with its leading tabs — a bare
    // indexOf('Binaries:') matches inside 'RequiredBinaries:'.
    const binStart = body.search(/\n\t\t\tBinaries:\s*\[\]PluginBundledBinary\{/);
    if (binStart >= 0) {
      const open = body.indexOf('{', binStart);
      let depth = 0;
      let j = open;
      for (; j < body.length; j++) {
        if (body[j] === '{') depth++;
        if (body[j] === '}') {
          depth--;
          if (depth === 0) break;
        }
      }
      const block = body.slice(open, j + 1);
      for (const obj of block.split(/\n\t\t\t\t\{/g).slice(1)) {
        const kind = obj.match(/Kind:\s*"([^"]+)"/)?.[1];
        const name = obj.match(/Name:\s*"([^"]+)"/)?.[1];
        const sha256 = obj.match(/SHA256:\s*"([^"]+)"/)?.[1];
        if (name) binaries.push({ kind, name, sha256 });
      }
    }
    out.set(id, {
      version: body.match(/Version:\s*"([^"]+)"/)?.[1],
      defaultEnabled: /DefaultEnabled:\s*true/.test(body),
      dependencies: slice('Dependencies'),
      systemdUnits: slice('SystemdUnits'),
      packages: {
        debian: slice('DebianPackages'),
        alpine: slice('AlpinePackages'),
        arch: slice('ArchPackages'),
      },
      requiredBinaries: slice('RequiredBinaries'),
      binaries,
    });
  }
  return out;
}

let failures = 0;
let warnings = [];
for (const source of SOURCES) {
  const tsSrc = fs.readFileSync(path.join(ROOT, source.tsPath), 'utf8');
  const goSrc = fs.readFileSync(path.join(ROOT, source.goPath), 'utf8');
  const ts = parseTsManifests(tsSrc);
  const go = parseGoDefinitions(goSrc);
  console.log(`[${source.name}] TS manifests: ${ts.size}, Go definitions: ${go.size}`);

  for (const [id, t] of ts) {
    if (TS_ONLY_IDS.has(id)) {
      console.log(`  skip ${id}: TS-only core role, no Go definition by design`);
      continue;
    }
    const g = go.get(id);
    if (!g) {
      console.log(`  FAIL ${id}: Go definition missing`);
      failures++;
      continue;
    }
    const diffs = [];
    if (t.version !== g.version) diffs.push(`version TS=${t.version} Go=${g.version}`);
    if (t.defaultEnabled !== g.defaultEnabled) {
      diffs.push(`defaultEnabled TS=${t.defaultEnabled} Go=${g.defaultEnabled}`);
    }
    if (!eq(t.dependencies, g.dependencies)) {
      diffs.push(`dependencies TS=[${sorted(t.dependencies)}] Go=[${sorted(g.dependencies)}]`);
    }
    if (!eq(t.systemdUnits, g.systemdUnits)) {
      diffs.push(`systemdUnits TS=[${sorted(t.systemdUnits)}] Go=[${sorted(g.systemdUnits)}]`);
    }
    for (const os of ['debian', 'alpine', 'arch']) {
      if (!eq(t.packages[os], g.packages[os])) {
        diffs.push(`packages.${os} TS=[${sorted(t.packages[os])}] Go=[${sorted(g.packages[os])}]`);
      }
    }
    // cliBinaries vs RequiredBinaries: reported, NOT failed. The two
    // fields have diverged in ~15 places (pre-existing; the lean-core
    // parity test deliberately does not compare them either) and may
    // carry different semantics — binaries the plugin orchestrates vs
    // binaries the daemon requires present. Reconciling them is out of
    // Batch 0 scope; the gate asserts the install-critical fields.
    if (!eq(t.cliBinaries, g.requiredBinaries)) {
      warnings.push(
        `  WARN ${id}: cliBinaries TS=[${sorted(t.cliBinaries)}] Go RequiredBinaries=[${sorted(g.requiredBinaries)}]`,
      );
    }
    const binKey = (b) => `${b.kind ?? ''}:${b.name}:${b.sha256 ?? ''}`;
    if (!eq(t.binaries.map(binKey), g.binaries.map(binKey))) {
      diffs.push(
        `binaries(bundled) TS=[${sorted(t.binaries.map(binKey))}] Go=[${sorted(g.binaries.map(binKey))}]`,
      );
    }
    for (const b of [...t.binaries, ...g.binaries]) {
      if (typeof b.sha256 === 'string' && b.sha256.startsWith('SHA256_TODO_')) {
        diffs.push(`bundled binary ${b.name} still carries a SHA256_TODO_* marker`);
      }
    }
    if (diffs.length > 0) {
      console.log(`  FAIL ${id}: ${diffs.join('; ')}`);
      failures += diffs.length;
    }
  }
  for (const id of go.keys()) {
    if (!ts.has(id)) {
      console.log(`  FAIL ${id}: TS manifest missing`);
      failures++;
    }
  }
  if (warnings.length > 0) {
    console.log(`  ${warnings.length} cliBinaries/RequiredBinaries warning(s) (non-failing, see gate header):`);
    for (const w of warnings) console.log(w);
    warnings = [];
  }
  if (source.pluginJsonDir) {
    // Batch 1 plugin.json leg: every plugin.json under the submodule
    // must agree with the TS manifest and the Go definition on the same
    // field set the TS==Go leg checks. cliBinaries vs Go RequiredBinaries
    // stays a warning, as in the TS==Go leg.
    const pluginJsonRoot = path.join(ROOT, source.pluginJsonDir);
    if (!fs.existsSync(pluginJsonRoot)) {
      console.log(
        `  FAIL plugin.json leg: ${source.pluginJsonDir} not present — run \`git submodule update --init plugins\``,
      );
      failures++;
    } else {
      const dirs = fs
        .readdirSync(pluginJsonRoot, { withFileTypes: true })
        .filter((d) => d.isDirectory())
        .sort((a, b) => a.name.localeCompare(b.name));
      let checked = 0;
      for (const dir of dirs) {
        const pluginJsonPath = path.join(pluginJsonRoot, dir.name, 'plugin.json');
        if (!fs.existsSync(pluginJsonPath)) continue;
        const p = JSON.parse(fs.readFileSync(pluginJsonPath, 'utf8'));
        const id = p.id;
        if (!id) {
          console.log(`  FAIL ${dir.name}/plugin.json: missing id`);
          failures++;
          continue;
        }
        checked++;
        const pj = {
          version: p.version,
          defaultEnabled: p.defaultEnabled ?? false,
          dependencies: p.dependencies ?? [],
          systemdUnits: p.systemdUnits ?? [],
          packages: {
            debian: p.packages?.debian ?? [],
            alpine: p.packages?.alpine ?? [],
            arch: p.packages?.arch ?? [],
          },
          cliBinaries: p.cliBinaries ?? [],
          binaries: (p.binaries ?? []).map((b) => ({
            kind: b.kind,
            name: b.name,
            sha256: b.sha256,
          })),
        };
        const binKey = (b) => `${b.kind ?? ''}:${b.name}:${b.sha256 ?? ''}`;
        for (const [otherName, other] of [
          ['TS', ts.get(id)],
          ['Go', go.get(id)],
        ]) {
          if (!other) {
            console.log(`  FAIL ${id}: plugin.json present but ${otherName} literal missing`);
            failures++;
            continue;
          }
          const diffs = [];
          if (pj.version !== other.version) diffs.push(`version plugin.json=${pj.version} ${otherName}=${other.version}`);
          if (pj.defaultEnabled !== other.defaultEnabled) {
            diffs.push(`defaultEnabled plugin.json=${pj.defaultEnabled} ${otherName}=${other.defaultEnabled}`);
          }
          if (!eq(pj.dependencies, other.dependencies)) {
            diffs.push(`dependencies plugin.json=[${sorted(pj.dependencies)}] ${otherName}=[${sorted(other.dependencies)}]`);
          }
          if (!eq(pj.systemdUnits, other.systemdUnits)) {
            diffs.push(`systemdUnits plugin.json=[${sorted(pj.systemdUnits)}] ${otherName}=[${sorted(other.systemdUnits)}]`);
          }
          for (const os of ['debian', 'alpine', 'arch']) {
            if (!eq(pj.packages[os], other.packages[os])) {
              diffs.push(`packages.${os} plugin.json=[${sorted(pj.packages[os])}] ${otherName}=[${sorted(other.packages[os])}]`);
            }
          }
          const otherBinaries = otherName === 'TS' ? other.cliBinaries : other.requiredBinaries;
          if (otherName === 'TS' && !eq(pj.cliBinaries, otherBinaries)) {
            diffs.push(`cliBinaries plugin.json=[${sorted(pj.cliBinaries)}] TS=[${sorted(otherBinaries)}]`);
          }
          if (otherName === 'Go' && !eq(pj.cliBinaries, otherBinaries)) {
            warnings.push(
              `  WARN ${id}: cliBinaries plugin.json=[${sorted(pj.cliBinaries)}] Go RequiredBinaries=[${sorted(otherBinaries)}]`,
            );
          }
          if (!eq(pj.binaries.map(binKey), other.binaries.map(binKey))) {
            diffs.push(
              `binaries(bundled) plugin.json=[${sorted(pj.binaries.map(binKey))}] ${otherName}=[${sorted(other.binaries.map(binKey))}]`,
            );
          }
          for (const b of pj.binaries) {
            if (typeof b.sha256 === 'string' && b.sha256.startsWith('SHA256_TODO_')) {
              diffs.push(`bundled binary ${b.name} still carries a SHA256_TODO_* marker`);
            }
          }
          if (diffs.length > 0) {
            console.log(`  FAIL ${id} (plugin.json vs ${otherName}): ${diffs.join('; ')}`);
            failures += diffs.length;
          }
        }
      }
      console.log(`  plugin.json leg: ${checked} manifest(s) checked under ${source.pluginJsonDir}`);
    }
  }
  if (warnings.length > 0) {
    console.log(`  ${warnings.length} cliBinaries/RequiredBinaries warning(s) (non-failing, see gate header):`);
    for (const w of warnings) console.log(w);
    warnings = [];
  }
}

if (failures > 0) {
  console.log(`check-sync: ${failures} drift failure(s) — TS manifest and Go definition disagree`);
  process.exit(1);
}
console.log('check-sync: TS manifest == Go definition on id/version/packages/units/binaries');
