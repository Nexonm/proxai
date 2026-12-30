# Proxai brand assets

The branching-route mark represents route selection and switching. Use the same mark in the app, website and documentation.

| Asset | Use |
| --- | --- |
| [`proxai-logo.svg`](assets/proxai-logo.svg) | Primary mark, white on blue |
| [`proxai-banner.svg`](assets/proxai-banner.svg) | GitHub README header |
| [`app.svg`](../go/cmd/clp-gui/icons/app.svg) / [`Proxai.icns`](../go/cmd/clp-gui/icons/Proxai.icns) | macOS application icon |
| [`go/cmd/clp-gui/icons/`](../go/cmd/clp-gui/icons/) | Monochrome macOS menu bar state icons |

Use blue `#0A5BC4` with a white mark, and charcoal or white for neutral surfaces. Preserve the mark’s proportions. Use monochrome template icons with a transparent background in the menu bar so macOS can tint them.

To regenerate native icons on macOS, run `python3 go/cmd/clp-gui/icons/generate.py` from the repository root. The script uses the system tools `sips` and `iconutil`.
