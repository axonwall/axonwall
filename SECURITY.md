# Security Policy

> **Maintainer action required before merging:** replace the placeholder
> contact below with a real security contact address (or enable GitHub's
> private vulnerability reporting for this repository and link it here).
> Until that is filled in, this file documents the intended process but
> reporters have no working channel — that is the gap audit finding D11
> reported. Do not ship a security appliance with a placeholder contact.

## Reporting a vulnerability

- **Contact (PLACEHOLDER — maintainer to fill in):**
  `security@[MAINTAINER: fill in the real security contact address]`
  or use GitHub's private vulnerability reporting on this repository
  once it is enabled.
- **Do not open a public issue** for a suspected vulnerability. Public
  issues are for ordinary bugs; a security report in a public issue
  discloses the flaw to everyone before a fix exists.
- **Include:** a description of the issue, the affected version or commit,
  steps to reproduce (or a minimal proof of concept), the impact you
  believe it has, and any suggested fix. Logs, screenshots and packet
  captures are welcome — please redact credentials and private keys first.

## What happens next

- We aim to acknowledge a report within 3 business days and to give a
  first assessment (confirmed / not a vulnerability / needs more
  information) within 10 business days.
- If confirmed, we will work on a fix, prepare a release, and coordinate
  a disclosure date with you before anything is published.
- We ask reporters not to disclose the issue publicly until a fix is
  available or until 90 days after the report, whichever comes first,
  unless we agree a different timeline together.

## Scope

In scope: the Axonwall firewall (daemon, controller, console, satellite,
web console, updater, ISO/Debian packaging) and this repository's CI and
release pipeline. Out of scope: third-party services Axonwall talks to,
and vulnerabilities that require physical access to a device you already
own (please still tell us — we want to know, even if it is out of scope).

## Safe harbor

We will not take legal action against anyone who reports a vulnerability
in good faith, follows this policy, does not access, modify or delete data
belonging to others, and does not disrupt Axonwall services or users while
investigating.
