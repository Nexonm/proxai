#!/usr/bin/env python3
"""Regenerate the menu templates and Finder icon on macOS, using sips/iconutil."""

from pathlib import Path
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parent

# The selected 02B mark: a straight track and a turnout, on a 48-unit grid.
TURNOUT = "M6 29h7c4 0 6-2 8-7l2-5c3-7 7-10 14-10h5v8h-4c-4 0-6 2-8 7l-3 7h15v8H6z"
BLUE = "#0a5bc4"
BLACK = "#000000"
WHITE = "#ffffff"


def svg(body, size=44, view="0 0 48 48"):
    return ('<svg xmlns="http://www.w3.org/2000/svg" '
            f'width="{size}" height="{size}" viewBox="{view}">\n'
            f'{body}\n</svg>\n')


def mark(fill=BLACK, extra=""):
    return f'<path fill="{fill}" d="{TURNOUT}" {extra}/>'


def png(source, dest):
    subprocess.run(["/usr/bin/sips", "-s", "format", "png", str(source),
                    "--out", str(dest)], check=True, stdout=subprocess.DEVNULL)


def main():
    outline = mark("none", 'stroke="#000000" stroke-width="2.7" stroke-linejoin="round"')
    # The upper-left corner is intentionally vacant: use this space for
    # state badges without removing portions of the basic brand silhouette.
    states = {
        "connected": mark(),
        "pinned": mark() + '\n<circle cx="10" cy="10" r="4.3" fill="#000000"/>',
        "alert": mark() + (
            '\n<path fill="#000000" fill-rule="evenodd" d="M10 3L19 19H1z '
            'M8.8 8.5h2.4v5.3H8.8z M8.8 15.2h2.4v2H8.8z"/>'
        ),
        "off": ('<defs><clipPath id="gap"><path d="M0 6L42 48H0z '
                'M6 0H48V42z"/></clipPath></defs>\n'
                f'<g clip-path="url(#gap)">{outline}</g>\n'
                '<path d="M5 5L43 43" fill="none" stroke="#000000" '
                'stroke-width="3.5" stroke-linecap="round"/>'),
        "reconnecting": (outline + '\n<path d="M6 29H42V37H6z" fill="#000000"/>'),
        "reconnecting2": outline,
    }
    for name, body in states.items():
        source = ROOT / f"{name}.svg"
        source.write_text(svg(body), encoding="utf-8")
        png(source, ROOT / f"{name}.png")

    app_mark = ('<rect x="4" y="4" width="40" height="40" rx="10" fill="' + BLUE + '"/>\n'
                '<g transform="translate(7.5 7.5) scale(.6875)">' + mark(WHITE) + '</g>')
    (ROOT / "app.svg").write_text(svg(app_mark, 1024), encoding="utf-8")
    # Render each native representation directly from vectors for crisp
    # small icons, instead of downsampling an already-rasterized master.
    with tempfile.TemporaryDirectory(prefix="proxai-icon-") as work:
        work = Path(work)
        iconset = work / "Proxai.iconset"
        iconset.mkdir()
        for pt in (16, 32, 128, 256, 512):
            for scale, suffix in ((1, ""), (2, "@2x")):
                source = work / "app.svg"
                source.write_text(svg(app_mark, pt * scale), encoding="utf-8")
                png(source, iconset / f"icon_{pt}x{pt}{suffix}.png")
        subprocess.run(["/usr/bin/iconutil", "-c", "icns", str(iconset),
                        "-o", str(ROOT / "Proxai.icns")], check=True)


if __name__ == "__main__":
    main()
