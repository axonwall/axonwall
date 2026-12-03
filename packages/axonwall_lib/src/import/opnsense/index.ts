import { XMLParser } from 'fast-xml-parser';
import type {
  DesiredState,
  Interface,
  InterfaceRole,
  Vlan,
  Alias,
  FirewallRule,
  NatRule,
  DhcpSubnet,
  DnsHostOverride,
  WireGuardConfig,
  WireGuardPeer,
  OpenVpnConfig,
  OpenVpnServer,
  DdnsConfig,
  DdnsEntry,
  AcmeConfig,
  AcmeAccount,
  AcmeCertificate,
  HaProxyPluginConfig,
  HaProxyFrontend,
  HaProxyBackend,
  HaProxyBackendServer,
  HaProxyHostRule,
  HaProxyPathRule,
} from '../../schemas/index.js';
import { isValidCIDR, isValidIPv4, isValidIPv6, isValidMAC } from '../../util/index.js';
import type { ImportReport, ImportReviewItem } from '../types.js';

export type { ImportReport } from '../types.js';

function isXmlFlagSet(val: unknown): boolean {
  return val === '' || val === '1' || val === 1 || val === true || val === 'true' || val === 'yes';
}

function isXmlEnableActive(val: unknown): boolean {
  return val === '' || val === '1' || val === 1 || val === true || val === 'true' || val === 'yes';
}

function asArray<T>(val: T | T[] | undefined | null): T[] {
  if (val === undefined || val === null) return [];
  return Array.isArray(val) ? val : [val];
}

function unwrapPath(rootNode: any, ...keys: string[]): any[] {
  let nodes = asArray(rootNode);
  for (const key of keys) {
    nodes = nodes.flatMap((n) => (n && typeof n === 'object' ? asArray((n as Record<string, any>)[key]) : []));
  }
  return nodes;
}

function sanitizeSafeIdentifier(raw: string): string {
  return raw.replace(/[^a-zA-Z0-9_-]/g, '_');
}

function ipv4ToSubnetCidr(ipStr: string, rawPrefix: unknown): string | null {
  const ip = ipStr.trim();
  if (!isValidIPv4(ip)) return null;
  const parsed = Number.parseInt(String(rawPrefix ?? '24').trim(), 10);
  const prefix = Number.isInteger(parsed) && parsed >= 1 && parsed <= 32 ? parsed : 24;
  const octets = ip.split('.').map((o) => Number.parseInt(o, 10));
  const ipNum = ((octets[0]! << 24) | (octets[1]! << 16) | (octets[2]! << 8) | octets[3]!) >>> 0;
  const mask = prefix === 0 ? 0 : (0xffffffff << (32 - prefix)) >>> 0;
  const netNum = (ipNum & mask) >>> 0;
  return `${(netNum >>> 24) & 255}.${(netNum >>> 16) & 255}.${(netNum >>> 8) & 255}.${netNum & 255}/${prefix}`;
}

function defaultPoolRangeForSubnet(subnetCidr: string, ifaceIp?: string): { from: string; to: string } {
  const [netIp, prefixStr] = subnetCidr.split('/');
  const prefix = Number.parseInt(prefixStr ?? '24', 10);
  if (netIp && isValidIPv4(netIp) && Number.isInteger(prefix) && prefix <= 24) {
    const octets = netIp.split('.').map((o) => Number.parseInt(o, 10));
    const base = `${octets[0]}.${octets[1]}.${octets[2]}`;
    const ifaceLast = ifaceIp && isValidIPv4(ifaceIp) ? Number.parseInt(ifaceIp.split('.')[3] ?? '1', 10) : 1;
    if (ifaceLast >= 100 && ifaceLast <= 200) {
      return { from: `${base}.10`, to: `${base}.99` };
    }
    return { from: `${base}.100`, to: `${base}.200` };
  }
  return { from: '192.168.1.100', to: '192.168.1.200' };
}

function normalizeXmlPort(raw: unknown, aliasMap: Map<string, string>): string {
  const s = String(raw ?? '').trim();
  if (!s) return '';
  const alias = aliasMap.get(s);
  if (alias) return `$${alias}`;
  const lower = s.toLowerCase();
  const named: Record<string, string> = {
    http: '80',
    https: '443',
    ssh: '22',
    telnet: '23',
    smtp: '25',
    domain: '53',
    dns: '53',
    bootps: '67',
    bootpc: '68',
    tftp: '69',
    ntp: '123',
    snmp: '161',
    ldap: '389',
    ldaps: '636',
    rdp: '3389',
    'ms-wbt-server': '3389',
  };
  if (named[lower]) return named[lower];
  return s.replace(/:/g, '-');
}

function parseXmlEndpoint(
  endpoint: any,
  aliasMap: Map<string, string>,
  defaultAddr: string,
  mapWanIp = false,
): { addr: string; port: string; negated: boolean } {
  let addr = defaultAddr;
  let port = '';
  let negated = false;

  if (typeof endpoint === 'string') {
    const rawAddr = endpoint.trim();
    if (rawAddr) {
      const aliasMatch = aliasMap.get(rawAddr);
      addr = aliasMatch ? `$${aliasMatch}` : rawAddr;
    }
    return { addr, port, negated };
  }

  if (endpoint && typeof endpoint === 'object') {
    if (endpoint.any !== undefined) {
      addr = defaultAddr;
    } else if (endpoint.network) {
      const rawNet = String(endpoint.network).trim();
      if (rawNet === '(self)') {
        addr = 'self';
      } else if (mapWanIp && (rawNet.toLowerCase() === 'wanip' || rawNet.toLowerCase() === 'wan_ip')) {
        addr = 'wan_ip';
      } else {
        addr = `$${rawNet.replace(/[^a-zA-Z0-9_]/g, '_')}`;
      }
    } else if (endpoint.address) {
      const rawAddr = String(endpoint.address).trim();
      const aliasMatch = aliasMap.get(rawAddr);
      addr = aliasMatch ? `$${aliasMatch}` : rawAddr;
    }
    if (endpoint.not !== undefined && addr !== 'any' && addr !== 'wan_ip') {
      negated = true;
    }
    if (endpoint.port) {
      port = normalizeXmlPort(endpoint.port, aliasMap);
    }
  }

  return { addr, port, negated };
}

