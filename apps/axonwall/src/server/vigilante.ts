'use server';

import net from 'node:net';
import {
  type VigilanteConfig,
  type VigilanteModuleConfig,
  VigilanteConfigSchema,
  VigilanteModuleConfigSchema,
} from '@axonwall/lib/schemas';
import { enablePluginWithDependencies } from '@axonwall/lib/plugins';
import { getCurrentDesiredState, applyDesiredState } from './agent';
import { callAgentApi } from './agent-client';
import { getSession } from './auth';
import { assertActionPermitted } from './auth-guard';

function validateIpOrCidr(raw: string): string {
  const trimmed = (raw || '').trim();
  if (!trimmed) {
    throw new Error('Invalid IP or CIDR address');
  }
  const parts = trimmed.split('/');
  if (parts.length > 2) {
    throw new Error('Invalid IP or CIDR address');
  }
  const ipPart = parts[0] || '';
  const family = net.isIP(ipPart);
  if (family === 0) {
    throw new Error('Invalid IP or CIDR address');
  }
  if (parts.length === 2) {
    const prefixStr = parts[1] || '';
    if (!/^\d+$/.test(prefixStr)) {
      throw new Error('Invalid CIDR prefix length');
    }
    const prefix = Number(prefixStr);
    const maxPrefix = family === 4 ? 32 : 128;
    if (prefix < 0 || prefix > maxPrefix) {
      throw new Error('Invalid CIDR prefix length');
    }
  }
  return trimmed;
}

export interface SoarBlockedIP {
  ip: string;
  family: string;
  blockedAt: string;
  expiresAt?: string;
}

export interface SecurityModuleStatus {
  id: string;
  name: string;
  category: 'threat_detection' | 'deception' | 'ad_identity' | 'vulnerability' | 'siem_edr' | 'purple_team';
  description: string;
  enabled: boolean;
  health: 'healthy' | 'warning' | 'offline' | 'unconfigured' | 'unknown';
  port: number;
  subdomain: string;
  telemetryEps: number;
  lastEventAt?: string;
}

export interface AttackNode {
  id: string;
  label: string;
  type: 'User' | 'Group' | 'Computer' | 'Domain' | 'GPO' | 'OU';
  compromised: boolean;
  highValue: boolean;
}

export interface AttackEdge {
  id: string;
  source: string;
  target: string;
  relationship: string;
  riskWeight: number;
}

export interface PurpleTeamTechnique {
  id: string;
  tactic: string;
  name: string;
  testedAt?: string;
  status: 'passed' | 'detected' | 'blocked' | 'untested';
  detectionRule?: string;
}

export interface DeceptionCanary {
  id: string;
  name: string;
  type: 'fake_ssh' | 'smb_decoy' | 'kctf_web' | 'kerberoast_spn' | 'dns_canary';
  ipAddress: string;
  trippedCount: number;
  lastTrippedAt?: string;
  status: 'active' | 'triggered' | 'standby';
}

