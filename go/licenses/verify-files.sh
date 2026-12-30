#!/bin/bash
# The exact upstream license files are byte-for-byte copies with audited hashes.
set -euo pipefail
root="$(cd "$(dirname "$0")" && pwd)"
while IFS=$'\t' read -r path origin digest; do
    case "$path" in
      \#*|"") continue ;;
    esac
    actual="$(/usr/bin/shasum -a 256 "$root/$path" | awk '{print $1}')"
    if [[ "$actual" != "$digest" ]]; then
        echo "License file is missing or differs from its upstream copy: $path" >&2
        exit 1
    fi
done < "$root/license-files.tsv"
test -s "$root/SOURCE-NOTICES.txt"
test -s "$root/NOTICE.txt"
