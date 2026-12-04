#!/usr/bin/env node
import fsSync from 'node:fs';
import { pathToFileURL } from 'node:url';
import { loadConfig } from '../engine/config.js';
import { resolveVigilanteLdapConfig } from '../engine/authz-ldap.js';
import {
  bootstrapVigilSsoAndScim,
  getVigilLdapSyncStatus,
  syncLdapGroupToVigilSoc
} from '../engine/vigil-sync.js';

export function readArgOption(args, flags, longName, shortName = null, fallback = undefined) {
  const camelName = longName.replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
  const flagVal = flags ? flags[camelName] : undefined;
  if (flagVal !== undefined && typeof flagVal !== 'boolean' && flagVal !== '') {
    return String(flagVal);
  }
  for (let i = 0; i < args.length; i++) {
    const token = args[i];
    if (token === `--${longName}` || (shortName && token === `-${shortName}`)) {
      const next = args[i + 1];
      if (!next || next.startsWith('-')) {
        throw new Error(`Missing value for option ${token}`);
      }
      return next;
    }
    if (token.startsWith(`--${longName}=`)) {
      const val = token.slice(`--${longName}=`.length);
      if (!val) {
        throw new Error(`Missing value for option --${longName}=`);
      }
      return val;
    }
  }
  return fallback;
}

function readBoolOption(args, flags, longName) {
  const camelName = longName.replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
  if (flags && Boolean(flags[camelName])) return true;
  return args.includes(`--${longName}`);
}

export function resolveDefaultReleaseName(namespace, explicitRelease, isLocal = false) {
  if (explicitRelease) return explicitRelease;
  if (isLocal || namespace === 'vigil-local') {
    return namespace === 'default' || namespace === 'vigil-local'
      ? 'vigil-local'
      : `${namespace}-vigil-local`;
  }
  if (namespace === 'default' || namespace === 'vigil-soc') return 'vigil';
  return `${namespace}-vigil`;
}

export function resolveDefaultIngressHost(
  namespace,
  domain,
  explicitIngressHost = null,
  isLocal = false,
  releaseName = null
) {
  if (explicitIngressHost) return explicitIngressHost;
  if (
    isLocal ||
    namespace === 'vigil-local' ||
    releaseName === 'vigil-local' ||
    String(releaseName || '').endsWith('-vigil-local')
  ) {
    return namespace === 'default' || namespace === 'vigil-local'
      ? `vigil-local.${domain}`
      : `${namespace}-vigil-local.${domain}`;
  }
  if (namespace === 'default' || namespace === 'vigil-soc') return `vigil.${domain}`;
  return `${namespace}-vigil.${domain}`;
}

export function printVigilCliHelp() {
  console.log(`Usage: vigilante vigil <subcommand> [options]

Subcommands:
  sync        Sync OpenLDAP 'vigil' group users and roles into Vigil SOC via SCIM 2.0
  status      Show Vigil SOC <-> OpenLDAP sync configuration and cluster readiness
  bootstrap   Re-run Vigil OIDC SSO + SCIM service-account bootstrap inside the cluster

Options:
  --namespace, -n <ns>      Target Vigil namespace (default: vigil-soc)
  --release <name>          Helm release name (default: derived from namespace)
  --local                   Use vigil-local release/ingress naming conventions
  --domain, -d <domain>     Appliance/cluster top-level domain
  --ingress-host <host>     Explicit Vigil ingress hostname (bootstrap only)
  --cluster-name <name>     Cluster name override
  --provider <k3d|k3s>      Cluster provider override
  --dry-run                 Show planned SCIM changes without applying (sync only)
  --remint                  Rotate Vigil SCIM directory-sync bearer token (bootstrap only)
  --json                    Emit machine-readable JSON output
`);
}

/**
 * CLI handler for `vigilante vigil <sync|status|bootstrap>`.
 */
