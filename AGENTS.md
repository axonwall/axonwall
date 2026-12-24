# Axonwall Agent Engineering Guide

**Axonwall** (`github.com/axonwall/axonwall`) is the pure-Go PID 1 dataplane binary and Zero-Shell UEFI UKI builder. The full host appliance OS (Web Console, K3s, OpenZFS, OpenLDAP, plugins, Helm charts, and visual **Axonwall Studio**) lives in **[EluvixOS (`github.com/Eluvixos/eluvixos`)](https://github.com/Eluvixos/eluvixos)**.

## Verification Commands

```bash
CGO_ENABLED=0 go test ./...
CGO_ENABLED=0 go test -tags threat_harvester ./...
CGO_ENABLED=0 go build -trimpath -o /tmp/axonwall . && rm -f /tmp/axonwall
(cd terraform-provider-axonwall && CGO_ENABLED=0 go test ./...)
bash -n packaging/edge-uki/build-edge-uki.sh
repospec verify
```

## Releases & `axonwall.com` Submodule

Always update and push the `axonwall.com/` git submodule whenever releasing a new tag (`vX.Y.Z`). Single source of truth: `axonwall.com/src/data/releases.json`.

<!-- repospec:start -->
## RepoSpec Immutable Specification Rules (axonwall)

1. **Immutable Spec Rule (Code Mode)**:
   - `SPEC.md`, `specs/`, `.specify/memory/constitution.md`, and `.spec-repo` are governed in a separate specification repository (`strategy: submodule`).
   - While working on code implementation, you MUST NOT edit, delete, chmod, or unlink specification files or symlinks, and you MUST NOT weaken worked input/output examples to make failing code pass.
2. **Vigil Self-Verification Rule**:
   - Check your implementation directly by running the program's real entrypoints against every **Worked Input/Output Example** in `SPEC.md` and `specs/*/spec.md`.
   - Keep functions cohesive and modular (`<= 80` lines) to prevent codebase erosion.
3. **Spec-First Escalation Workflow (Spec Kit + RepoSpec)**:
   - If a requirement is impossible, ambiguous, or needs to change, STOP coding and report the discrepancy.
   - To legitimately evolve the specification:
     1. Unlock Spec Mode: `repospec mode spec --branch spec/<feature>`
     2. Update the spec using Spec Kit: `/speckit.specify` -> `/speckit.clarify` -> `/speckit.plan`
     3. Validate & re-lock before coding: `repospec lint --strict && repospec mode code --commit -m "spec: <summary>"`
     4. Implement against the locked spec: `/speckit.implement`
<!-- repospec:end -->
