# Axonwall Deployment Architectures (`zeus` UKI Perimeter + Control Plane + Vault + K3s/Storage)

Axonwall separates the **untrusted WAN edge** from internal infrastructure using a zero-shell, `CONFIG_MODULES=n`, pure-Go PID 1 UEFI Unified Kernel Image (`zeus`) while running full NGFW configuration, identity, storage, and Kubernetes orchestration behind the perimeter.

| Dimension | Tier 1: Home-Lab All-in-One | Tier 2: Midrange Cluster | Tier 3: Production Data Center HA |
| :--- | :--- | :--- | :--- |
| **Perimeter UKI** | 1 virtual UKI (`zeus` VM, `10.11.5.3` / VIP `10.11.5.1`) | 1 virtual UKI (`zeus` VM on Host 1) | 2 bare-metal UKIs (`zeus-01` `.3` + `zeus-02` `.4`, VIP `.1`) |
| **Control Host(s)** | 1 host (`ichabod`, `10.11.5.2`) all-in-one | 1 dedicated control host (`ichabod`, `10.11.5.2`) | 2 HA masters (`10.11.5.11/.12`) sharing VIP `10.11.5.2` + `10.0.99.0/30` P2P sync |
| **Immutable Vault** | Local ZFS snapshots | 1 Vault Edition host (`vault-01`, `10.11.5.20:8333`) | 1 VLAN-isolated Vault (`10.11.30.20:8333`, Compliance 30d+ WORM) |
| **K3s & Storage** | Single-node ZFS + K3s on host | `3..N` Barebones K3s + Storage nodes (`10.11.5.31+`) | Multi-rack HA K3s control + NVMe-oF OpenEBS Mayastor & ZFS (`10.11.20.0/24`) |
| **Interactive Guide** | `axonwall.com/docs/deployment-guides/homelab-all-in-one` | `axonwall.com/docs/deployment-guides/midrange-cluster` | `axonwall.com/docs/deployment-guides/production-datacenter` |

---

## Tier 1: Home-Lab All-in-One (`ichabod` + virtual UKI `zeus`)

```mermaid
flowchart LR
  ISP["ISP / Fiber ONT"] -->|enp2s0 -> br-wan| ZEUS["zeus (VM 100 UKI)<br/>eth0: WAN DHCP<br/>eth1: 10.11.5.3 + VIP 10.11.5.1"]
  ZEUS -->|tap-edge-lan -> br-lan| ICH["ichabod (10.11.5.2)<br/>Hub :2966 mTLS | Keepalived<br/>DNS/DHCP | ZFS | K3s | VPN"]
  ZEUS -->|br-lan -> enp3s0| LAN["LAN Clients (10.11.5.0/24)"]
```

Key configuration points:
- `/etc/axonwall/interfaces.yaml`: `enp2s0` set to `role: wan-delegated`, `br-lan` set to `10.11.5.2/24` with `ipv4Gateway: 10.11.5.1`.
- `/etc/axonwall/virt.yaml`: `hostedEdge.hostname: zeus`, `edgeAddress: 10.11.5.1/24`, `edgeMgmtAddress: 10.11.5.3/24`, `hostAddress: 10.11.5.2/24`.
- `/etc/axonwall/ha.yaml`: `VI_LAN_EDGE_FAILOVER` with `trackHostedEdgeIp: 10.11.5.3` so `ichabod` holds `FAULT` while `zeus` is healthy and claims `10.11.5.1/24` only if `zeus` fails.

---

## Tier 2: Midrange Cluster (Control + vUKI + Vault + K3s/Storage Fleet)

```mermaid
flowchart TB
  ISP["ISP WAN"] --> ZEUS["Host 1: zeus vUKI (10.11.5.3 / VIP 10.11.5.1)<br/>+ ichabod Control (10.11.5.2, tainted K3s server)"]
  ZEUS --> SW["Core Managed Switch (10GbE / 2.5GbE)"]
  SW -->|TCP 8333 PutOnly| VAULT["Host 2: vault-01 (10.11.5.20)<br/>Vault Edition S3 Compliance 30d WORM"]
  SW --> K1["k3s-store-01 (10.11.5.31)"]
  SW --> K2["k3s-store-02 (10.11.5.32)"]
  SW --> KN["k3s-store-0N (10.11.5.3N)<br/>OpenZFS + OpenEBS Mayastor"]
```

- Host 1 (`ichabod` + `zeus`) runs control services and is tainted `CriticalAddonsOnly=true:NoSchedule` so user/application pods never compete with NGFW routing or DNS/DHCP.
- Host 2 (`vault-01`) runs **Axonwall Vault Edition** with `VAULT_DATA_DEVICE` ZFS pool and `COMPLIANCE` Object Lock (`403` on delete). Clients receive only `backup-writer` keys and `/etc/axonwall/certs/ca.crt`.
- Hosts `3..N` run **Barebones K3s + Storage Edition**, joining over WireGuard/Cilium mesh for OpenEBS `axonwall-zfs-local` and `axonwall-replicated-ha`.

---

## Tier 3: Production Data Center (4-Zone Full HA)

```mermaid
flowchart TB
  WAN["Upstream BGP / ISP Switch (VLAN 4000)"] --> Z1["zeus-01 (10.11.5.3 Active)<br/>Shared WAN MAC + VIP 10.11.5.1"]
  WAN --> Z2["zeus-02 (10.11.5.4 Standby)<br/>WAN Fenced on VLAN 4001 Sync"]
  Z1 <-->|VLAN 4001| Z2
  Z1 -->|wss://10.11.5.2:2966| M1["axonwall-master-01 (10.11.5.11)<br/>Hub VIP 10.11.5.2/24"]
  Z2 -->|wss://10.11.5.2:2966| M2["axonwall-master-02 (10.11.5.12)<br/>Hot Standby"]
  M1 <-->|eth3 10.0.99.1/30 <-> .2/30<br/>VRRP, conntrackd 3780, mTLS 9876, LDAPS, ZFS| M2
  M1 --> VAULT["VLAN 30: vault-01 (10.11.30.20:8333)<br/>TCP 8333 PutOnly / Restricted SSH"]
  M1 --> K3S["VLAN 20: k3s-cp-01..03 + k3s-store-01..0M<br/>HA Etcd + NVMe-oF Mayastor & ZFS"]
```

- **Perimeter HA**: Dual bare-metal `sku-x86-enterprise-10g-25g` UKIs (`zeus-01`, `zeus-02`) share one WAN MAC and one LAN gateway VIP (`10.11.5.1/24`), reconnecting to Hub VIP `wss://10.11.5.2:2966/ws/satellite` seamlessly across either Master failover.
- **Control Plane HA**: Two full Axonwall Masters sit behind `zeus` with **no WAN VLAN exposure**, replicating Keepalived VRRP, `conntrackd`, mTLS state/SQLite, Chrony, OpenLDAP `syncrepl`, Kea HA, and ZFS snapshots over a direct P2P `eth3` link (`10.0.99.1/30 <-> 10.0.99.2/30`).
- **Storage & Backups**: Dedicated `VLAN 30` enforces strict S3-only (`8333`) backup ingestion into `vault-01`, while `VLAN 20` isolates multi-rack K3s etcd quorum and NVMe-oF Mayastor storage replication.