export async function runVigilCli(args = [], flags = {}) {
  const sub = args[0] && !args[0].startsWith('-') ? args[0] : 'status';
  if (sub === 'help' || args.includes('--help') || args.includes('-h') || flags?.help || flags?.h) {
    printVigilCliHelp();
    return 0;
  }

  const jsonOutput = readBoolOption(args, flags, 'json');

  try {
    const cfg = loadConfig();
    const isLocal = readBoolOption(args, flags, 'local');
    const namespace = readArgOption(args, flags, 'namespace', 'n', 'vigil-soc') || 'vigil-soc';
    const releaseName = resolveDefaultReleaseName(
      namespace,
      readArgOption(args, flags, 'release', null, null),
      isLocal
    );
    const domain = readArgOption(
      args,
      flags,
      'domain',
      'd',
      cfg.defaults?.domain || 'vigilante.local'
    );
    const explicitIngressHost = readArgOption(args, flags, 'ingress-host', null, null);
    const clusterName = readArgOption(
      args,
      flags,
      'cluster-name',
      null,
      flags?.instance || flags?.clusterName || cfg.defaults?.clusterName || 'vigilante-dev'
    );
    const provider =
      readBoolOption(args, flags, 'k3s')
        ? 'k3s'
        : readArgOption(args, flags, 'provider', null, cfg.defaults?.clusterProvider || null);

    if (sub === 'status') {
      const status = await getVigilLdapSyncStatus({
        namespace,
        releaseName,
        clusterName,
        provider
      });
      if (jsonOutput) {
        console.log(JSON.stringify(status, null, 2));
      } else {
        console.log(`Vigil LDAP Integration Status (${status.namespace}/${status.releaseName}):`);
        console.log(`  OpenLDAP Enabled:  ${status.ldapEnabled ? 'yes' : 'no'}`);
        console.log(`  Vigil Group:       ${status.vigilGroup} (${status.vigilGroupFound ? `${status.vigilMemberCount} members` : 'not found'})`);
        console.log(`  Members:           ${status.vigilMembers.length ? status.vigilMembers.join(', ') : '(none)'}`);
        console.log(`  SCIM Configured:   ${status.configured ? 'yes' : 'no'}`);
        console.log(`  Dex OIDC Ready:    ${status.dexReady ? 'yes' : 'no'}`);
        console.log(`  Sync CronJob:      ${status.cronJobPresent ? 'installed' : 'not installed'}`);
        console.log(`  Last Sync At:      ${status.lastSyncAt || 'never'}`);
      }
      return 0;
    }

    if (sub === 'sync') {
      const dryRun = readBoolOption(args, flags, 'dry-run');
      const res = await syncLdapGroupToVigilSoc({
        namespace,
        releaseName,
        clusterName,
        provider,
        dryRun,
        onLog: jsonOutput ? null : msg => console.log(msg)
      });
      if (jsonOutput) {
        console.log(JSON.stringify(res, null, 2));
      } else {
        console.log(
          `Sync ${dryRun ? '(dry-run) ' : ''}complete: desired=${res.desiredUsers}, created=${res.created}, reactivated=${res.reactivated}, updated=${res.updated}, deactivated=${res.deactivated}, groupsSynced=${res.groupsSynced}`
        );
      }
      return 0;
    }

    if (sub === 'bootstrap') {
      const remint = readBoolOption(args, flags, 'remint');
      const ldapCfg = resolveVigilanteLdapConfig();
      const ingressHost = resolveDefaultIngressHost(
        namespace,
        domain,
        explicitIngressHost,
        isLocal,
        releaseName
      );
      const res = await bootstrapVigilSsoAndScim({
        namespace,
        releaseName,
        ingressHost,
        domain,
        clusterName,
        provider,
        vigilGroup: ldapCfg.vigilGroup,
        forceRemint: remint,
        onLog: jsonOutput ? null : msg => console.log(msg)
      });
      if (jsonOutput) {
        const { scimToken: _redacted, ...safeRes } = res;
        console.log(JSON.stringify({ ...safeRes, hasScimToken: Boolean(_redacted) }, null, 2));
      } else {
        console.log(`Vigil SSO/SCIM bootstrap complete for https://${ingressHost} (version=${res.version}).`);
      }
      return 0;
    }

    console.error(`Unknown vigil subcommand: '${sub}'.`);
    printVigilCliHelp();
    return 1;
  } catch (err) {
    if (jsonOutput) {
      console.error(JSON.stringify({ ok: false, error: err?.message || String(err) }));
    } else {
      console.error(`[vigil] Error: ${err?.message || String(err)}`);
    }
    return 1;
  }
}

let invokedRealPath = null;
try {
  invokedRealPath = process.argv[1] ? fsSync.realpathSync(process.argv[1]) : null;
} catch {
  invokedRealPath = null;
}

if (invokedRealPath && import.meta.url === pathToFileURL(invokedRealPath).href) {
  runVigilCli(process.argv.slice(2)).then(
    code => process.exit(code),
    err => {
      console.error(`[vigil] Fatal: ${err?.message || String(err)}`);
      process.exit(1);
    }
  );
}