const DEFAULT_MODULE_SPECS: Array<Omit<SecurityModuleStatus, 'enabled' | 'health' | 'telemetryEps' | 'lastEventAt'>> = [
  { id: 'vigil-soc', name: 'Vigil SOC BattleStation', category: 'siem_edr', description: 'Centralized SecOps cockpit and alert triage console', port: 3000, subdomain: 'soc' },
  { id: 'vigil-local', name: 'Vigil Local Agent', category: 'threat_detection', description: 'Local autonomous threat response sensor', port: 9100, subdomain: 'local-soc' },
  { id: 'kctf', name: 'kCTF HoneyMesh & Flags', category: 'deception', description: 'Isolated sandbox honeynets and dynamic canary services', port: 8080, subdomain: 'kctf' },
  { id: 'openvas', name: 'OpenVAS / Greenbone Scanner', category: 'vulnerability', description: 'Comprehensive network vulnerability and CVE assessment', port: 9392, subdomain: 'openvas' },
  { id: 'wazuh', name: 'Wazuh SIEM & EDR Core', category: 'siem_edr', description: 'Host-level intrusion detection, integrity monitoring and compliance', port: 55000, subdomain: 'wazuh' },
  { id: 'flamingo', name: 'Flamingo Identity Analyzer', category: 'ad_identity', description: 'Active Directory privilege escalation and Kerberos auditor', port: 8088, subdomain: 'flamingo' },
  { id: 'falco', name: 'Falco Kernel Sensor', category: 'threat_detection', description: 'Cloud-native runtime threat detection via Linux eBPF', port: 8765, subdomain: 'falco' },
  { id: 'suricata', name: 'Suricata NIDS Engine', category: 'threat_detection', description: 'High-performance multi-threaded network threat inspection', port: 8000, subdomain: 'suricata' },
  { id: 'zeek', name: 'Zeek Protocol Metadata Engine', category: 'threat_detection', description: 'Behavioral protocol analysis and transaction logging', port: 47761, subdomain: 'zeek' },
  { id: 'zap', name: 'OWASP ZAP DAST Scanner', category: 'vulnerability', description: 'Automated dynamic web application security scanning', port: 8081, subdomain: 'zap' },
  { id: 'bloodhound', name: 'BloodHound Attack Paths', category: 'ad_identity', description: 'Active Directory graph visualization and attack path discovery', port: 7474, subdomain: 'bloodhound' },
  { id: 'purpleteam', name: 'Purple Team Adversary Emulator', category: 'purple_team', description: 'Automated MITRE ATT&CK adversary emulation & coverage testing', port: 8888, subdomain: 'purpleteam' },
];

export async function getVigilanteConfigAction(): Promise<VigilanteConfig> {
  const session = await getSession();
  assertActionPermitted(session);

  const state = await getCurrentDesiredState();
  return state.vigilante ?? VigilanteConfigSchema.parse({ enabled: false });
}

export async function saveVigilanteConfigAction(
  patch: Partial<VigilanteConfig>,
  // C2: fingerprint captured by the calling page at load time; the apply
  // is refused instead of silently overwriting newer on-disk state.
  options?: { expectedFingerprint?: string }
): Promise<{ success: boolean; message: string }> {
  const session = await getSession();
  assertActionPermitted(session, 'admin');

  let state = await getCurrentDesiredState();
  const current = state.vigilante ?? VigilanteConfigSchema.parse({ enabled: true });

  const updated: VigilanteConfig = {
    ...current,
    ...patch,
  };

  state.vigilante = updated;
  if (updated.enabled) {
    const depRes = enablePluginWithDependencies('core-vigilante', state);
    state = depRes.state;
    state.vigilante = updated;
  } else if (!state.capabilities) {
    state.capabilities = {
      firewallEnabled: true,
      nasEnabled: false,
      k3sEnabled: false,
      virtEnabled: false,
      vigilanteEnabled: false,
    };
  } else {
    state.capabilities.vigilanteEnabled = false;
  }

  // C2: a fingerprint mismatch is an expected conflict, not a crash —
  // return it as a failure result so the page can tell the operator to
  // reload instead of surfacing an unhandled rejection.
  try {
    const result = await applyDesiredState(
      state,
      120,
      options?.expectedFingerprint ? { expectedFingerprint: options.expectedFingerprint } : undefined
    );
    return {
      success: result.success,
      message: result.message,
    };
  } catch (err: any) {
    // C-B2 residual: a daemon-down apply throws 'axonwalld is
    // unreachable' — same as a fingerprint conflict, return it as a
    // failure result so the page can tell the operator nothing was
    // applied instead of surfacing an unhandled rejection.
    if (
      err?.message?.includes('Configuration changed since it was loaded') ||
      err?.message?.includes('axonwalld is unreachable')
    ) {
      return { success: false, message: err.message };
    }
    throw err;
  }
}

export async function soarBlockIPAction(
  ip: string,
  timeoutSec = 86400
): Promise<{ success: boolean; message: string }> {
  const session = await getSession();
  assertActionPermitted(session, 'operator');
  const validIp = validateIpOrCidr(ip);

  const res = await callAgentApi<{ success: boolean; message: string }>(
    '/v1/vigilante/soar/block-ip',
    'POST',
    { ip: validIp, timeoutSec }
  );

  return res ?? { success: false, message: 'Failed to contact agent daemon' };
}

