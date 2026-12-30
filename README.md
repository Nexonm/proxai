<p align="center">
  <img src="docs/assets/proxai-banner.svg" alt="Proxai — self-hosted proxy manager for macOS" width="960">
</p>

<h1 align="center">Proxai</h1>

<p align="center">
  Route selected apps through your own servers. Keep everything else on your normal connection.
</p>

<p align="center">
  <a href="https://github.com/Nexonm/proxai/releases/latest"><img alt="Version 0.3.1" src="docs/assets/version.svg"></a>
  <img alt="macOS 13+" src="docs/assets/platform.svg">
  <a href="LICENSE"><img alt="MIT License" src="docs/assets/license.svg"></a>
</p>

<p align="center">
  <a href="https://proxai.nexonm.space/en/">Download</a> · <a href="#quick-start">Quick start</a> · <a href="#features">Features</a> · <a href="#usage">Usage</a> · <a href="#development">Development</a> · <a href="CHANGELOG.md">Changelog</a> · <a href="README.ru.md">Русский</a>
</p>

> [!IMPORTANT]
> **macOS security:** Prebuilt packages are ad-hoc signed, not notarized. Verify the SHA-256 checksum, and decide whether to trust the app before allowing it in macOS. See [Apple’s instructions](https://support.apple.com/en-us/102445).

## Why Proxai?

Proxai manages SSH and AmneziaWG connections from the macOS menu bar. It provides local HTTP and SOCKS5 proxies for selected applications, keeping other traffic on your usual connection. You supply and administer your own Linux server; there is no hosted proxy service.

## Features

| Feature | What it does |
| --- | --- |
| Selective proxying | Built-in app launchers, local HTTP and SOCKS5 endpoints, and terminal integration. |
| SSH and AmneziaWG | Use SSH forwarding or an AmneziaWG-backed route when supported by the server and network. |
| Automatic routing | Choose reliability-first, fastest-first or your own route order; manually pin a route when needed. |
| Multiple servers | Select an exit server, add relays and compose multi-hop SSH routes. |
| Server setup | Guided SSH host-key verification and provisioning; if AWG setup fails, a working SSH route can still be saved. |
| Health and recovery | Connection checks, reconnect controls, status notifications and a service repair action. |
| Signed updates | Automatic checks; verified downloads and administrator-approved installation with service rollback. |
| macOS integration | Menu bar, Dock launchers, optional background service, English and Russian UI. |
| Local diagnostics | Inspect routes, status and logs; optional connection statistics are stored locally. |

## How it works

```mermaid
flowchart LR
    A[Selected apps / CLI] --> P[Local HTTP / SOCKS5 proxy]
    P --> S[SSH route]
    P --> W[AmneziaWG route]
    S --> R[Optional SSH relays]
    S --> E[Your exit server]
    R --> E
    W --> E
    E --> I[Destination]
    B[Other apps] -.-> D[Normal network connection]
```

The GUI and CLI control the same background service. Switching routes may interrupt existing connections. Proxai does not provide system-wide tunneling or a firewall-based kill switch; applications that ignore proxy settings may connect directly.

## Quick start

### Requirements

- macOS 13 or later. The prebuilt package is for Apple Silicon; Intel builds from source have not been tested end to end.
- For source builds only: Git, the Go version specified in [`go/go.mod`](go/go.mod), and Xcode command line tools for building from source.
- A Linux server that you own or administer, reachable over SSH, with a root or sudo-enabled account for initial setup. AWG requires Linux `amd64` or `arm64` and a reachable UDP port.

### 1. Get Proxai

Download the Apple Silicon ZIP from [the Proxai website](https://proxai.nexonm.space/en/) or [GitHub Releases](https://github.com/Nexonm/proxai/releases/latest), verify its SHA-256 checksum and extract it.

Alternatively, build from source:

```bash
git clone https://github.com/Nexonm/proxai.git
cd proxai/go
package_dir="$(mktemp -d)"
./gui-build.sh --package "$package_dir"
codesign --verify --deep --strict "$package_dir/Proxai.app"
```

`--package` creates an ad-hoc signed `Proxai.app` in the specified directory without installing or launching it. Ad-hoc signing does not verify the publisher.

### 2. Install the app

Copy `Proxai.app` into `/Applications` and open it. Confirm the launch in macOS if prompted. Choose **Install…** from the Proxai menu to set up the background service (requires administrator rights).

Before upgrading, back up your configuration and keys. If storage permissions are wrong after migrating to a new Mac, use **Settings → Advanced → Background service** to repair the service.


For releases with the update installer (0.3.0 and later), open **Settings → Software updates**. The first upgrade from 0.2.5 is manual. Later checks run at launch and every two days by default. Installation requires administrator approval. See [the update design and release guide](docs/auto-update.md).

### 3. Add a server and connect

1. Open **Servers → Add server…**. Enter the address, SSH port and initial administrative login for a server you control.
2. Compare the displayed host-key fingerprint with a trusted source before approving it. Proxai configures a dedicated tunnel key; the setup password is not saved.
3. Choose the server's role and complete the wizard. An exit server is required; relay servers are optional. If AWG is unavailable, SSH can still be used.
4. Open **Routes** and select Auto or a specific route. Check the connection status before opening apps through Proxai.

Server provisioning modifies SSH and AWG configuration on the server. Review the [setup script](go/internal/serversetup/server-setup.sh) for details.

## Usage

### macOS interface

| Area | Purpose |
| --- | --- |
| **Overview** | Current connection, status and recent events. |
| **Routes** | Switch between automatic and pinned routes, choose auto order and check routes. |
| **Servers** | Add, inspect and manage your own servers. |
| **Apps** | Open selected apps via the proxy, add Dock launchers or copy proxy settings. |
| **Settings** | Language, login behavior, notifications, service and CLI installation. |

### Command line

Install the command line tool from **Settings → Advanced → Command line tool**. It provides both `proxai` and the short alias `prx`.

```bash
prx status                 # Current route and connection status
prx routes                 # List configured routes
prx up                     # Connect using automatic routing
prx manual -list           # List routes available for manual selection
prx manual -s my-route     # Pin a configured route (replace my-route)
prx down                   # Stop proxying, keep the service running
prx logs -n 50             # Inspect recent logs
```

Run `prx help` for the full command list. To launch a supported app, use the **Apps** tab or `prx open <app>` (replace `<app>` with an ID from `prx apps`).

### Connect another application

Set one of these proxy endpoints in the application's own network settings:

| Protocol | Default local address |
| --- | --- |
| HTTP | `127.0.0.1:1090` |
| SOCKS5 | `127.0.0.1:1080` |

The **Apps → Manual setup** screen shows the actual addresses. To test the HTTP endpoint:

```bash
curl --proxy http://127.0.0.1:1090 https://example.com/
```

To set proxy environment variables in the current shell:

```bash
eval "$(prx env)"
```

Only programs that honor proxy settings or environment variables use these endpoints.

### Uninstall

Disable **Open the menu bar app at login** in Settings, then stop the proxy and uninstall the background service and command line tool from **Settings → Advanced** (or use `sudo prx service uninstall` followed by `sudo prx tool uninstall` if the CLI is installed). Quit Proxai and move the app to Trash. Remove any Dock launchers you created. Your routes and keys are separate from the app; back them up and keep them if you plan to reinstall. Removing the Mac app does not undo remote server provisioning.

## Troubleshooting

| Symptom | First check |
| --- | --- |
| SSH works, AWG does not | Check the UDP path and server readiness; use the working SSH route meanwhile. |
| No routes available | Make sure a reachable exit server has been configured. |
| Permission error after Mac migration | Open Settings and inspect the background service repair action. Never make keys or configuration world-writable. |
| An app is not using the proxy | Open it using its Proxai launcher or check its own proxy settings. |

Use the **Log** screen and `prx status` for diagnostics. Remove server addresses and other private details before sharing logs.

## Development

Proxai uses [Go](https://go.dev/) for its service, CLI and network transports, and [Wails](https://wails.io/) for the macOS UI (HTML, CSS and JavaScript).

| Path | Responsibility |
| --- | --- |
| [`go/cmd/clp`](go/cmd/clp) | CLI and macOS service lifecycle |
| [`go/cmd/clp-gui`](go/cmd/clp-gui) | Menu bar app and desktop UI |
| [`go/internal/proxy`](go/internal/proxy) | Routing, daemon, local API and config |
| [`go/internal/serversetup`](go/internal/serversetup) | SSH and remote provisioning |
| [`go/internal/awg`](go/internal/awg) / [`go/internal/awgserver`](go/internal/awgserver) | AmneziaWG transport |

Run local checks from `go/`:

```bash
go test ./...
go test -race ./...
node --experimental-vm-modules --test cmd/clp-gui/frontend-tests/*.test.mjs
python3 tests/gui-bundle-test.py
```

Node.js and Python 3 are needed for the latter two checks. External server and privileged migration tests require isolated environments. See the [development guide](go/README.md).

## Project status

- [Changelog](CHANGELOG.md) — changes by version.
- [Release checklist](docs/release-checklist.md) — remaining security, migration and publishing work.
- [Contributing guide](CONTRIBUTING.md) — how to submit changes.
- [Security policy](SECURITY.md) — how to report security issues privately.
- [Code of conduct](CODE_OF_CONDUCT.md) — community expectations.
- [Dependency license inventory](docs/dependency-licenses.md) — third-party license review.
- [Brand assets](docs/branding.md) — logo and visual identity.
- [Third-party notices](go/THIRD_PARTY_AWG_LICENSES.txt) — AmneziaWG-related dependency notices.

## License

Proxai is licensed under the [MIT License](LICENSE). Third-party components retain their own licenses.
