# Security policy

Proxai manages local proxy connections, SSH credentials and remote server setup. Security reports are welcome.

## Supported versions

Proxai is an independently maintained open-source project. Please report security issues affecting the latest [release](https://github.com/Nexonm/proxai/releases/latest) or main branch and include the affected version or commit.

## Reporting a vulnerability

Do not put vulnerability details, proof-of-concept secrets or working credentials in public issues or pull requests. If GitHub's private vulnerability reporting is enabled for this repository, use the [Security page](https://github.com/Nexonm/proxai/security). Otherwise, contact the maintainer privately through an existing trusted channel; a public issue asking for a private contact is acceptable if it contains no details of the vulnerability.

Include:

- A description of the affected component and impact.
- The version or commit, macOS version and relevant preconditions.
- Minimal reproduction steps using test fixtures or a system you control.
- Sanitized logs or a suggested fix, if available.

Please coordinate disclosure with the maintainer and avoid testing on systems you do not own or have permission to test. No bounty or response-time guarantee is implied.

## Safe operation

Proxai is designed for selective application proxying, not a system-wide kill switch. Do not expose local proxy or management endpoints to untrusted networks. Only install packages from a trusted source; current ad-hoc builds do not verify publisher identity.

See the [release checklist](docs/release-checklist.md) for outstanding work before public distribution. Never attach a real `routes.json`, SSH private key or AWG profile to a report.
