# Proxai brand assets

Proxai uses a branching route symbol (turnout) to represent selecting and switching connections. The shape stays the same across the app, website and documentation.

| Asset | Use |
| --- | --- |
| [`proxai-logo.svg`](assets/proxai-logo.svg) | Primary mark, white on blue |
| [`proxai-banner.svg`](assets/proxai-banner.svg) | GitHub README header |
| [`app.svg`](../go/cmd/clp-gui/icons/app.svg) / [`Proxai.icns`](../go/cmd/clp-gui/icons/Proxai.icns) | macOS application icon |
| [`go/cmd/clp-gui/icons/`](../go/cmd/clp-gui/icons/) | Monochrome macOS menu bar state icons |

Use the blue `#0A5BC4` for the brand, white for the mark on blue, and charcoal or white for neutral surfaces. Preserve the mark’s proportions and clear space. For template menu bar icons, use a single opaque foreground with a transparent background so macOS can tint them. Connection-state indicators remain separate from the brand.

To regenerate native icons on macOS, run `python3 go/cmd/clp-gui/icons/generate.py` from the repository root. The script uses the system tools `sips` and `iconutil`.
