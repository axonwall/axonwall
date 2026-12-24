import { z } from 'zod';

/**
 * Structural subset of an Ecosystem OS DesiredState (e.g. EluvixOS) consumed by
 * translateDesiredStateToUkiConfig without coupling this SDK to host OS schemas.
 */
export interface HostDesiredStateLike {
  hostedEdge?: {
    enabled?: boolean;
    wan?: { device?: string };
    lan?: { device?: string };
    portForwards?: Array<Record<string, unknown>>;
    routes?: Array<Record<string, unknown>>;
    plugins?: string[];
  };
  fleet?: {
    nodes?: Array<{
      id: string;
      wanInterface?: string;
      lanInterface?: string;
      portForwards?: Array<Record<string, unknown>>;
      routes?: Array<Record<string, unknown>>;
    }>;
  };
  rules?: Array<Record<string, unknown>>;
  threatHarvester?: { enabled?: boolean };
}

const IFACE_RE = /^[a-zA-Z0-9_.-]{1,15}$/;
const COMMENT_RE = /^[a-zA-Z0-9 _.:/-]{0,64}$/;

export const UkiPortForwardRuleSchema = z.object({
  proto: z.enum(['tcp', 'udp']),
  wanPort: z.number().int().min(1).max(65535),
  targetIp: z.string().min(7).max(45),
  targetPort: z.number().int().min(1).max(65535),
  comment: z.string().regex(COMMENT_RE).optional(),
});
export type UkiPortForwardRule = z.infer<typeof UkiPortForwardRuleSchema>;

export const UkiFilterRuleSchema = z.object({
  action: z.enum(['accept', 'drop', 'reject']),
  inInterface: z.string().regex(IFACE_RE).optional(),
  outInterface: z.string().regex(IFACE_RE).optional(),
  proto: z.enum(['tcp', 'udp', 'icmp', 'icmpv6']).optional(),
  srcCidr: z.string().max(64).optional(),
  dstCidr: z.string().max(64).optional(),
  dstPort: z.number().int().min(1).max(65535).optional(),
  comment: z.string().regex(COMMENT_RE).optional(),
});
export type UkiFilterRule = z.infer<typeof UkiFilterRuleSchema>;

export const UkiIPv6AllowRuleSchema = z.object({
  proto: z.enum(['tcp', 'udp', 'icmpv6']),
  dstCidr: z.string().max(64).optional(),
  dstPort: z.number().int().min(1).max(65535),
  comment: z.string().regex(COMMENT_RE).optional(),
});

export const UkiDesiredConfigSchema = z.object({
  wanInterface: z.string().regex(IFACE_RE).optional(),
  lanInterface: z.string().regex(IFACE_RE).optional(),
  mgmtInterface: z.string().regex(IFACE_RE).optional(),
  interfaces: z
    .array(
      z.object({
        name: z.string(),
        device: z.string().regex(IFACE_RE),
        address: z.string().optional(),
        gateway: z.string().optional(),
        ipv6Mode: z.string().optional(),
        ipv6Address: z.string().optional(),
        mtu: z.number().int().min(576).max(9216).optional(),
        enabled: z.boolean(),
      }),
    )
    .optional(),
  routes: z
    .array(
      z.object({
        destination: z.string(),
        gateway: z.string(),
        device: z.string().optional(),
      }),
    )
    .optional(),
  firewall: z
    .object({
      defaultForwardPolicy: z.enum(['drop', 'accept']).optional(),
      masquerade: z.boolean().optional(),
      allowLanToWan: z.boolean().optional(),
      apiAllowCidrs: z.array(z.string()).optional(),
      portForwards: z.array(UkiPortForwardRuleSchema).optional(),
      rules: z.array(UkiFilterRuleSchema).optional(),
      ipv6Allow: z.array(UkiIPv6AllowRuleSchema).optional(),
    })
    .optional(),
  portForwards: z.array(UkiPortForwardRuleSchema).optional(),
  companions: z
    .object({
      enable: z.array(z.string()).optional(),
      disable: z.array(z.string()).optional(),
    })
    .optional(),
  harvester: z
    .object({
      enabled: z.boolean(),
      maxBufferedEvents: z.number().int().min(64).max(16384).optional(),
      flushIntervalSec: z.number().int().min(1).max(300).optional(),
    })
    .optional(),
  rawNftOverride: z.string().optional(),
  confirmTimeoutSec: z.number().int().min(0).max(600).optional(),
});
export type UkiDesiredConfig = z.infer<typeof UkiDesiredConfigSchema>;

export const UkiApiPathSchema = z
  .string()
  .min(1)
  .max(256)
  .refine(
    (p) => (p === '/openapi.json' || p.startsWith('/api/v1/')) && !p.includes('..') && !p.includes('\\') && !p.includes('://'),
    'UKI API path must equal /openapi.json or start with /api/v1/ without traversal or scheme',
  );