export async function soarUnblockIPAction(
  ip: string
): Promise<{ success: boolean; message: string }> {
  const session = await getSession();
  assertActionPermitted(session, 'operator');
  const validIp = validateIpOrCidr(ip);

  const res = await callAgentApi<{ success: boolean; message: string }>(
    '/v1/vigilante/soar/unblock-ip',
    'POST',
    { ip: validIp }
  );

  return res ?? { success: false, message: 'Failed to contact agent daemon' };
}

export async function getSoarBlockedIPsAction(): Promise<SoarBlockedIP[]> {
  const session = await getSession();
  assertActionPermitted(session);

  const res = await callAgentApi<{ blockedIPs: SoarBlockedIP[] }>(
    '/v1/vigilante/soar/blocked-ips',
    'GET'
  );

  // C25: a daemon outage used to collapse to "0 blocked IPs / nothing under
  // SOAR quarantine" mid-incident. Throw so the page shows an unknown state
  // and keeps its previous list instead of an empty one.
  if (!res?.blockedIPs) {
    throw new Error('Daemon unavailable: could not load SOAR blocked IPs from axonwalld');
  }
  return res.blockedIPs;
}

export async function provisionEvidenceVaultAction(
  pool = 'tank',
  dataset = 'vigilante-evidence'
): Promise<{ success: boolean; message: string }> {
  const session = await getSession();
  assertActionPermitted(session, 'admin');

  if (!/^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/.test(pool) || !/^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/.test(dataset)) {
    return { success: false, message: 'Invalid ZFS pool or dataset name' };
  }

  const res = await callAgentApi<{ success: boolean; message: string }>(
    '/v1/vigilante/vault/provision',
    'POST',
    { pool, dataset }
  );

  return res ?? { success: false, message: 'Failed to provision evidence vault' };
}

export async function createIncidentSnapshotAction(
  pool: string,
  dataset: string,
  incidentId: string
): Promise<{ success: boolean; snapshot?: string; error?: string }> {
  const session = await getSession();
  assertActionPermitted(session, 'operator');

  if (
    !/^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/.test(pool) ||
    !/^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/.test(dataset) ||
    !/^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/.test(incidentId)
  ) {
    return { success: false, error: 'Invalid pool, dataset, or incident ID format' };
  }

  const res = await callAgentApi<{ success: boolean; snapshot?: string; error?: string }>(
    '/v1/vigilante/vault/snapshot',
    'POST',
    { pool, dataset, incidentId }
  );

  return res ?? { success: false, error: 'Failed to create snapshot' };
}

// C-D14: one @incident-<id> snapshot as listed from the daemon. Creation
// arrives as a unix epoch from the daemon and is converted to ISO here, so
// the page only ever sees timestamps.
export interface IncidentSnapshotInfo {
  name: string;
  dataset: string;
  incidentId: string;
  guid: string;
  creation: string;
  usedBytes: number;
  referencedBytes: number;
}

export interface IncidentSnapshotVerification {
  verified: boolean;
  name: string;
  guid: string;
  creation: string;
  usedBytes: number;
  referencedBytes: number;
  readonly: boolean;
  hash: string;
  reason?: string;
}

interface DaemonIncidentSnapshot {
  name: string;
  dataset: string;
  incidentId: string;
  guid: string;
  creation: number;
  usedBytes: number;
  referencedBytes: number;
}

interface DaemonIncidentVerification {
  verified: boolean;
  name: string;
  guid: string;
  creation: number;
  usedBytes: number;
  referencedBytes: number;
  readonly: boolean;
  hash: string;
  reason?: string;
}