export function importOpnsenseConfig(xmlContent: string): ImportReport {
  const warnings: string[] = [];
  const reviewItems: ImportReviewItem[] = [];
  const arrayTags = new Set([
    'alias',
    'rule',
    'staticmap',
    'hosts',
    'host',
    'vlan',
    'tag',
    'server',
    'client',
    'frontend',
    'backend',
    'acl',
    'action',
    'user',
    'group',
    'account',
    'certificate',
    'validation',
    'openvpn-server',
    'dnsserver',
    'dot',
  ]);
  const parser = new XMLParser({
    ignoreAttributes: false,
    attributeNamePrefix: '@_',
    parseTagValue: false,
    processEntities: false,
    isArray: (name) => arrayTags.has(name),
  });

  let parsed: any;
  try {
    parsed = parser.parse(xmlContent);
  } catch (err: any) {
    throw new Error(`Failed to parse OPNsense XML configuration: ${err.message}`);
  }

  const root = parsed.opnsense || parsed.pfsense;
  if (!root) {
    throw new Error('Unrecognized XML root. Expected <opnsense> or <pfsense> root element.');
  }

  const system = root.system || {};
  const hostname = system.hostname || 'axonwall';
  const domain = system.domain || 'local';
  const dnsServers: string[] = [];
  if (system.dnsserver) {
    for (const s of asArray(system.dnsserver)) {
      const clean = typeof s === 'string' ? s.trim() : '';
      if (clean && (isValidIPv4(clean) || isValidIPv6(clean))) dnsServers.push(clean);
    }
  }

  // Case-insensitive lookup helper for <dhcpd> keyed by OPNsense logical interface name
  const dhcpdMap = new Map<string, any>();
  if (root.dhcpd && typeof root.dhcpd === 'object') {
    for (const [k, v] of Object.entries<any>(root.dhcpd)) {
      if (v && typeof v === 'object') dhcpdMap.set(k.toLowerCase(), v);
    }
  }

  // Track original OPNsense interface metadata for DHCP subnet/router derivation
  const rawInterfaceMeta = new Map<string, { ipaddr?: string; subnet?: string }>();

  // 1. Interfaces
  const interfaces: Interface[] = [];
  if (root.interfaces) {
    for (const [key, ifData] of Object.entries<any>(root.interfaces)) {
      if (typeof ifData !== 'object' || !ifData) continue;
      const keyLower = key.toLowerCase().trim();
      const device = String(ifData.if || key).trim();
      const descr = String(ifData.descr ?? key.toUpperCase()).trim();

      // Skip loopback and OPNsense virtual tunnel group pseudo-interfaces (openvpn, wireguard)
      if (
        keyLower === 'lo0' ||
        device.toLowerCase() === 'lo0' ||
        device.toLowerCase() === 'openvpn' ||
        device.toLowerCase() === 'wireguard' ||
        (descr.includes('(Group)') && !ifData.ipaddr && !ifData.ipaddrv6)
      ) {
        continue;
      }

      rawInterfaceMeta.set(keyLower, {
        ipaddr: ifData.ipaddr ? String(ifData.ipaddr).trim() : undefined,
        subnet: ifData.subnet ? String(ifData.subnet).trim() : undefined,
      });

      const rawIp4 = ifData.ipaddr ? String(ifData.ipaddr).trim() : '';
      let ip4 = '';
      if (rawIp4 && rawIp4 !== 'dhcp' && rawIp4 !== 'none' && isValidIPv4(rawIp4)) {
        const subnet = String(ifData.subnet || '24').trim();
        ip4 = `${rawIp4}/${subnet}`;
      }

      const rawIp6 = ifData.ipaddrv6 ? String(ifData.ipaddrv6).trim() : '';
      let ipv6Mode: Interface['ipv6Mode'];
      let ipv6Address: string | undefined;
      if (rawIp6 === 'dhcp6') {
        ipv6Mode = 'auto';
      } else if (rawIp6 === 'track6') {
        ipv6Mode = 'delegated';
      } else if (rawIp6 === 'none') {
        ipv6Mode = 'disabled';
      } else if (rawIp6 && isValidIPv6(rawIp6)) {
        const subnet6 = String(ifData.subnetv6 || '64').trim();
        ipv6Mode = 'static';
        ipv6Address = `${rawIp6}/${subnet6}`;
      }

      let role: InterfaceRole = 'opt';
      if (keyLower === 'wan' || keyLower.startsWith('wan')) {
        role = 'wan';
      } else if (keyLower === 'lan' || keyLower.startsWith('lan')) {
        role = 'lan';
      }

      const dhcpEntry = dhcpdMap.get(keyLower);
      const hasActiveDhcp = Boolean(dhcpEntry && isXmlEnableActive(dhcpEntry.enable));

      let ifType: Interface['type'] = 'static';
      if (rawIp4 === 'dhcp') {
        ifType = 'dhcp';
      } else if (rawIp6 === 'track6' && !ip4) {
        ifType = 'track6';
      }

      interfaces.push({
        name: keyLower,
        device: device.slice(0, 15),
        role,
        ...(ipv6Mode ? { ipv6Mode } : {}),
        ...(hasActiveDhcp ? { dhcpServer: true } : {}),
        type: ifType,
        enabled: ifData.enable === undefined ? true : isXmlEnableActive(ifData.enable),
        description: descr || key.toUpperCase(),
        ipv4Address: ip4 || undefined,
        ...(ipv6Address ? { ipv6Address } : {}),
        mtu: ifData.mtu ? Number.parseInt(String(ifData.mtu), 10) || 1500 : 1500,
      });
    }
  }

  // 2. VLANs
  const vlans: Vlan[] = [];
  const rawVlanEntries = root.vlans?.vlan || root.vlans?.tag;
  if (rawVlanEntries) {
    const rawTags = asArray(rawVlanEntries);
    for (const t of rawTags) {
      if (!t?.tag) continue;
      const tagNum = Number.parseInt(String(t.tag), 10);
      if (!Number.isInteger(tagNum) || tagNum < 1 || tagNum > 4094) continue;
      const parentIf = String(t.if || 'lan').trim();
      const vlanIf = String(t.vlanif || `${parentIf}.${tagNum}`).trim();
      const parsedPcp = t.pcp !== undefined && t.pcp !== '' ? Number.parseInt(String(t.pcp), 10) : 0;
      const priority = Number.isInteger(parsedPcp) ? Math.max(0, Math.min(7, parsedPcp)) : 0;
      vlans.push({
        tag: tagNum,
        parentInterface: parentIf,
        vlanInterface: vlanIf,
        priority,
        description: t.descr ? String(t.descr) : `VLAN ${tagNum}`,
      });
    }
  }

  // 3. Aliases (both legacy <aliases><alias> and OPNsense MVC <OPNsense><Firewall><Alias><aliases><alias>)
  const aliases: Alias[] = [];
  const aliasMap = new Map<string, string>();
  const aliasEntriesBySafeName = new Map<string, { entries: string[]; type: Alias['type']; enabled: boolean }>();
  const rawLegacyAliases = asArray(root.aliases?.alias);
  const rawMvcAliases = asArray(root.OPNsense?.Firewall?.Alias?.aliases?.alias);
  for (const a of [...rawLegacyAliases, ...rawMvcAliases]) {
    if (!a?.name) continue;
    const origName = String(a.name).trim();
    const safeName = origName.replace(/[^a-zA-Z0-9_]/g, '_');
    if (!safeName) continue;
    aliasMap.set(origName, safeName);
    aliasMap.set(safeName, safeName);

    let rawEntries: string[] = [];
    if (a.address !== undefined && a.address !== null && String(a.address).trim() !== '') {
      rawEntries = String(a.address).split(/[\s,\r\n]+/).filter(Boolean);
    } else if (a.content !== undefined && a.content !== null && String(a.content).trim() !== '') {
      rawEntries = String(a.content).split(/[\s,\r\n]+/).filter(Boolean);
    }

    let aliasType: 'host' | 'network' | 'port' | 'mac' | 'urltable' = 'host';
    const opnType = String(a.type || 'host').toLowerCase();
    if (opnType.includes('net')) aliasType = 'network';
    else if (opnType.includes('port')) aliasType = 'port';
    else if (opnType.includes('mac')) aliasType = 'mac';
    else if (opnType.includes('url') || opnType === 'external') aliasType = 'urltable';

    const entries = aliasType === 'port' ? rawEntries.map((e) => e.replace(/:/g, '-')) : rawEntries;
    let enabled = a.enabled !== '0' && a.enabled !== 0 && a.enabled !== 'no';
    if (opnType === 'external' && entries.length === 0) {
      enabled = false;
      warnings.push(
        `External/dynamic OPNsense alias "${origName}" has no static entries in XML and was imported disabled.`,
      );
    }

    const descr = a.descr ? String(a.descr) : a.description ? String(a.description) : '';
    const existingIdx = aliases.findIndex((item) => item.name === safeName);
    const aliasObj: Alias = {
      name: safeName,
      type: aliasType,
      entries,
      description: descr,
      enabled,
    };
    if (existingIdx >= 0) {
      aliases[existingIdx] = aliasObj;
    } else {
      aliases.push(aliasObj);
    }
    aliasEntriesBySafeName.set(safeName, { entries, type: aliasType, enabled });
  }

  // 4. Firewall Rules
  const rules: FirewallRule[] = [];
  if (root.filter?.rule) {
    const rawRules = asArray(root.filter.rule);
    let sortOrder = 10;
    for (const r of rawRules) {
      const rawType = String(r.type ?? '').trim().toLowerCase();
      if (rawType === 'match') {
        warnings.push(
          `Skipped non-terminal OPNsense "match" rule${r.descr ? ` ("${r.descr}")` : ''}: queue/tag match rules do not pass or block traffic.`,
        );
        continue;
      }

      const associatedRuleId = String(r['associated-rule-id'] ?? '').trim();
      let action: 'pass' | 'block' | 'reject';
      let hasUnknownType = false;
      if (rawType === 'pass' || (rawType === '' && associatedRuleId !== '')) {
        action = 'pass';
      } else if (rawType === 'block') {
        action = 'block';
      } else if (rawType === 'reject') {
        action = 'reject';
      } else {
        action = 'block';
        hasUnknownType = true;
      }

      const rawProto = String(r.protocol || 'any').toLowerCase();
      const validProtos = new Set(['any', 'tcp', 'udp', 'tcp_udp', 'icmp', 'ipv6-icmp', 'esp', 'ah', 'gre']);
      let proto = rawProto === 'tcp/udp' || rawProto === 'tcp_udp' ? 'tcp_udp' : rawProto === 'icmpv6' ? 'ipv6-icmp' : rawProto;
      if (!validProtos.has(proto)) {
        proto = 'any';
      }
      const descr = r.descr ? String(r.descr) : '';

      // Parse source & destination
      const parsedSrc = parseXmlEndpoint(r.source, aliasMap, 'any');
      const parsedDst = parseXmlEndpoint(r.destination, aliasMap, 'any');
      const src = parsedSrc.addr;
      const srcPort = parsedSrc.port;
      const negatedSrc = parsedSrc.negated;
      const dst = parsedDst.addr;
      const dstPort = parsedDst.port;
      const negatedDst = parsedDst.negated;

      const hasNegation = negatedSrc || negatedDst;
      const ifaceList = String(r.interface || 'any')
        .split(',')
        .map((s) => s.trim().toLowerCase())
        .filter(Boolean);
      const effectiveIfaces = ifaceList.length > 0 ? ifaceList : ['any'];

      for (const singleIface of effectiveIfaces) {
        const ruleIndex = rules.length;
        const reviewPrefixes: string[] = [];
        if (hasUnknownType) reviewPrefixes.push(`Unknown rule type "${rawType || 'missing'}"`);
        if (hasNegation) reviewPrefixes.push('Negated match');
        const finalDescr = reviewPrefixes.length > 0 ? `[REVIEW: ${reviewPrefixes.join('; ')}] ${descr}`.trim() : descr;
        const isEnabled = hasNegation || hasUnknownType ? false : !isXmlFlagSet(r.disabled);

        if (hasUnknownType) {
          const matchSummary = `TYPE=${rawType || 'missing'} ${proto} from ${src} to ${dst}`;
          const explanation = `OPNsense rule "${descr || sortOrder}" has unrecognized or missing <type> "${rawType || 'missing'}" (${matchSummary}). Imported fail-closed with action: block and enabled: false.`;
          const suggestedResolution = `Verify the intended rule action (pass, block, or reject) in OPNsense before enabling.`;
          warnings.push(explanation + ' ' + suggestedResolution);
          reviewItems.push({
            ruleId: String(r['@_uuid'] || r.uuid || `rule-${ruleIndex + 1}`),
            ruleIndex,
            reason: 'manual_review',
            originalMatchSummary: matchSummary,
            explanation,
            suggestedResolution,
          });
        }

        if (hasNegation) {
          const reason: ImportReviewItem['reason'] =
            negatedSrc && negatedDst
              ? 'negated_both'
              : negatedSrc
                ? 'negated_source'
                : 'negated_destination';
          const matchSummary = `${action.toUpperCase()} ${proto} from ${negatedSrc ? `!${src}` : src} to ${negatedDst ? `!${dst}` : dst}`;
          const explanation = `Rule "${descr || sortOrder}" uses an inverted (NOT) ${reason === 'negated_both' ? 'source and destination' : reason === 'negated_source' ? 'source' : 'destination'} match (${matchSummary}). Imported with enabled: false so it cannot silently activate with inverted semantics.`;
          const suggestedResolution = `Split into an explicit preceding rule matching ${negatedSrc ? src : dst} with the opposite action, followed by a broader rule matching 'any', then enable the reviewed rules.`;
          warnings.push(explanation + ' ' + suggestedResolution);
          reviewItems.push({
            ruleId: String(r['@_uuid'] || r.uuid || `rule-${ruleIndex + 1}`),
            ruleIndex,
            reason,
            originalMatchSummary: matchSummary,
            explanation,
            suggestedResolution,
          });
        }

        const rawDir = String(r.direction || 'in').toLowerCase();
        rules.push({
          action,
          direction: rawDir === 'out' ? 'out' : 'in',
          interface: singleIface,
          quick: r.quick !== '0' && r.quick !== 0,
          protocol: (proto as any) || 'any',
          source: src,
          sourcePort: srcPort,
          destination: dst,
          destinationPort: dstPort,
          ...(negatedSrc ? { invertSource: true } : {}),
          ...(negatedDst ? { invertDestination: true } : {}),
          log: isXmlFlagSet(r.log),
          enabled: isEnabled,
          description: finalDescr,
          sortOrder,
        });
        sortOrder += 10;
      }
    }
  }

  // 5. NAT Rules
  const nat: NatRule[] = [];
  if (root.nat?.rule) {
    const rawNat = asArray(root.nat.rule);
    let sortOrder = 10;
    const validNatProtos = new Set(['any', 'tcp', 'udp', 'tcp_udp', 'icmp', 'ipv6-icmp', 'esp', 'ah', 'gre']);
    for (const n of rawNat) {
      const rawNatProto = String(n.protocol || 'tcp').toLowerCase();
      let natProto = rawNatProto === 'tcp/udp' || rawNatProto === 'tcp_udp' ? 'tcp_udp' : rawNatProto === 'icmpv6' ? 'ipv6-icmp' : rawNatProto;
      if (!validNatProtos.has(natProto)) natProto = 'tcp';

      const dnatSrc = parseXmlEndpoint(n.source, aliasMap, 'any');
      const dnatDst = parseXmlEndpoint(n.destination, aliasMap, 'wan_ip', true);
      const isNoRdr = n.nordr !== undefined && isXmlFlagSet(n.nordr);
      const baseNatDescr = n.descr ? String(n.descr) : '';

      const rawTarget = n.target ? String(n.target).trim() : '';
      let resolvedTargetIp = rawTarget;
      let targetAliasUnresolved = false;
      if (rawTarget && !isValidIPv4(rawTarget) && !isValidIPv6(rawTarget) && !isValidCIDR(rawTarget) && rawTarget !== 'wan_ip') {
        const mappedSafeName = aliasMap.get(rawTarget) || aliasMap.get(rawTarget.replace(/^\$/, ''));
        const aliasInfo = mappedSafeName ? aliasEntriesBySafeName.get(mappedSafeName) : undefined;
        const firstValidIp = aliasInfo?.entries.find((e) => isValidIPv4(e) || isValidIPv6(e) || isValidCIDR(e));
        if (firstValidIp) {
          resolvedTargetIp = firstValidIp;
          if ((aliasInfo?.entries.length ?? 0) > 1) {
            warnings.push(
              `OPNsense DNAT rule "${baseNatDescr || sortOrder}" targeted alias "${rawTarget}" with ${aliasInfo?.entries.length} entries; resolved to first IP ${firstValidIp}.`,
            );
          }
        } else {
          resolvedTargetIp = '';
          targetAliasUnresolved = true;
          warnings.push(
            `OPNsense DNAT rule "${baseNatDescr || sortOrder}" target "${rawTarget}" is not a valid IP/CIDR or populated host alias; imported with enabled: false.`,
          );
        }
      }

      const hasNatReview = dnatSrc.negated || dnatDst.negated || isNoRdr || targetAliasUnresolved;
      if (dnatSrc.negated || dnatDst.negated || isNoRdr) {
        warnings.push(
          `OPNsense DNAT rule "${baseNatDescr || sortOrder}" uses ${isNoRdr ? '<nordr/> exclusion' : 'negated source/destination matching'} which cannot be safely activated as a standard forward; imported with enabled: false.`,
        );
      }

      const rawLocalPort = n['local-port'] ?? n.local_port ?? '';
      const rawDstPort = n.destination?.port ?? rawLocalPort;

      nat.push({
        type: 'dnat',
        interface: String(n.interface || 'wan').trim().toLowerCase(),
        protocol: natProto as any,
        source: dnatSrc.addr,
        sourcePort: dnatSrc.port,
        destination: dnatDst.addr,
        destinationPort: normalizeXmlPort(rawDstPort, aliasMap),
        targetIp: resolvedTargetIp,
        targetPort: normalizeXmlPort(rawLocalPort, aliasMap),
        log: isXmlFlagSet(n.log),
        enabled: hasNatReview ? false : !isXmlFlagSet(n.disabled),
        description: hasNatReview
          ? `[REVIEW: ${isNoRdr ? 'No-RDR' : targetAliasUnresolved ? 'Unresolved Target' : 'Negated NAT'}] ${baseNatDescr}`.trim()
          : baseNatDescr,
        sortOrder,
      });
      sortOrder += 10;
    }
  }

  // 6. DHCP Server (dhcpd)
  const subnets: DhcpSubnet[] = [];
  if (root.dhcpd) {
    for (const [ifKey, dData] of Object.entries<any>(root.dhcpd)) {
      if (typeof dData !== 'object' || !dData || !isXmlEnableActive(dData.enable)) continue;
      const ifLower = ifKey.toLowerCase().trim();
      const ifMeta = rawInterfaceMeta.get(ifLower);
      const derivedSubnet =
        (ifMeta?.ipaddr && ipv4ToSubnetCidr(ifMeta.ipaddr, ifMeta.subnet)) ||
        '192.168.1.0/24';
      const defaultRange = defaultPoolRangeForSubnet(derivedSubnet, ifMeta?.ipaddr);

      const range = dData.range || {};
      const poolStart = range.from && isValidIPv4(String(range.from).trim()) ? String(range.from).trim() : defaultRange.from;
      const poolEnd = range.to && isValidIPv4(String(range.to).trim()) ? String(range.to).trim() : defaultRange.to;

      const staticMappings = [];
      if (dData.staticmap) {
        const rawMap = asArray(dData.staticmap);
        for (const m of rawMap) {
          const mac = m?.mac ? String(m.mac).trim().toLowerCase() : '';
          const ip = m?.ipaddr ? String(m.ipaddr).trim() : '';
          if (mac && ip && isValidMAC(mac) && isValidIPv4(ip)) {
            staticMappings.push({
              mac,
              ip,
              hostname: m.hostname ? String(m.hostname).trim() : '',
              description: m.descr ? String(m.descr).trim() : '',
            });
          }
        }
      }

      const rawGateway = dData.gateway ? String(dData.gateway).trim() : '';
      const routers = rawGateway
        ? [rawGateway]
        : ifMeta?.ipaddr && isValidIPv4(ifMeta.ipaddr)
          ? [ifMeta.ipaddr]
          : [];
      const dhcpDnsServers = asArray(dData.dnsserver)
        .map((d) => String(d ?? '').trim())
        .filter((d) => d && isValidIPv4(d));

      subnets.push({
        interface: ifLower,
        subnet: derivedSubnet,
        poolStart,
        poolEnd,
        routers,
        dnsServers: dhcpDnsServers,
        staticMappings,
        enabled: true,
      });
    }
  }

  // 7. DNS Host Overrides (Unbound legacy + MVC unboundplus + Dnsmasq)
  const hostOverrides: DnsHostOverride[] = [];
  const seenOverrides = new Set<string>();
  const addHostOverride = (hostRaw: unknown, domainRaw: unknown, ipRaw: unknown, descrRaw: unknown) => {
    const h = String(hostRaw ?? '').trim();
    const d = String(domainRaw ?? '').trim();
    const ip = String(ipRaw ?? '').trim();
    if (!h || !d || !ip || (!isValidIPv4(ip) && !isValidIPv6(ip))) return;
    const key = `${h}.${d}`.toLowerCase();
    if (seenOverrides.has(key)) return;
    seenOverrides.add(key);
    hostOverrides.push({
      hostname: h,
      domain: d,
      ip,
      description: String(descrRaw ?? '').trim().slice(0, 255),
    });
  };

  for (const h of asArray(root.unbound?.hosts)) {
    addHostOverride(h?.host, h?.domain, h?.ip, h?.descr);
  }
  for (const hc of asArray(root.OPNsense?.unboundplus?.hosts)) {
    const entries =
      Array.isArray(hc?.host) || (hc?.host && typeof hc.host === 'object') ? asArray(hc.host) : [hc];
    for (const h of entries) {
      if (!h || h?.enabled === '0') continue;
      addHostOverride(h?.hostname ?? h?.host, h?.domain, h?.server ?? h?.ip, h?.description ?? h?.descr);
    }
  }
  for (const h of asArray(root.dnsmasq?.hosts)) {
    addHostOverride(h?.host, h?.domain, h?.ip, h?.descr);
  }

  const dnsmasqEnabled = isXmlEnableActive(root.dnsmasq?.enable);
  if (dnsmasqEnabled) {
    warnings.push(
      `OPNsense Dnsmasq was enabled on port ${root.dnsmasq?.port || '53'} (regdhcp=${root.dnsmasq?.regdhcp || '0'}, regdhcpstatic=${root.dnsmasq?.regdhcpstatic || '0'}); host overrides (${asArray(root.dnsmasq?.hosts).length}) were consolidated into Axonwall Unbound on port 53.`,
    );
  }

  const mvcDotServers = asArray(root.OPNsense?.unboundplus?.dots?.dot)
    .filter((d) => d?.enabled !== '0' && d?.server)
    .map((d) => `${String(d.server).trim()}@${String(d.port || '853').trim()}${d.verify ? `#${String(d.verify).trim()}` : ''}`);
  const dotEnabled = mvcDotServers.length > 0 || dnsServers.length === 0;
  const dotUpstreams =
    mvcDotServers.length > 0
      ? mvcDotServers
      : dnsServers.length > 0
        ? dnsServers
        : ['1.1.1.1@853#cloudflare-dns.com'];

  // 8. WireGuard (OPNsense MVC wireguard)
  let wireguard: WireGuardConfig | undefined;
  const wgSection = root.OPNsense?.wireguard;
  if (wgSection && isXmlEnableActive(wgSection.general?.enabled)) {
    const clientByUuid = new Map<string, any>();
    for (const c of unwrapPath(wgSection, 'client', 'clients', 'client')) {
      const uuid = c?.['@_uuid'];
      if (uuid && c.enabled !== '0') {
        clientByUuid.set(String(uuid), c);
      }
    }

    const enabledServers = unwrapPath(wgSection, 'server', 'servers', 'server')
      .filter((s) => s && isXmlEnableActive(s.enabled))
      .sort((a, b) => Number.parseInt(String(a.instance ?? '0'), 10) - Number.parseInt(String(b.instance ?? '0'), 10));

    if (enabledServers.length > 0) {
      const primary = enabledServers[0]!;
      const rawTunnels = String(primary.tunneladdress || '10.10.0.1/24')
        .split(/[\s,]+/)
        .map((x) => x.trim())
        .filter(Boolean);
      const primaryAddr = rawTunnels.find((t) => isValidIPv4(t.split('/')[0] || '')) || rawTunnels[0] || '10.10.0.1/24';
      const parsedPort = Number.parseInt(String(primary.port || '51820'), 10);
      const listenPort = Number.isInteger(parsedPort) && parsedPort >= 1 && parsedPort <= 65535 ? parsedPort : 51820;
      const rawPriv = primary.privkey ? String(primary.privkey).trim() : '';
      const privateKey = rawPriv.length >= 32 ? rawPriv : undefined;

      const peers: WireGuardPeer[] = [];
      const linkedPeerIds = String(primary.peers || '')
        .split(',')
        .map((id) => id.trim())
        .filter(Boolean);
      for (const peerUuid of linkedPeerIds) {
        const c = clientByUuid.get(peerUuid);
        if (!c) continue;
        const pubKey = String(c.pubkey || '').trim();
        const allowedIps = String(c.tunneladdress || '')
          .split(/[\s,]+/)
          .map((x) => x.trim())
          .filter(Boolean);
        if (pubKey.length < 32 || allowedIps.length === 0) continue;
        const rawPsk = c.psk ? String(c.psk).trim() : '';
        const srvAddr = c.serveraddress ? String(c.serveraddress).trim() : '';
        const srvPort = c.serverport ? String(c.serverport).trim() : '';
        const endpoint = srvAddr && srvPort ? `${srvAddr}:${srvPort}` : srvAddr || undefined;
        const rawKeepalive = c.keepalive !== undefined && c.keepalive !== '' ? Number.parseInt(String(c.keepalive), 10) : 25;
        const persistentKeepalive = Number.isInteger(rawKeepalive)
          ? Math.max(0, Math.min(3600, rawKeepalive))
          : 25;

        peers.push({
          name: String(c.name || peerUuid).trim() || peerUuid,
          publicKey: pubKey,
          ...(rawPsk.length >= 32 ? { presharedKey: rawPsk } : {}),
          allowedIps,
          ...(endpoint ? { endpoint } : {}),
          persistentKeepalive,
          enabled: true,
        });
      }

      wireguard = {
        enabled: true,
        listenPort,
        ...(privateKey ? { privateKey } : {}),
        address: primaryAddr,
        peers,
      };

      if (enabledServers.length > 1) {
        const extras = enabledServers
          .slice(1)
          .map((s) => `${s.name || 'wg'} (port=${s.port}, tunnel=${s.tunneladdress}, peers=${String(s.peers || '').split(',').filter(Boolean).length})`)
          .join('; ');
        warnings.push(
          `OPNsense defines ${enabledServers.length} enabled WireGuard instances; imported primary "${primary.name || 'wg0'}" (: ${listenPort}, ${primaryAddr}) with ${peers.length} peers. Additional instance(s) not modeled in single-wg0 schema: ${extras}.`,
        );
      }
    }
  }

  // 9. OpenVPN (legacy <openvpn><openvpn-server>)
  let openvpn: OpenVpnConfig | undefined;
  const ovpnRaw = asArray(root.openvpn?.['openvpn-server']).filter((s) => s && !isXmlFlagSet(s.disable));
  if (ovpnRaw.length > 0) {
    const servers: OpenVpnServer[] = [];
    for (let i = 0; i < ovpnRaw.length; i += 1) {
      const s = ovpnRaw[i]!;
      const vpnId = String(s.vpnid || i + 1).trim();
      const rawName = String(s.description || `ovpn_server_${vpnId}`)
        .trim()
        .replace(/[^a-zA-Z0-9_.-]/g, '_')
        .slice(0, 64) || `ovpn_server_${vpnId}`;
      const devName = `ovpns${vpnId}`.replace(/[^a-zA-Z0-9_-]/g, '_');
      const tunnelNetwork = String(s.tunnel_network || '10.8.0.0/24').trim();
      if (!isValidCIDR(tunnelNetwork)) continue;
      const localNetwork = s.local_network ? String(s.local_network).trim() : undefined;
      const proto = String(s.protocol || 'UDP').toLowerCase().startsWith('tcp') ? 'tcp' : 'udp';
      const parsedPort = Number.parseInt(String(s.local_port || '1194'), 10);
      const port = Number.isInteger(parsedPort) && parsedPort >= 1 && parsedPort <= 65535 ? parsedPort : 1194;
      const cipher = String(s.crypto || 'AES-256-GCM').trim();
      const authDigest = String(s.digest || 'SHA256').trim();
      servers.push({
        name: rawName,
        enabled: true,
        protocol: proto,
        port,
        deviceType: String(s.dev_mode || 'tun').toLowerCase() === 'tap' ? 'tap' : 'tun',
        devName,
        dcoEnabled: !cipher.toUpperCase().includes('CBC') && String(s.custom_options || '').includes('disable-dco') === false,
        tunnelNetwork,
        ...(localNetwork ? { localNetwork } : {}),
        cipher,
        authDigest,
        clientToClient: isXmlFlagSet(s.client2client),
        duplicateCn: isXmlFlagSet(s.duplicate_cn),
        cso: [],
        description: String(s.description || '').slice(0, 255),
      });
    }
    if (servers.length > 0) {
      openvpn = { enabled: true, servers };
      warnings.push(
        `Imported ${servers.length} OpenVPN server definition(s); CA/server PKI certificates, tls-crypt static keys, and TOTP auth hooks must be migrated manually from OPNsense backup.`,
      );
    }
  }

  // 10. DynDNS (OPNsense MVC DynDNS)
  let ddns: DdnsConfig | undefined;
  const ddnsAccounts = asArray(root.OPNsense?.DynDNS?.accounts?.account).filter(
    (a) => a && isXmlEnableActive(a.enabled),
  );
  if (ddnsAccounts.length > 0) {
    const entries: DdnsEntry[] = [];
    for (const acc of ddnsAccounts) {
      const svc = String(acc.service || 'custom').trim().toLowerCase();
      const knownProviders = new Set(['cloudflare', 'route53', 'duckdns', 'desec', 'linode']);
      const isKnown = knownProviders.has(svc);
      const provider = (isKnown ? svc : 'custom') as DdnsEntry['provider'];
      const hostList = String(acc.hostnames || '')
        .split(/[\s,]+/)
        .map((h) => h.trim())
        .filter((h) => /^[a-zA-Z0-9_.-]+$/.test(h));
      const rawCheckInterval = acc.checkip_timeout ? Number.parseInt(String(acc.checkip_timeout), 10) : 300;
      const checkIntervalSeconds = Number.isInteger(rawCheckInterval)
        ? Math.max(60, Math.min(86400, rawCheckInterval))
        : 300;
      for (const host of hostList) {
        if (!isKnown) {
          warnings.push(
            `DynDNS account for "${host}" uses unsupported provider "${svc}"; imported as provider "custom" with enabled: false until customUpdateUrl is supplied.`,
          );
        }
        entries.push({
          provider,
          hostname: host,
          ...(acc.zone ? { zone: String(acc.zone).trim() } : {}),
          interface: String(acc.interface || 'wan').trim().toLowerCase(),
          ipVersion: acc.dynipv6host ? 'dual' : 'ipv4',
          ...(acc.password ? { apiToken: String(acc.password).trim() } : {}),
          checkIntervalSeconds,
          proxied: false,
          enabled: isKnown,
        });
      }
    }
    if (entries.length > 0) {
      ddns = { enabled: entries.some((e) => e.enabled), entries };
    }
  }

  // 11. ACME Client (OPNsense MVC AcmeClient)
  let acme: AcmeConfig | undefined;
  const acmeSection = root.OPNsense?.AcmeClient;
  const DOMAIN_RE = /^(?:\*\.)?[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$/;
  const EMAIL_RE = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;
  if (acmeSection && (isXmlEnableActive(acmeSection.settings?.enabled) || acmeSection.certificates?.certificate)) {
    const validationsByUuid = new Map<string, any>();
    for (const v of asArray(acmeSection.validations?.validation)) {
      if (v?.['@_uuid']) validationsByUuid.set(String(v['@_uuid']), v);
    }

    const accounts: AcmeAccount[] = [];
    for (const a of asArray(acmeSection.accounts?.account)) {
      if (!a || !isXmlEnableActive(a.enabled)) continue;
      const email = String(a.email || '').trim();
      const name = String(a.name || '').trim();
      if (!name || !EMAIL_RE.test(email)) continue;
      const caType = String(a.ca || 'letsencrypt').toLowerCase();
      const caDirectoryUrl =
        caType === 'letsencrypt_test'
          ? 'https://acme-staging-v02.api.letsencrypt.org/directory'
          : 'https://acme-v02.api.letsencrypt.org/directory';
      accounts.push({
        name,
        email,
        caDirectoryUrl,
        ...(a.eab_kid ? { eabKid: String(a.eab_kid).trim() } : {}),
        ...(a.eab_hmac ? { eabHmacKey: String(a.eab_hmac).trim() } : {}),
        enabled: true,
      });
    }

    const certificates: AcmeCertificate[] = [];
    for (const c of asArray(acmeSection.certificates?.certificate)) {
      if (!c || !isXmlEnableActive(c.enabled)) continue;
      const domainName = String(c.name || '').trim();
      if (!DOMAIN_RE.test(domainName)) continue;
      const safeCertName = domainName.replace(/[^a-zA-Z0-9_.-]/g, '_');
      const altNames = String(c.altNames || '')
        .split(',')
        .map((x) => x.trim())
        .filter((x) => DOMAIN_RE.test(x) && x !== domainName);
      const valMethod = validationsByUuid.get(String(c.validationMethod || ''));
      const methodRaw = String(valMethod?.method || 'http01').toLowerCase();
      const challengeType: AcmeCertificate['challengeType'] = methodRaw.includes('dns') ? 'dns-01' : 'http-01';
      const renewInterval = c.renewInterval ? Number.parseInt(String(c.renewInterval), 10) : 30;
      certificates.push({
        name: safeCertName,
        domain: domainName,
        altNames,
        challengeType,
        ...(challengeType === 'dns-01' && valMethod?.dns_service
          ? { dnsProvider: String(valMethod.dns_service).replace(/^dns_/, '').replace(/[^a-zA-Z0-9_-]/g, '_') }
          : {}),
        autoRenew: c.autoRenewal !== '0',
        renewDaysBeforeExpiry: Number.isInteger(renewInterval) && renewInterval > 0 ? renewInterval : 30,
        deployServices: ['haproxy'],
        status: String(c.statusCode || '') === '200' ? 'valid' : 'pending',
      });
    }

    if (accounts.length > 0 || certificates.length > 0) {
      acme = {
        enabled: isXmlEnableActive(acmeSection.settings?.enabled) || certificates.length > 0,
        accounts,
        certificates,
        internalCAs: [],
      };
    }
  }

  // 12. HAProxy (OPNsense MVC HAProxy)
  let haproxy: HaProxyPluginConfig | undefined;
  const hapSection = root.OPNsense?.HAProxy;
  if (hapSection && isXmlEnableActive(hapSection.general?.enabled)) {
    const hapUsersByUuid = new Map<string, { username: string; password: string }>();
    for (const u of asArray(hapSection.users?.user)) {
      if (!u?.['@_uuid'] || !isXmlEnableActive(u.enabled)) continue;
      const username = String(u.name || '').trim();
      const password = String(u.password || '').trim();
      if (username && password) {
        hapUsersByUuid.set(String(u['@_uuid']), { username, password });
      }
    }

    const hapGroupsByUuid = new Map<string, Array<{ username: string; password: string }>>();
    for (const g of asArray(hapSection.groups?.group)) {
      if (!g?.['@_uuid'] || !isXmlEnableActive(g.enabled)) continue;
      const members = String(g.members || '')
        .split(',')
        .map((id) => hapUsersByUuid.get(id.trim()))
        .filter((u): u is { username: string; password: string } => Boolean(u));
      hapGroupsByUuid.set(String(g['@_uuid']), members);
    }

    const hapServersByUuid = new Map<string, HaProxyBackendServer>();
    for (const s of asArray(hapSection.servers?.server)) {
      if (!s?.['@_uuid'] || !isXmlEnableActive(s.enabled)) continue;
      const name = sanitizeSafeIdentifier(String(s.name || 'srv').trim()) || 'srv';
      const address = String(s.address || '').trim();
      if (!address) continue;
      const isSsl = isXmlEnableActive(s.ssl);
      const rawPort = Number.parseInt(String(s.port || ''), 10);
      const port = Number.isInteger(rawPort) && rawPort >= 1 && rawPort <= 65535 ? rawPort : isSsl ? 443 : 80;
      if (!Number.isInteger(rawPort)) {
        warnings.push(`HAProxy server "${name}" (${address}) had no port set; defaulted to ${port}.`);
      }
      hapServersByUuid.set(String(s['@_uuid']), {
        name,
        address,
        port,
        check: false,
        ...(isSsl ? { ssl: true, sslVerify: isXmlEnableActive(s.sslVerify) ? 'required' : 'none' } : {}),
      });
    }

    const hapAclsByUuid = new Map<string, any>();
    for (const a of asArray(hapSection.acls?.acl)) {
      if (a?.['@_uuid']) hapAclsByUuid.set(String(a['@_uuid']), a);
    }

    const hapActionsByUuid = new Map<string, any>();
    for (const a of asArray(hapSection.actions?.action)) {
      if (a?.['@_uuid']) hapActionsByUuid.set(String(a['@_uuid']), a);
    }

    const rawBackends = asArray(hapSection.backends?.backend);
    const beNameByUuid = new Map<string, string>();
    const beBySafeName = new Map<string, HaProxyBackend>();

    for (const b of rawBackends) {
      if (!b?.['@_uuid'] || !isXmlEnableActive(b.enabled)) continue;
      const safeName = sanitizeSafeIdentifier(String(b.name || '').trim());
      if (!safeName) continue;
      beNameByUuid.set(String(b['@_uuid']), safeName);

      const servers = String(b.linkedServers || '')
        .split(',')
        .map((id) => hapServersByUuid.get(id.trim()))
        .filter((s): s is HaProxyBackendServer => Boolean(s));

      const basicAuthUsers: Array<{ username: string; password: string }> = [];
      if (isXmlEnableActive(b.basicAuthEnabled)) {
        const seenUsernames = new Set<string>();
        for (const uid of String(b.basicAuthUsers || '').split(',')) {
          const u = hapUsersByUuid.get(uid.trim());
          if (u && !seenUsernames.has(u.username)) {
            seenUsernames.add(u.username);
            basicAuthUsers.push(u);
          }
        }
        for (const gid of String(b.basicAuthGroups || '').split(',')) {
          for (const u of hapGroupsByUuid.get(gid.trim()) ?? []) {
            if (!seenUsernames.has(u.username)) {
              seenUsernames.add(u.username);
              basicAuthUsers.push(u);
            }
          }
        }
      }

      const algoRaw = String(b.algorithm || 'roundrobin').toLowerCase();
      const balance: HaProxyBackend['balance'] =
        algoRaw === 'leastconn' ? 'leastconn' : algoRaw === 'source' ? 'source' : 'roundrobin';
      const mode: HaProxyBackend['mode'] = String(b.mode || 'http').toLowerCase() === 'tcp' ? 'tcp' : 'http';

      beBySafeName.set(safeName, {
        name: safeName,
        mode,
        balance,
        ...(basicAuthUsers.length > 0 ? { basicAuthUsers } : {}),
        servers,
      });
    }

    const frontends: HaProxyFrontend[] = [];
    const referencedBackends = new Set<string>();
    const primaryCertName = acme?.certificates?.[0]?.name;

    for (const fe of asArray(hapSection.frontends?.frontend)) {
      if (!fe || !isXmlEnableActive(fe.enabled)) continue;
      const feName = sanitizeSafeIdentifier(String(fe.name || 'fe').trim()) || 'fe';
      const bindFirst = String(fe.bind || '0.0.0.0:80').split(/[\s,]+/)[0] || '0.0.0.0:80';
      const portMatch = bindFirst.match(/:(\d+)$/);
      const bindPort = portMatch ? Number.parseInt(portMatch[1]!, 10) : 80;
      if (bindPort < 1 || bindPort > 65535) continue;

      const defaultBackend = beNameByUuid.get(String(fe.defaultBackend || '').trim()) || '';
      if (!defaultBackend) continue;
      referencedBackends.add(defaultBackend);

      const isSsl = isXmlEnableActive(fe.ssl_enabled);
      const hostRules: HaProxyHostRule[] = [];
      const pathRules: HaProxyPathRule[] = [];
      const skippedActions: string[] = [];

      for (const actId of String(fe.linkedActions || '').split(',').map((s) => s.trim()).filter(Boolean)) {
        const act = hapActionsByUuid.get(actId);
        if (!act || !isXmlEnableActive(act.enabled)) continue;
        if (String(act.type || '') !== 'use_backend') {
          skippedActions.push(String(act.name || actId));
          continue;
        }
        const targetBe = beNameByUuid.get(String(act.use_backend || '').trim());
        if (!targetBe) continue;
        const aclIds = String(act.linkedAcls || '').split(',').map((s) => s.trim()).filter(Boolean);
        if (aclIds.length !== 1) {
          skippedActions.push(String(act.name || actId));
          continue;
        }
        const acl = hapAclsByUuid.get(aclIds[0]!);
        if (!acl || isXmlFlagSet(acl.negate)) {
          skippedActions.push(String(act.name || actId));
          continue;
        }
        const expr = String(acl.expression || '');
        if (expr === 'hdr' && acl.hdr) {
          hostRules.push({ hostname: String(acl.hdr).trim(), backend: targetBe });
          referencedBackends.add(targetBe);
        } else if (expr === 'path_beg' && acl.path_beg) {
          pathRules.push({ matchType: 'beg', path: String(acl.path_beg).trim(), backend: targetBe });
          referencedBackends.add(targetBe);
        } else if (expr === 'path' && acl.path) {
          pathRules.push({ matchType: 'exact', path: String(acl.path).trim(), backend: targetBe });
          referencedBackends.add(targetBe);
        } else {
          skippedActions.push(`${String(act.name || actId)} (${expr})`);
        }
      }

      if (skippedActions.length > 0) {
        warnings.push(
          `HAProxy frontend "${feName}" uses complex/unsupported ACL expressions skipped from auto-rules: ${skippedActions.join(', ')}. Review manually.`,
        );
      }

      frontends.push({
        name: feName,
        bindPort,
        ssl: isSsl,
        ...(isSsl && isXmlEnableActive(fe.ssl_hstsEnabled) ? { hsts: true } : {}),
        defaultBackend,
        ...(isSsl && primaryCertName ? { certName: primaryCertName } : {}),
        ...(hostRules.length > 0 ? { hostRules } : {}),
        ...(pathRules.length > 0 ? { pathRules } : {}),
        ...(isXmlEnableActive(fe.forwardFor) ? { sanitizeProxyHeaders: true } : {}),
      });
    }

    const backends = Array.from(beBySafeName.values()).filter(
      (b) => referencedBackends.has(b.name) || b.servers.length > 0,
    );

    if (frontends.length > 0 || backends.length > 0) {
      haproxy = {
        enabled: true,
        mode: 'http',
        frontends,
        backends,
      };
      if (frontends.some((f) => f.ssl) && !primaryCertName) {
        warnings.push(
          `HAProxy SSL frontend has no matching ACME certificate name mapped; deploy PEM certificates under /etc/axonwall/certs/<certName>.pem and set certName.`,
        );
      }
    }
  }

  const state: DesiredState = {
    version: 1,
    system: {
      hostname,
      domain,
      dnsServers: dnsServers.length > 0 ? dnsServers : ['1.1.1.1'],
      timezone: system.timezone || 'UTC',
      flowtableOffload: true,
      antiLockout: {
        enabled: true,
        interface: 'lan',
        ports: [22, 80, 443, 3000],
      },
    },
    interfaces,
    aliases,
    rules,
    nat,
    gateways: [],
    gatewayGroups: [],
    vlans,
    bridges: [],
    bonds: [],
    virtualIps: [],
    vrfs: [],
    dhcp: {
      enabled: subnets.length > 0,
      subnets,
    },
    dns: {
      enabled: true,
      listenPort: 53,
      dnssec: true,
      dotEnabled,
      dotUpstreams,
      hostOverrides,
    },
    ...(ddns ? { ddns } : {}),
    ...(wireguard ? { wireguard } : {}),
    ...(openvpn ? { openvpn } : {}),
    ...(acme ? { acme } : {}),
    ...(haproxy ? { haproxy } : {}),
    routes: [],
  };

  return {
    success: true,
    vendor: 'opnsense',
    version: root['@_version'] || 'unknown',
    sourceFormat: 'OPNsense XML (config.xml)',
    interfacesCount: interfaces.length,
    vlansCount: vlans.length,
    aliasesCount: aliases.length,
    rulesCount: rules.length,
    natRulesCount: nat.length,
    dhcpSubnetsCount: subnets.length,
    dnsOverridesCount: hostOverrides.length,
    routesCount: 0,
    warnings,
    reviewItems,
    state,
  };
}