export const UkiTunnelRequestSchema = z.object({
  satelliteId: z.string().regex(/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$/).optional(),
  targetUrl: z.string().url().optional(),
  bearerToken: z.string().min(1).max(512).optional(),
  method: z.enum(['GET', 'POST', 'PUT', 'DELETE']).default('GET'),
  path: UkiApiPathSchema,
  body: z.unknown().optional(),
});
export type UkiTunnelRequest = z.infer<typeof UkiTunnelRequestSchema>;

function sanitizeComment(raw: unknown): string | undefined {
  if (typeof raw !== 'string') return undefined;
  const cleaned = raw.replace(/[^a-zA-Z0-9 _.:/-]/g, '').trim().slice(0, 64);
  return cleaned || undefined;
}

/**
 * Translates an Ecosystem OS DesiredState into a self-contained UkiDesiredConfig
 * understood directly by the standalone Axonwall Go binary / UKI API v1.
 */
export function translateDesiredStateToUkiConfig(
  state: HostDesiredStateLike,
  options: { satelliteId?: string; confirmTimeoutSec?: number } = {},
): UkiDesiredConfig {
  const hostedEdge = state.hostedEdge;
  const fleetNode = options.satelliteId
    ? (state.fleet?.nodes ?? []).find((n) => n.id.toLowerCase() === options.satelliteId!.toLowerCase())
    : undefined;

  const wanInterface = fleetNode?.wanInterface || hostedEdge?.wan?.device || 'eth0';
  const lanInterface = fleetNode?.lanInterface || hostedEdge?.lan?.device || 'eth1';

  const rawPfs = fleetNode?.portForwards || hostedEdge?.portForwards || [];
  const portForwards: UkiPortForwardRule[] = rawPfs
    .filter((pf) => pf && (pf.proto === 'tcp' || pf.proto === 'udp') && pf.wanPort && pf.targetIp && pf.targetPort)
    .map((pf) => {
      const comment = sanitizeComment(pf.comment);
      return {
        proto: pf.proto as 'tcp' | 'udp',
        wanPort: Number(pf.wanPort),
        targetIp: String(pf.targetIp),
        targetPort: Number(pf.targetPort),
        ...(comment ? { comment } : {}),
      };
    });

  const rawRules = (state.rules ?? []).filter((r) => r && r.enabled !== false);
  const filterRules: UkiFilterRule[] = rawRules
    .filter((r) => r.action === 'pass' || r.action === 'accept' || r.action === 'block' || r.action === 'drop' || r.action === 'reject')
    .filter((r) => !r.protocol || ['tcp', 'udp', 'icmp', 'icmpv6'].includes(String(r.protocol).toLowerCase()))
    .slice(0, 200)
    .map((r) => {
      const action: 'accept' | 'drop' | 'reject' =
        r.action === 'pass' || r.action === 'accept' ? 'accept' : r.action === 'reject' ? 'reject' : 'drop';
      const parsedPort = r.destinationPort && /^\d+$/.test(String(r.destinationPort)) ? Number(r.destinationPort) : undefined;
      const comment = sanitizeComment(r.description);
      return {
        action,
        ...(r.protocol ? { proto: String(r.protocol).toLowerCase() as 'tcp' | 'udp' | 'icmp' | 'icmpv6' } : {}),
        ...(parsedPort && parsedPort >= 1 && parsedPort <= 65535 ? { dstPort: parsedPort } : {}),
        ...(comment ? { comment } : {}),
      };
    });

  const rawRoutes = hostedEdge?.routes || fleetNode?.routes || [];
  const routes = rawRoutes
    .filter((rt) => rt && rt.destination && rt.gateway)
    .map((rt) => ({
      destination: String(rt.destination),
      gateway: String(rt.gateway),
      ...(rt.device ? { device: String(rt.device) } : {}),
    }));

  const harvesterEnabled =
    state.threatHarvester?.enabled === true ||
    Boolean(hostedEdge?.plugins?.includes?.('ebpf-threat-harvester'));

  return UkiDesiredConfigSchema.parse({
    wanInterface,
    lanInterface,
    ...(routes.length > 0 ? { routes } : {}),
    firewall: {
      defaultForwardPolicy: 'drop',
      masquerade: true,
      allowLanToWan: true,
      portForwards,
      ...(filterRules.length > 0 ? { rules: filterRules } : {}),
    },
    harvester: {
      enabled: harvesterEnabled,
      maxBufferedEvents: 4096,
    },
    ...(options.confirmTimeoutSec !== undefined ? { confirmTimeoutSec: options.confirmTimeoutSec } : {}),
  });
}
