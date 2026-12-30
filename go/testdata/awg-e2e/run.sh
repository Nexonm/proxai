#!/bin/bash
# Disposable end-to-end test. Requires Docker Desktop, a signed-in Codex CLI,
# javac and the existing local HTTP exit proxy on 127.0.0.1:1090.
set -euo pipefail
cd "$(dirname "$0")/../.."
TEST_DIR=$(mktemp -d "${TMPDIR:-/tmp}/clp-awg-e2e.XXXXXX")
TEST_CONTAINER="clp-awg-e2e-$$"
cleanup() { docker rm -f "$TEST_CONTAINER" >/dev/null 2>&1 || true; rm -rf "$TEST_DIR"; }
trap cleanup EXIT
curl -fsS --max-time 10 --proxy http://127.0.0.1:1090 https://api.ipify.org >/dev/null
mkdir -p "$TEST_DIR/resources"
case "$(docker info --format '{{.Architecture}}')" in
  aarch64|arm64) TEST_ARCH=arm64 ;;
  x86_64|amd64) TEST_ARCH=amd64 ;;
  *) echo "Unsupported Docker architecture" >&2; exit 1 ;;
esac
CGO_ENABLED=0 GOOS=linux GOARCH="$TEST_ARCH" go build -trimpath -ldflags '-s -w' -o "$TEST_DIR/server" ./cmd/clp-awg-server
gzip -9 -c "$TEST_DIR/server" > "$TEST_DIR/resources/clp-awg-server-linux-$TEST_ARCH.gz"
docker build -q -t claude-proxy-awg-e2e ./testdata/awg-e2e >/dev/null
docker run -d --name "$TEST_CONTAINER" --privileged --cgroupns=host --tmpfs /run --tmpfs /run/lock -v /sys/fs/cgroup:/sys/fs/cgroup:rw -p 127.0.0.1:39222:22/tcp -p 127.0.0.1:39073:39073/udp claude-proxy-awg-e2e >/dev/null
for _ in $(seq 1 30); do
  if docker exec "$TEST_CONTAINER" systemctl is-active --quiet ssh; then break; fi
  sleep 1
done
docker exec "$TEST_CONTAINER" systemctl is-active --quiet ssh
docker exec -d "$TEST_CONTAINER" python3 /usr/local/lib/clp-test-redirect.py
docker exec "$TEST_CONTAINER" iptables -t nat -A OUTPUT -p tcp --dport 443 -j REDIRECT --to-ports 39102
CLP_AWG_GUI_E2E=1 CLP_AWG_REAL_SYSTEMD=1 CLP_AWG_CONTAINER="$TEST_CONTAINER" CLP_AWG_BINARY_DIR="$TEST_DIR/resources" go test ./cmd/clp-gui -run '^TestGUIProvisionAndCodexAWG$' -v -count=1 -timeout 8m