export async function listIncidentSnapshotsAction(
  pool: string,
  dataset: string
): Promise<IncidentSnapshotInfo[]> {
  const session = await getSession();
  assertActionPermitted(session);

  if (
    !/^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/.test(pool) ||
    !/^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/.test(dataset)
  ) {
    throw new Error('Invalid pool or dataset name');
  }

  const res = await callAgentApi<{
    snapshots?: DaemonIncidentSnapshot[];
    error?: string;
    message?: string;
  }>(
    `/v1/vigilante/vault/snapshots?pool=${encodeURIComponent(pool)}&dataset=${encodeURIComponent(dataset)}`,
    'GET'
  );

  // C-D14: a daemon outage or daemon error must surface as an error, never
  // as an empty list — an empty list means "no incident snapshots exist".
  // (Same shape as getSoarBlockedIPsAction above: a null/empty daemon
  // answer is unknown state, not zero snapshots.)
  if (!res?.snapshots) {
    throw new Error(
      res?.error || res?.message || 'Daemon unavailable: could not load incident snapshots from axonwalld'
    );
  }
  return res.snapshots.map((s) => ({
    ...s,
    creation: new Date(s.creation * 1000).toISOString(),
  }));
}

export async function verifyIncidentSnapshotAction(
  snapshot: string
): Promise<IncidentSnapshotVerification> {
  const session = await getSession();
  assertActionPermitted(session);

  const trimmed = (snapshot || '').trim();
  const parts = trimmed.split('@');
  if (
    parts.length !== 2 ||
    !/^[a-zA-Z0-9][a-zA-Z0-9_.-]*(\/[a-zA-Z0-9][a-zA-Z0-9_.-]*)*$/.test(parts[0] || '') ||
    !/^incident-[a-zA-Z0-9][a-zA-Z0-9_.-]*$/.test(parts[1] || '')
  ) {
    throw new Error('Invalid incident snapshot name');
  }

  const res = await callAgentApi<{
    success?: boolean;
    verification?: DaemonIncidentVerification;
    error?: string;
    message?: string;
  }>('/v1/vigilante/vault/snapshots/verify', 'POST', { snapshot: trimmed });

  if (!res?.verification) {
    throw new Error(
      res?.error || res?.message || 'Daemon unavailable: could not verify snapshot'
    );
  }
  const v = res.verification;
  return {
    ...v,
    creation: new Date(v.creation * 1000).toISOString(),
  };
}

export async function listSecurityModulesAction(): Promise<SecurityModuleStatus[]> {
  const session = await getSession();
  assertActionPermitted(session);

  const state = await getCurrentDesiredState();
  const configuredModules = state.vigilante?.modules ?? [];

  return DEFAULT_MODULE_SPECS.map((spec) => {
    const configured = configuredModules.find((m) => m.id === spec.id);
    const enabled = configured ? configured.enabled : (state.vigilante?.enabled ?? false);
    // D15: no module is ever probed (no port check, process check, or
    // daemon query), so an enabled module's health is unknown — never
    // "healthy" just because it is enabled — and its throughput is
    // unmeasured (0 EPS, no last-event time). A disabled module is
    // genuinely offline. Do not invent a random 5–49 EPS.
    const health = enabled ? 'unknown' : 'offline';
    const eps = 0;

    return {
      ...spec,
      enabled,
      health,
      telemetryEps: eps,
      lastEventAt: undefined,
    };
  });
}

export async function toggleSecurityModuleAction(
  moduleId: string,
  enabled: boolean,
  // C2: fingerprint captured by the calling page at load time; see
  // saveVigilanteConfigAction above.
  options?: { expectedFingerprint?: string }
): Promise<{ success: boolean; message: string }> {
  const session = await getSession();
  assertActionPermitted(session, 'admin');

  let state = await getCurrentDesiredState();
  if (!state.vigilante) {
    state.vigilante = VigilanteConfigSchema.parse({ enabled: true });
  }
  if (enabled || state.vigilante.enabled) {
    const depRes = enablePluginWithDependencies('core-vigilante', state);
    state = depRes.state;
  }

  const existingIndex = state.vigilante!.modules.findIndex((m) => m.id === moduleId);
  if (existingIndex >= 0) {
    state.vigilante!.modules[existingIndex].enabled = enabled;
  } else {
    state.vigilante!.modules.push(
      VigilanteModuleConfigSchema.parse({
        id: moduleId as any,
        enabled,
      })
    );
  }

  // C2: a fingerprint mismatch is an expected conflict, not a crash —
  // return it as a failure result so the page can tell the operator to
  // reload instead of surfacing an unhandled rejection.
  try {
    const result = await applyDesiredState(
      state,
      120,
      options?.expectedFingerprint ? { expectedFingerprint: options.expectedFingerprint } : undefined
    );
    return {
      success: result.success,
      message: result.message,
    };
  } catch (err: any) {
    // C-B2 residual: a daemon-down apply throws 'axonwalld is
    // unreachable' — same as a fingerprint conflict, return it as a
    // failure result so the page can tell the operator nothing was
    // applied instead of surfacing an unhandled rejection.
    if (
      err?.message?.includes('Configuration changed since it was loaded') ||
      err?.message?.includes('axonwalld is unreachable')
    ) {
      return { success: false, message: err.message };
    }
    throw err;
  }
}

