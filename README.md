# Axonwall — Pure-Go Zero-Shell UEFI UKI Firewall

**Axonwall** is a self-contained, pure-Go PID 1 firewall dataplane binary and Zero-Shell UEFI Unified Kernel Image (UKI) builder. It requires **zero Node.js, Python, shell, or loadable kernel modules**.

> **Looking for the full Ecosystem OS, Web Console, K3s, OpenZFS, OpenLDAP, and visual Axonwall Studio?**
> Visit **[EluvixOS (`eluvix.com`)](https://eluvix.com)** — [`github.com/Eluvixos/eluvixos`](https://github.com/Eluvixos/eluvixos) — the flagship sovereign appliance OS and compliant configurator for Axonwall Edge UKIs.

---

## Repository Layout

| Path | Description |
| --- | --- |
| `main.go`, `engine/` | Pure-Go static firewall binary (`CGO_ENABLED=0`): netlink `nftables`, WireGuard, VRRP, DHCP/RA, Cloud-Init, built-in Zero-Shell QEMU Guest Agent (`org.qemu.guest_agent.0`), companion supervisor, opt-in eBPF threat harvester (`-tags threat_harvester`), and OpenAPI v1 server (`/openapi.json`, `/api/v1/*`). |
| `packaging/edge-uki/` | Zero-Shell UEFI UKI builder (`build-edge-uki.sh`), kernel SKU profiles, `uki-manifest.json` custom binary & service bundler, Secure Boot signing (`sbsign`), and A/B `kexec_file_load` tooling. |
| `sdk/ts/` | Standalone TypeScript SDK (`@axonwall/uki-sdk`) with Zod schemas for `UkiDesiredConfig` and `UkiApiPathSchema`. |
| `terraform-provider-axonwall/` | Terraform provider for declarative Axonwall configuration. |
| `axonwall.com/` | Public website and MDX docs (`axonwall.com/docs`). |
| `.spec-repo/` | Tamper-locked RepoSpec specification repository (`axonwall/spec`). |

---

## Quick Start

### Build & Test the Standalone Go Binary

```bash
CGO_ENABLED=0 go test ./...
CGO_ENABLED=0 go test -tags threat_harvester ./...
CGO_ENABLED=0 go build -trimpath -o axonwall .
```

### Run Standalone with OpenAPI v1

```bash
./axonwall -standalone -api-listen 127.0.0.1:8443
```

Endpoints served over TLS 1.3 HTTPS (`-api-listen`) and outbound Hub WebSocket tunneling (`UKI_API_REQUEST`):
- `GET /openapi.json` — OpenAPI `3.1.0` contract
- `GET /api/v1/status`, `GET /api/v1/manifest`
- `GET/PUT /api/v1/config`, `POST /api/v1/config/compile`, `POST /api/v1/config/confirm`, `POST /api/v1/config/rollback`
- `/api/v1/nftables`, `/api/v1/firewall/{block,unblock}`, `/api/v1/interfaces`, `/api/v1/routes`, `/api/v1/wireguard`, `/api/v1/vrrp`, `/api/v1/ha/{promote,demote}`
- `/api/v1/companions`, `/api/v1/harvester`, `/api/v1/harvester/drain`, `/api/v1/diagnostics`, `/api/v1/repair`, `/api/v1/kexec`, `/api/v1/slot/commit`, `/api/v1/flows`

### Build a Custom UEFI UKI

```bash
./packaging/edge-uki/build-edge-uki.sh --manifest uki-manifest.json --with-plugin ebpf-threat-harvester
```

See [packaging/edge-uki/README.md](packaging/edge-uki/README.md) and [axonwall.com/docs](https://axonwall.com/docs/uki-api-and-custom-binaries) for custom binary & companion service recipes.

---

## Related Repositories

- **EluvixOS (Ecosystem OS & Axonwall Studio)**: <https://github.com/Eluvixos/eluvixos> ([`eluvix.com`](https://eluvix.com))
- **Eluvix AI Router**: <https://github.com/Eluvixos/router>
- **Axonwall Docs**: <https://github.com/axonwall/docs>
- **Axonwall Spec**: <https://github.com/axonwall/spec>

## License

GPL-2.0-or-later — see [LICENSE](LICENSE).
