# Dependency licenses and binary-distribution inventory

The 0.2.5 release uses a target-specific inventory from `go list -deps`, including production GUI builds on macOS (with CGO), the macOS CLI/service (with CGO), and the Linux amd64 and arm64 embedded AWG server binaries (without CGO). Both macOS architectures were resolved for the inventory. The release builder verifies the actual linked module versions and checksums from each executable's `go version -m` metadata before packaging.

The complete original texts and copyright notices are in [go/licenses](../go/licenses/). The app includes the project MIT license at `Contents/Resources/LICENSE` and the same inventory and texts under `Contents/Resources/ThirdPartyLicenses/`, with actual build information under `BuildInfo/`. The prior [AWG notices](../go/THIRD_PARTY_AWG_LICENSES.txt) remain included for compatibility.

## Linked Go modules

| Module | License family | Target |
| --- | --- | --- |
| `github.com/MakeNowJust/heredoc/v2` | MIT | macOS GUI/service |
| `github.com/amnezia-vpn/amneziawg-go/v3` | MIT | All |
| `github.com/bropines/awg-wireproxy` | ISC | macOS GUI/service |
| `github.com/go-ini/ini` | Apache-2.0 | macOS GUI/service |
| `github.com/google/btree` | Apache-2.0 | All |
| `github.com/things-go/go-socks5` | MIT | macOS GUI/service |
| `github.com/wailsapp/wails/v3` | MIT; borrowed MIT/BSD sources | macOS GUI |
| `golang.org/x/crypto` | BSD-3-Clause, PATENTS | All |
| `golang.org/x/exp` | BSD-3-Clause, PATENTS | All |
| `golang.org/x/net` | BSD-3-Clause, PATENTS | All |
| `golang.org/x/sys` | BSD-3-Clause, PATENTS | All |
| `golang.org/x/term` | BSD-3-Clause, PATENTS | macOS service |
| `golang.org/x/time` | BSD-3-Clause, PATENTS | All |
| `gvisor.dev/gvisor` | Apache-2.0; some MIT/BSD files | All |

Versions and module hashes are in [module-manifest.tsv](../go/licenses/module-manifest.tsv). No GPL, LGPL, AGPL or other strong-copyleft license was found in the covered linked modules or their selected source notices. MIT/ISC/BSD require retaining their applicable copyright and permission/disclaimer notices. Apache-2.0 additionally requires preserving applicable attribution/NOTICE material and observing its patent conditions. No linked module required a separate corresponding-source offer in this audit. This does not grant rights to the Proxai application's own source independently of its owner's license.

Declared but unused modules for other platforms or build paths (`go-toast`, `coder/websocket`, `purego`, `go-ole`, `dbus`, `wintun`) are not linked by these builds and are not represented as distributed code.

## Included assets and additional notices

- Exact upstream module LICENSE, AUTHORS and PATENTS files are copied without edits. The [license-files.tsv](../go/licenses/license-files.tsv) inventory records file origins and SHA-256 checksums. The [source notices](../go/licenses/SOURCE-NOTICES.txt) preserve complete unique licensing/copyright comment blocks with their source paths, including gVisor's differently licensed code and Go's embedded third-party code (fiat-crypto, fdlibm, Cephes and Plan 9-derived code).
- Go 1.27.4's own license and patents, and the licenses/patents for the selected Go toolchain vendored `x/crypto`, `x/net`, `x/sys` and `x/text` sources, are included separately from the external modules.
- Wails' embedded debug runtime source map identifies its runtime code, with no external npm packages. The selected runtime inherits the notices for is-callable, nanoid and HTMX-derived utilities. Wails' RingQueue carries a separate MIT notice; ScreenManager credits Chromium, whose [original BSD license](https://chromium.googlesource.com/chromium/src/+/HEAD/LICENSE) is included. The app does not import fonts or libraries from a CDN. It uses macOS system fonts and project-authored icons, HTML, CSS and JavaScript. The bootstrap script loads an installed target application's own undici dependency, not a copy shipped by Proxai.
- The selected Go Unicode 17.0.0 data tables include the [Unicode License](https://www.unicode.org/license.txt) and the official UCD 17.0.0 notice. A [compiler-rt license](https://github.com/llvm/llvm-project/blob/llvmorg-21.1.0/compiler-rt/LICENSE.TXT) is included conservatively for possible native compiler runtime support code (LLVM exceptions and prior license terms). Apple's system SDK/frameworks are linked, not redistributed in the bundle; the actual Apple Clang and SDK versions are recorded at build time.
- The original WireProxy and AWG fork notices referenced in the awg-wireproxy source distribution are included alongside the exact pinned module license.
- When distributing one of the embedded Linux AWG executables separately, distribute the applicable license and notice material alongside it. The macOS package contains the full set for both server architectures.

## Maintaining the audit

On a dependency, Go toolchain, build-target, CGO, embedded asset or upstream license change, re-review the actual sources and update the audited manifest and exact notice material. Reproduce the import graphs in `go/`:

```sh
for arch in arm64 amd64; do
  CGO_ENABLED=1 GOOS=darwin GOARCH=$arch go list -deps -tags production -json ./cmd/clp-gui
  CGO_ENABLED=1 GOOS=darwin GOARCH=$arch go list -deps -json ./cmd/clp
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go list -deps -json ./cmd/clp-awg-server
done
```

Review included package files (including assembly, CGO, native headers and embedded assets), original license/notice files, source-level notices, generated/vendored materials and any upstream components cited in the source. Do not copy licenses for unused development dependencies merely because they appear in `go.mod`.

The package script runs `licenses/verify-files.sh` (original notice file hashes) and `licenses/verify-build.sh` (toolchain, actual linked module versions/checksums and build settings) for each packaged executable. A mismatch blocks the distribution build. The license audit and the technical/security release gate remain distinct.