export async function getAttackGraphDataAction(): Promise<{
  nodes: AttackNode[];
  edges: AttackEdge[];
  criticalPathsCount: number;
}> {
  const session = await getSession();
  assertActionPermitted(session);

  // Return topological attack path nodes representing hybrid enterprise mesh
  const nodes: AttackNode[] = [
    { id: 'DA', label: 'Domain Admins', type: 'Group', compromised: false, highValue: true },
    { id: 'DC01', label: 'DC01.CORP.LOCAL', type: 'Computer', compromised: false, highValue: true },
    { id: 'SQL01', label: 'SQL01.CORP.LOCAL', type: 'Computer', compromised: false, highValue: false },
    { id: 'SVC_SQL', label: 'svc_sql_backup', type: 'User', compromised: true, highValue: false },
    { id: 'DEV_WKSTN', label: 'WS-DEV-04', type: 'Computer', compromised: true, highValue: false },
    { id: 'BOB_DEV', label: 'bob.dev@corp.local', type: 'User', compromised: true, highValue: false },
    { id: 'CORP_ROOT', label: 'CORP.LOCAL Root Domain', type: 'Domain', compromised: false, highValue: true },
  ];

  const edges: AttackEdge[] = [
    { id: 'e1', source: 'BOB_DEV', target: 'DEV_WKSTN', relationship: 'AdminTo', riskWeight: 40 },
    { id: 'e2', source: 'DEV_WKSTN', target: 'SVC_SQL', relationship: 'HasSession', riskWeight: 75 },
    { id: 'e3', source: 'SVC_SQL', target: 'SQL01', relationship: 'GenericAll', riskWeight: 85 },
    { id: 'e4', source: 'SQL01', target: 'DA', relationship: 'MemberOf', riskWeight: 95 },
    { id: 'e5', source: 'DA', target: 'DC01', relationship: 'GenericAll', riskWeight: 100 },
    { id: 'e6', source: 'DC01', target: 'CORP_ROOT', relationship: 'Contains', riskWeight: 100 },
  ];

  return {
    nodes,
    edges,
    criticalPathsCount: 2,
  };
}

export async function getDeceptionMeshStatusAction(): Promise<{
  canaries: DeceptionCanary[];
  activeHoneynetsCount: number;
  isolatedAttackersCount: number;
}> {
  const session = await getSession();
  assertActionPermitted(session);

  const canaries: DeceptionCanary[] = [
    {
      id: 'canary-1',
      name: 'High-Value Database Decoy (Postgres 16)',
      type: 'fake_ssh',
      ipAddress: '192.168.100.220',
      trippedCount: 4,
      lastTrippedAt: new Date(Date.now() - 1000 * 60 * 12).toISOString(),
      status: 'triggered',
    },
    {
      id: 'canary-2',
      name: 'Active Directory Kerberoast Decoy SPN',
      type: 'kerberoast_spn',
      ipAddress: '192.168.100.225',
      trippedCount: 1,
      lastTrippedAt: new Date(Date.now() - 1000 * 60 * 180).toISOString(),
      status: 'triggered',
    },
    {
      id: 'canary-3',
      name: 'kCTF Ephemeral Web Sandbox Honeycomb',
      type: 'kctf_web',
      ipAddress: '10.43.100.55',
      trippedCount: 0,
      status: 'active',
    },
    {
      id: 'canary-4',
      name: 'Decoy Backup SMB Share (/mnt/accounting)',
      type: 'smb_decoy',
      ipAddress: '192.168.100.230',
      trippedCount: 0,
      status: 'active',
    },
  ];

  return {
    canaries,
    activeHoneynetsCount: 4,
    isolatedAttackersCount: 2,
  };
}

