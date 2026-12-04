import { describe, it, expect } from 'vitest';
import { generateNetworkScenario } from '../src/simulator/host-generator';

describe('Dynamic Host & Scenario Generator', () => {
  it('generates a realistic network scenario with default options', () => {
    const { scan, threats } = generateNetworkScenario({ totalHosts: 15, threatCount: 2 });

    expect(scan).toBeDefined();
    expect(scan.hosts.length).toBe(15);
    expect(threats.length).toBe(2);

    // Gateway exists at .1
    const gateway = scan.hosts.find((h) => h.ipv4?.endsWith('.1'));
    expect(gateway).toBeDefined();
    expect(gateway?.customData?.isGateway).toBe(true);

    // Threat hosts have isMalicious flag
    const maliciousHosts = scan.hosts.filter((h) => h.customData?.isMalicious === true);
    expect(maliciousHosts.length).toBe(2);

    for (const m of maliciousHosts) {
      expect(m.customData?.threatInfo).toBeDefined();
      expect(m.customData?.threatInfo.threatType).toBeDefined();
      expect(m.ports.length).toBeGreaterThan(0);
      expect(m.customData?.threatInfo.detectionClues.length).toBeGreaterThan(0);
    }

    // Normal hosts have categories (phone, laptop, iot)
    const normalHosts = scan.hosts.filter((h) => h.customData?.isMalicious === false && !h.customData?.isGateway);
    expect(normalHosts.length).toBe(12);
    for (const nh of normalHosts) {
      expect(nh.status.state).toBe('up');
      expect(nh.primaryHostname).toBeDefined();
      expect(nh.addresses.length).toBeGreaterThanOrEqual(1);
    }
  });

  it('supports custom subnet and higher threat counts', () => {
    const { scan, threats } = generateNetworkScenario({
      subnet: '10.42.0.0/24',
      totalHosts: 25,
      threatCount: 4,
    });

    expect(scan.hosts.length).toBe(25);
    expect(threats.length).toBe(4);

    for (const h of scan.hosts) {
      expect(h.ipv4?.startsWith('10.42.0.')).toBe(true);
    }
  });

  it('reserves custom gatewayIp last octet and clamps threatCount when totalHosts <= 2', () => {
    const customGw = generateNetworkScenario({
      subnet: '10.99.0.0/24',
      gatewayIp: '10.99.0.254',
      totalHosts: 249,
      threatCount: 2,
    });
    const gwIps = customGw.scan.hosts.map((h) => h.ipv4);
    expect(customGw.scan.hosts.length).toBe(249);
    expect(new Set(gwIps).size).toBe(249);
    expect(gwIps.filter((ip) => ip === '10.99.0.254').length).toBe(1);

    const singleHost = generateNetworkScenario({ totalHosts: 1, threatCount: 4 });
    expect(singleHost.scan.hosts.length).toBe(1);
    expect(singleHost.threats.length).toBe(0);

    const twoHosts = generateNetworkScenario({ totalHosts: 2, threatCount: 5 });
    expect(twoHosts.scan.hosts.length).toBe(2);
    expect(twoHosts.threats.length).toBe(1);
  });
});
