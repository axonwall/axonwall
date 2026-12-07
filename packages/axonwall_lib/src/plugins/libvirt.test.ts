import { describe, it, expect } from 'vitest';
import { DesiredStateSchema, VirtualMachineSchema } from '../schemas/index.js';
import { compileVmProcess, checkLibvirtMigrationEligibility } from '../compile/virt/index.js';
import {
  BUILTIN_PLUGINS,
  findPluginById,
  getPluginDependencies,
  isPluginEnabled,
  enablePluginWithDependencies,
  disablePluginWithDependents,
} from './index.js';

describe('Libvirt QEMU/KVM runtime extension plugin & schema', () => {
  it('registers libvirt as an opt-in extension depending on core-virt', () => {
    const manifest = BUILTIN_PLUGINS.find((p) => p.id === 'libvirt');
    expect(manifest).toBeDefined();
    expect(findPluginById('libvirt')).toEqual(manifest);
    expect(manifest?.category).toBe('extension');
    expect(manifest?.defaultEnabled).toBe(false);
    expect(manifest?.dependencies).toEqual(['core-virt']);
    expect(manifest?.privileges).toEqual(['virt.admin']);
    expect(manifest?.systemdUnits).toEqual(['libvirtd.socket', 'virtlogd.socket']);
    expect(manifest?.packages?.debian).toContain('libvirt-daemon-driver-qemu');
    expect(manifest?.packages?.arch).toEqual(['libvirt']);
    expect(manifest?.packages?.alpine).toContain('libvirt-daemon');
    expect(getPluginDependencies('libvirt')).toEqual(['core-virt']);
  });

  it('defaults to disabled and toggles cleanly via dependency helpers', () => {
    const fresh = DesiredStateSchema.parse({ plugins: [] });
    expect(isPluginEnabled('libvirt', null)).toBe(false);
    expect(isPluginEnabled('libvirt', fresh)).toBe(false);

    const enabled = enablePluginWithDependencies('libvirt', fresh);
    expect(enabled.autoEnabledDependencies).toContain('core-virt');
    expect(isPluginEnabled('libvirt', enabled.state)).toBe(true);
    expect(isPluginEnabled('core-virt', enabled.state)).toBe(true);

    const disabled = disablePluginWithDependents('libvirt', enabled.state);
    expect(isPluginEnabled('libvirt', disabled.state)).toBe(false);
  });

  it('defaults VM runtime to native and rejects libvirt runtime for Hosted Edge VM 100', () => {
    const nativeVm = VirtualMachineSchema.parse({
      vmid: 201,
      name: 'vm-default',
    });
    expect(nativeVm.runtime).toBe('native');

    const libvirtVm = VirtualMachineSchema.parse({
      vmid: 202,
      name: 'vm-libvirt',
      runtime: 'libvirt',
    });
    expect(libvirtVm.runtime).toBe('libvirt');

    const edgeRes = VirtualMachineSchema.safeParse({
      vmid: 100,
      name: 'axonwall-edge-ngfw',
      runtime: 'libvirt',
    });
    expect(edgeRes.success).toBe(false);
  });

  it('compileVmProcess emits runtime and refuses vmid 100 on libvirt runtime', () => {
    const libvirtVm = VirtualMachineSchema.parse({
      vmid: 301,
      name: 'compiled-lv',
      runtime: 'libvirt',
    });
    const compiled = compileVmProcess(libvirtVm);
    expect(compiled.runtime).toBe('libvirt');

    const nativeVm = VirtualMachineSchema.parse({
      vmid: 302,
      name: 'compiled-native',
    });
    expect(compileVmProcess(nativeVm).runtime).toBe('native');

    expect(() =>
      compileVmProcess({ ...nativeVm, vmid: 100, runtime: 'libvirt' }),
    ).toThrow(/VM 100/);
  });

  it('checkLibvirtMigrationEligibility blocks VM 100 and unsupported features, warns on OVMF/TPM', () => {
    const cleanVm = VirtualMachineSchema.parse({
      vmid: 305,
      name: 'clean-ovmf',
      bios: 'ovmf',
      tpm2: true,
    });
    const okRes = checkLibvirtMigrationEligibility(cleanVm, {
      targetRuntime: 'libvirt',
      libvirtPluginEnabled: true,
    });
    expect(okRes.eligible).toBe(true);
    expect(okRes.blockers).toEqual([]);
    expect(okRes.warnings.some((w) => w.includes('OVMF NVRAM'))).toBe(true);
    expect(okRes.warnings.some((w) => w.includes('TPM 2.0'))).toBe(true);

    const disabledPlugin = checkLibvirtMigrationEligibility(cleanVm, {
      targetRuntime: 'libvirt',
      libvirtPluginEnabled: false,
    });
    expect(disabledPlugin.eligible).toBe(false);
    expect(disabledPlugin.blockers.some((b) => b.includes('libvirt'))).toBe(true);

    const edgeVm = VirtualMachineSchema.parse({ vmid: 100, name: 'axonwall-edge-ngfw' });
    const edgeRes = checkLibvirtMigrationEligibility(edgeVm, {
      targetRuntime: 'libvirt',
      libvirtPluginEnabled: true,
    });
    expect(edgeRes.eligible).toBe(false);

    const unsupportedVm = VirtualMachineSchema.parse({
      vmid: 306,
      name: 'unsupported-vm',
      virtioFsShares: [{ tag: 's0', hostPath: '/mnt/tank/s0' }],
      pciPassthrough: ['0000:01:00.0'],
      usbPassthrough: ['1050:0407'],
      cloudInit: { user: 'axonadmin' },
    });
    const badRes = checkLibvirtMigrationEligibility(unsupportedVm, {
      targetRuntime: 'libvirt',
      libvirtPluginEnabled: true,
    });
    expect(badRes.eligible).toBe(false);
    expect(badRes.blockers.length).toBeGreaterThanOrEqual(4);

    const rollbackRes = checkLibvirtMigrationEligibility(
      { ...cleanVm, runtime: 'libvirt' },
      { targetRuntime: 'native', libvirtPluginEnabled: true },
    );
    expect(rollbackRes.eligible).toBe(true);
    expect(rollbackRes.warnings.some((w) => w.includes('OVMF NVRAM'))).toBe(true);
  });
});