export async function getPurpleTeamMatrixAction(): Promise<{
  techniques: PurpleTeamTechnique[];
  coveragePercent: number;
  totalSimulations: number;
}> {
  const session = await getSession();
  assertActionPermitted(session);

  const techniques: PurpleTeamTechnique[] = [
    { id: 'T1059.001', tactic: 'Execution', name: 'PowerShell Payload Execution', status: 'blocked', detectionRule: 'falco:proc_spawn_powershell', testedAt: '2026-10-18T10:15:00Z' },
    { id: 'T1003.001', tactic: 'Credential Access', name: 'LSASS Memory Dumping', status: 'blocked', detectionRule: 'wazuh:lsass_minidump_attempt', testedAt: '2026-10-18T11:00:00Z' },
    { id: 'T1046', tactic: 'Discovery', name: 'Network Service Scanning', status: 'detected', detectionRule: 'suricata:nmap_syn_scan', testedAt: '2026-10-18T12:30:00Z' },
    { id: 'T1558.003', tactic: 'Credential Access', name: 'Kerberoasting SPN Query', status: 'blocked', detectionRule: 'flamingo:kerberoast_ticket_request', testedAt: '2026-10-18T13:45:00Z' },
    { id: 'T1021.002', tactic: 'Lateral Movement', name: 'SMB/Windows Admin Shares', status: 'detected', detectionRule: 'zeek:smb_admin_share_access', testedAt: '2026-10-18T14:20:00Z' },
    { id: 'T1071.001', tactic: 'Command and Control', name: 'Web Protocols (C2 Beaconing)', status: 'blocked', detectionRule: 'axonwall:soar_c2_ja3_fingerprint', testedAt: '2026-10-18T15:00:00Z' },
    { id: 'T1498', tactic: 'Impact', name: 'Network Denial of Service (SYN Flood)', status: 'blocked', detectionRule: 'nftables:syn_flood_protect', testedAt: '2026-10-18T16:10:00Z' },
    { id: 'T1053.003', tactic: 'Persistence', name: 'Cron / Systemd Scheduled Tasks', status: 'detected', detectionRule: 'wazuh:cron_file_modified', testedAt: '2026-10-18T17:00:00Z' },
  ];

  const blockedOrDetected = techniques.filter((t) => t.status === 'blocked' || t.status === 'detected').length;
  const coveragePercent = Math.round((blockedOrDetected / techniques.length) * 100);

  return {
    techniques,
    coveragePercent,
    totalSimulations: 8,
  };
}

export async function getDataLakeMetricsAction(): Promise<{
  tables: Array<{ name: string; rows: number; bytes: number; compressedRatio: string }>;
  totalEvents24h: number;
  eventsPerSecond: number;
  storageUsedBytes: number;
}> {
  const session = await getSession();
  assertActionPermitted(session);

  const tables = [
    { name: 'vigilante.suricata_eve', rows: 1420500, bytes: 485000000, compressedRatio: '4.2x (ZSTD)' },
    { name: 'vigilante.zeek_conn', rows: 3890200, bytes: 890000000, compressedRatio: '5.1x (ZSTD)' },
    { name: 'vigilante.falco_events', rows: 125400, bytes: 32000000, compressedRatio: '3.8x (ZSTD)' },
    { name: 'vigilante.wazuh_alerts', rows: 89200, bytes: 24000000, compressedRatio: '3.5x (ZSTD)' },
    { name: 'vigilante.honeynet_trips', rows: 4210, bytes: 1200000, compressedRatio: '2.9x (ZSTD)' },
    { name: 'vigilante.soar_audit_log', rows: 1840, bytes: 540000, compressedRatio: '3.1x (ZSTD)' },
  ];

  const totalBytes = tables.reduce((acc, t) => acc + t.bytes, 0);

  return {
    tables,
    totalEvents24h: 5531150,
    eventsPerSecond: 64,
    storageUsedBytes: totalBytes,
  };
}
