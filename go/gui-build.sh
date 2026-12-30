#!/bin/bash
# Builds "Proxai.app" with Proxai-gui and Proxai-service inside.
# Keeps the old executable paths as compatibility symlinks for launchd,
# existing command links and app launchers. Installs it to /Applications, shared by
# every user of this Mac, and restarts the
# service daemon so it runs the new build. Usage: gui-build.sh [install dir]
set -euo pipefail

cd "$(dirname "$0")"
VERSION="$(tr -d '[:space:]' < internal/version/VERSION)"
if [[ ! "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Invalid release version: $VERSION" >&2
  exit 1
fi
PACKAGE_ONLY=0
if [[ "${1:-}" == "--package" ]]; then
  PACKAGE_ONLY=1
  shift
  [[ $# == 1 ]] || { echo "Usage: gui-build.sh --package <output directory>" >&2; exit 2; }
fi
DEST="${1:-/Applications}"
APP="$DEST/Proxai.app"
# Package mode never launches or replaces an existing application, including
# the live app when accidentally passed /Applications.
if [[ "$PACKAGE_ONLY" == 1 && ( -e "$APP" || -L "$APP" ) ]]; then
  echo "Package destination already exists: $APP" >&2; exit 1
fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
OUT="$TMP/Proxai.app/Contents/MacOS"
mkdir -p "$OUT" "$TMP/Proxai.app/Contents/Resources"
AWG_RESOURCES="$TMP/Proxai.app/Contents/Resources"
cp cmd/clp-gui/icons/Proxai.icns "$AWG_RESOURCES/Proxai.icns"
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags "-s -w" -o "$TMP/clp-awg-server-$arch" ./cmd/clp-awg-server
  gzip -9 -c "$TMP/clp-awg-server-$arch" > "$AWG_RESOURCES/clp-awg-server-linux-$arch.gz"
done

export MACOSX_DEPLOYMENT_TARGET=13.0
CGO_ENABLED=1 go build -tags production -trimpath -ldflags "-s -w" -o "$OUT/Proxai-gui" ./cmd/clp-gui
go build -trimpath -o "$OUT/Proxai-service" ./cmd/clp
ln -s Proxai-gui "$OUT/clp-gui"
ln -s Proxai-service "$OUT/proxai"

cat > "$TMP/Proxai.app/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleName</key><string>Proxai-gui</string>
    <key>CFBundleDisplayName</key><string>Proxai-gui</string>
    <key>CFBundleIdentifier</key><string>com.nexonm.proxai.gui</string>
    <key>CFBundleExecutable</key><string>Proxai-gui</string>
    <key>CFBundleIconFile</key><string>Proxai.icns</string>
    <key>CFBundlePackageType</key><string>APPL</string>
    <key>CFBundleShortVersionString</key><string>$VERSION</string>
    <key>CFBundleVersion</key><string>$VERSION</string>
    <key>LSMinimumSystemVersion</key><string>13.0</string>
    <key>LSUIElement</key><true/>
    <key>NSHighResolutionCapable</key><true/>
</dict>
</plist>
EOF
# The extra executable is signed first, then the bundle seals it.
codesign --force --sign - "$OUT/Proxai-service"
codesign --force --sign - "$TMP/Proxai.app"

if [[ "$PACKAGE_ONLY" == 1 ]]; then
  mkdir -p "$DEST"
  mv "$TMP/Proxai.app" "$APP"
  echo "packaged (not installed or launched): $APP"
  exit 0
fi

# Quit this user's copy so the new one takes over the menu bar.
osascript -e 'tell application id "com.nexonm.proxai.gui" to quit' 2>/dev/null || true
osascript -e 'tell application id "com.proxai.gui" to quit' 2>/dev/null || true
if [ -e "$APP" ] && ! rm -rf "$APP" 2>/dev/null; then
  echo "the old app belongs to another user, removing it with sudo"
  sudo rm -rf "$APP"
fi
mv "$TMP/Proxai.app" "$APP"
echo "installed: $APP"

# launchd restarts the daemon right away, now from the new binary.
# Only when launchd holds the service: a daemon started by up would just stop.
if (launchctl print system/com.nexonm.proxai >/dev/null 2>&1 || launchctl print system/com.proxai >/dev/null 2>&1) && [ -S /tmp/proxai/api.sock ]; then
  curl -s --max-time 5 --unix-socket /tmp/proxai/api.sock -X POST http://x/quit >/dev/null || true
  echo "service daemon restarted on the new build"
fi

# LaunchServices may not know the new bundle yet right after the move (-600).
open "$APP" 2>/dev/null || { sleep 2; open "$APP"; }
