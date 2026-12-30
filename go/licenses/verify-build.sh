#!/bin/bash
# Fail closed when a linked dependency, checksum, compiler version, or target
# changes without an updated license audit. Save Go's actual binary build info.
set -euo pipefail
binary="$1"
target="$2"
output="$3"
root="$(cd "$(dirname "$0")" && pwd)"

# Remove only the local binary path from the first line. Keep the toolchain,
# linked module checksums and compilation/VCS settings exactly as reported.
go version -m "$binary" | awk 'NR == 1 {print "toolchain\t" $NF; next} {print}' > "$output"

awk -F '\t' -v target="$target" '
function fail(message) {
    print "License audit failed (" target "): " message > "/dev/stderr"
    broken = 1
}
FNR == NR {
    if ($1 == "go-toolchain") toolchain = $2
    if ($1 == target) {
        expected[$2] = $3 FS $4
        expectedCount++
    }
    next
}
$1 == "toolchain" {
    if ($2 != toolchain) fail("unaudited Go toolchain " $2 "; expected " toolchain)
    toolchainSeen = 1
}
$2 == "path" { command = $3 }
$2 == "dep" {
    if (!($3 in expected) || expected[$3] != $4 FS $5)
        fail("unaudited linked module " $3 " " $4 " (version or checksum changed)")
    if ($3 in seen) fail("duplicate build-info module " $3)
    seen[$3] = 1
}
$2 == "=>" { fail("module replacements require a new license audit") }
$2 == "build" {
    equal = index($3, "=")
    if (equal > 0) setting[substr($3, 1, equal-1)] = substr($3, equal+1)
}
END {
    if (!toolchainSeen || !expectedCount) fail("missing build information or unknown target")
    for (module in expected) if (!(module in seen)) fail("audited module missing: " module)
    split(target, parts, "-")
    if (setting["GOOS"] != parts[1] || setting["GOARCH"] != parts[2])
        fail("unexpected target platform")
    if (parts[3] == "gui") {
        if (command != "proxai/cmd/clp-gui" || setting["-tags"] != "production" ||
            setting["CGO_ENABLED"] != "1") fail("unexpected GUI build settings")
    } else if (parts[3] == "service") {
        if (command != "proxai/cmd/clp" || setting["CGO_ENABLED"] != "1")
            fail("unexpected service build settings")
    } else if (parts[3] == "awg") {
        if (command != "proxai/cmd/clp-awg-server" || setting["CGO_ENABLED"] != "0")
            fail("unexpected AWG build settings")
    } else fail("unknown package type")
    if (setting["-trimpath"] != "true") fail("expected trimpath build")
    if (broken) exit 1
}' "$root/module-manifest.tsv" "$output"
