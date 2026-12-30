# Dependency licenses

The library licenses below are based on the license files for the exact module versions listed in `go/go.mod` for the 0.2.4 source snapshot. They are an inventory, not a replacement for the original license texts or an exhaustive binary-distribution audit.

| Module | License family |
| --- | --- |
| `github.com/wailsapp/wails/v3` | MIT |
| `github.com/amnezia-vpn/amneziawg-go/v3` | MIT |
| `github.com/bropines/awg-wireproxy` | ISC |
| `github.com/coder/websocket` | ISC |
| `github.com/ebitengine/purego` | Apache-2.0 |
| `github.com/go-ini/ini` | Apache-2.0 |
| `github.com/google/btree` | Apache-2.0 |
| `gvisor.dev/gvisor` | Apache-2.0 |
| `github.com/MakeNowJust/heredoc/v2` | MIT |
| `github.com/go-ole/go-ole` | MIT |
| `github.com/things-go/go-socks5` | MIT |
| `git.sr.ht/~jackmordaunt/go-toast/v2` | MIT or Unlicense |
| `github.com/godbus/dbus/v5` | BSD-style |
| `golang.org/x/crypto`, `/net`, `/sys`, `/term`, `/exp`, `/time` | BSD-style |
| `golang.zx2c4.com/wintun` | MIT-style |

The existing [AWG notices](../go/THIRD_PARTY_AWG_LICENSES.txt) preserve the texts for the two AWG dependencies. All upstream copyright and license requirements remain in effect, regardless of Proxai's own license.

Before distributing a binary or app bundle, resolve the actual linked dependency graph for each target, review additional notices and bundled assets, and include all required copyright, license and NOTICE files (including for embedded Linux AWG binaries). Recheck this inventory whenever dependencies change. This release gate is distinct from licensing the project's own source code.
