#!/bin/bash
# Real privileged updater acceptance. NEVER run on a developer Mac or on a
# self-hosted runner. The workflow below supplies the disposable CI guard.
set -euo pipefail
set +x
[[ ${PROXAI_UPDATE_ACCEPTANCE:-} == isolated-github-runner &&
   ${GITHUB_ACTIONS:-} == true &&
   ${RUNNER_ENVIRONMENT:-} == github-hosted &&
   ${RUNNER_OS:-} == macOS &&
   ${GITHUB_REPOSITORY:-} == Nexonm/proxai &&
   $(uname -s) == Darwin && $(uname -m) == arm64 &&
   $(id -u) != 0 && $(id -un) == runner ]] || {
    echo 'Refusing: only a fresh authorized GitHub-hosted macOS arm64 runner' >&2
    exit 64
}
case "${GITHUB_EVENT_NAME:-}:${GITHUB_REF:-}" in
    push:refs/heads/feat/auto-update|workflow_dispatch:refs/heads/feat/auto-update|push:refs/heads/test/proxai-update-acceptance|workflow_dispatch:refs/heads/test/proxai-update-acceptance) ;;
    *) echo 'Refusing: untrusted event/ref' >&2; exit 64 ;;
esac
[[ $# == 0 && -n ${RUNNER_TEMP:-} && -d "$RUNNER_TEMP" && -n ${GITHUB_WORKSPACE:-} ]] || exit 64
case "$RUNNER_TEMP" in
    /Users/runner/work/_temp|/Users/runner/work/_temp/*) ;;
    *) echo 'Refusing: unexpected runner temp location' >&2; exit 64 ;;
esac
repo=$(cd "$GITHUB_WORKSPACE" && pwd -P)
[[ -f "$repo/go/go.mod" && -f "$repo/go/internal/updater/production.go" ]] || exit 64
sudo -n true
# All privileged paths are fixed, initially absent, and exclusively created
# by this script. No "repair" or cleanup of pre-existing state is permitted.
label=com.nexonm.proxai
plist="/Library/LaunchDaemons/$label.plist"
oldplist=/Library/LaunchDaemons/com.proxai.plist
watchdog=/Library/LaunchDaemons/com.proxai.watchdog-py.plist
app=/Applications/Proxai.app
helper=/Library/PrivilegedHelperTools/com.nexonm.proxai.updater
runtime=/private/var/db/proxai-runtime
updateRoot=/private/var/db/proxai-update
support='/Library/Application Support/proxai'
actor=proxaiupdatefixture
cli="$app/Contents/MacOS/Proxai-service"
fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "PASS: $*"; }
for path in "$app" "$helper" "$runtime" "$updateRoot" "$support" "$plist" "$oldplist" "$watchdog" /private/tmp/proxai /usr/local/bin/prx /usr/local/bin/proxai; do
    if sudo -n /bin/test -e "$path" || sudo -n /bin/test -L "$path"; then
        echo "Refusing: pre-existing $path" >&2; exit 64
    fi
done
for job in "$label" com.proxai com.proxai.watchdog-py; do
    if sudo -n /bin/launchctl print "system/$job" >/dev/null 2>&1; then
        echo "Refusing: pre-existing service $job" >&2; exit 64
    fi
done
if id "$actor" >/dev/null 2>&1 || sudo -n /bin/test -e "/Users/$actor" || sudo -n /bin/test -L "/Users/$actor"; then
    echo 'Refusing: pre-existing fixture account' >&2; exit 64
fi
# The loopback-only fake SSH target must be unavailable. No real VPS or exit
# probe is used, even when testing the saved Auto mode.
if /usr/bin/nc -z -G 1 127.0.0.1 1 >/dev/null 2>&1; then
    echo 'Refusing: synthetic SSH port unexpectedly in use' >&2; exit 64
fi
work=$(mktemp -d "$RUNNER_TEMP/proxai-update.XXXXXX")
work=$(cd "$work" && pwd -P)
chmod 0700 "$work"
cleanup() {
    rc=$?
    trap - EXIT INT TERM
    set +e
    # Always erase the test-only signing key. Never print it or upload artifacts.
    /bin/rm -f "$work/fixture-signing.pem"
    if ((rc != 0)); then
        echo 'Synthetic service diagnostic:'
        sudo -n /bin/launchctl print "system/$label" 2>/dev/null | head -65
        if [[ -d "$runtime" && ! -L "$runtime" ]]; then
            sudo -n find "$runtime" -maxdepth 1 -type f -name 'daemon-*.log' -exec tail -25 {} \;
        fi
    fi
    sudo -n /bin/launchctl bootout "system/$label" >/dev/null 2>&1 || true
    for _ in {1..15}; do
        if ! sudo -n /bin/launchctl print "system/$label" >/dev/null 2>&1; then break; fi
        sleep 1
    done
    if sudo -n /bin/launchctl print "system/$label" >/dev/null 2>&1; then
        # The runner is disposable. Do not remove executable/config files
        # from a process that unexpectedly refused to stop.
        echo 'Cleanup could not stop the synthetic service; runner disposal required' >&2
        rc=1
    else
        sudo -n /bin/rm -f "$plist" "$helper"
        sudo -n /bin/rm -rf "$app" "$runtime" "$updateRoot" "$support"
        if id "$actor" >/dev/null 2>&1; then
            sudo -n /usr/sbin/sysadminctl -deleteUser "$actor" >/dev/null 2>&1 || rc=1
        fi
        if sudo -n /bin/test -e "/Users/$actor" || sudo -n /bin/test -L "/Users/$actor"; then
            sudo -n /bin/rm -rf "/Users/$actor"
        fi
        # Verify the exact paths that were absent at preflight are gone again.
        for path in "$app" "$helper" "$runtime" "$updateRoot" "$support" "$plist" "/Users/$actor"; do
            if sudo -n /bin/test -e "$path" || sudo -n /bin/test -L "$path"; then
                echo "Cleanup left fixture path $path" >&2; rc=1
            fi
        done
        if id "$actor" >/dev/null 2>&1; then rc=1; fi
    fi
    /bin/rm -rf "$work"
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
unset CLP_CONFIG CLP_RUNTIME_DIR CLP_KEY
export CLP_AWG_CODEX_E2E=0 CLP_AWG_DOCKER_E2E=0 CLP_AWG_GUI_E2E=0 MACOSX_DEPLOYMENT_TARGET=13.0
# A separate copy of the exact trusted source commit. The synthetic key
# NEVER replaces a constant in the repository checkout or a release artifact.
mkdir "$work/source"
git -C "$repo" archive HEAD | tar -xf - -C "$work/source"
src="$work/source/go"
cat > "$work/keygen.go" <<'GO'
package main
import (
    "crypto/ed25519"
    "crypto/rand"
    "crypto/x509"
    "encoding/base64"
    "encoding/pem"
    "fmt"
    "os"
)
func main(){
    pub,priv,err:=ed25519.GenerateKey(rand.Reader);if err!=nil{panic(err)}
    der,err:=x509.MarshalPKCS8PrivateKey(priv);if err!=nil{panic(err)}
    if err=os.WriteFile(os.Args[1],pem.EncodeToMemory(&pem.Block{Type:"PRIVATE KEY",Bytes:der}),0600);err!=nil{panic(err)}
    clear(priv);clear(der)
    fmt.Print(base64.StdEncoding.EncodeToString(pub))
}
GO
key="$work/fixture-signing.pem"
public=$(cd "$src" && GOTOOLCHAIN=local GOPROXY=off go run "$work/keygen.go" "$key")
python3 - "$src/internal/updater/production.go" "$public" <<'PY'
from pathlib import Path
import base64,re,sys
path=Path(sys.argv[1]);new=sys.argv[2]
assert len(base64.b64decode(new,validate=True))==32
text=path.read_text()
updated,count=re.subn(r'(base64\.StdEncoding\.DecodeString\(")[A-Za-z0-9+/=]+("\))',lambda m:m.group(1)+new+m.group(2),text)
assert count==1 and text!=updated, 'Pinned key literal missing or ambiguous'
path.write_text(updated)
PY
# App bundles must be real package-only builds with matching service and GUI
# versions. The rollback candidate is made from the second package later,
# without a third expensive build.
for release in 0.3.0 0.3.1; do
    printf '%s\n' "$release" > "$src/internal/version/VERSION"
    (cd "$src" && ./gui-build.sh --package "$work/build-$release")
    /usr/bin/codesign --verify --deep --strict "$work/build-$release/Proxai.app"
done
(cd "$src" && go build -trimpath -o "$work/release-sign" ./cmd/proxai-release-sign)
printf 'Synthetic CI acceptance release — not a public release.\n' > "$work/notes.txt"

plist_field() { /usr/libexec/PlistBuddy -c "Print :$2" "$1"; }
bundle_version() { plist_field "$1/Contents/Info.plist" CFBundleShortVersionString; }
package_release() {
    local bundle=$1 ver=$2 parent="$work/incoming/updates/releases/$2" archive
    mkdir -p "$parent"
    chmod 0700 "$parent"
    archive="$parent/Proxai-$ver-macOS-arm64.zip"
    /usr/bin/ditto -c -k --norsrc --keepParent "$bundle" "$archive"
    "$work/release-sign" -key "$key" -version "$ver" -arm64 "$archive" -min-macos 13.0 -notes "$work/notes.txt" -valid-days 1 -out "$parent/stable.json"
    chmod 0600 "$archive" "$parent/stable.json"
    # Confirm the real release-sign command has produced canonical metadata;
    # the helper verifies this signature independently from the pinned key.
    python3 - "$parent/stable.json" "$archive" "$ver" <<'PY'
from pathlib import Path
import base64,hashlib,json,sys
p,a,version=Path(sys.argv[1]),Path(sys.argv[2]),sys.argv[3]
m=json.loads(p.read_bytes())
assert len(base64.b64decode(m['signature'],validate=True))==64
m=json.loads(base64.b64decode(m['payload'],validate=True))
assert m['version']==version and m['channel']=='stable' and m['schema']==1
f=m['artifacts'][0]
assert len(m['artifacts'])==1 and f['arch']=='arm64'
assert f['url']==f'https://proxai.nexonm.space/updates/releases/{version}/Proxai-{version}-macOS-arm64.zip'
assert f['size']==a.stat().st_size and f['sha256']==hashlib.sha256(a.read_bytes()).hexdigest()
PY
}
oldFixture="$work/build-0.3.0/Proxai.app"
nextFixture="$work/build-0.3.1/Proxai.app"
[[ $(bundle_version "$oldFixture") == 0.3.0 && $(bundle_version "$nextFixture") == 0.3.1 ]]
package_release "$nextFixture" 0.3.1
nextInput="$work/incoming/updates/releases/0.3.1"
nextArchive="$nextInput/Proxai-0.3.1-macOS-arm64.zip"
nextManifest="$nextInput/stable.json"
# Force a post-swap version-health failure, not a bad signature or invalid
# archive. Keep the 0.3.1 service executable and change only the enclosing
# bundle's advertised version to 0.3.2 before re-signing with ad-hoc codesign.
mkdir "$work/bad-service"
rollbackFixture="$work/bad-service/Proxai.app"
/usr/bin/ditto "$nextFixture" "$rollbackFixture"
/usr/libexec/PlistBuddy -c 'Set :CFBundleShortVersionString 0.3.2' "$rollbackFixture/Contents/Info.plist"
/usr/libexec/PlistBuddy -c 'Set :CFBundleVersion 0.3.2' "$rollbackFixture/Contents/Info.plist"
/usr/bin/codesign --force --sign - "$rollbackFixture"
/usr/bin/codesign --verify --deep --strict "$rollbackFixture"
/usr/bin/cmp "$nextFixture/Contents/MacOS/Proxai-service" "$rollbackFixture/Contents/MacOS/Proxai-service"
package_release "$rollbackFixture" 0.3.2
rollbackInput="$work/incoming/updates/releases/0.3.2"
rollbackArchive="$rollbackInput/Proxai-0.3.2-macOS-arm64.zip"
rollbackManifest="$rollbackInput/stable.json"
# The private release signing key is not needed after generating these inputs.
# Destroy it before running any privileged helper action.
/bin/rm -f "$key"
pass 'real package-only bundles and offline canonical signed update fixtures prepared'

if ! sudo -n /usr/sbin/sysadminctl -addUser "$actor" -fullName 'Proxai updater CI fixture' -password "$(openssl rand -hex 24)" -home "/Users/$actor" >"$work/account.log" 2>&1; then
    fail 'unable to create synthetic account'
fi
id "$actor" >/dev/null || fail 'account not created'
if id -Gn "$actor" | tr ' ' '\n' | grep -qx admin; then fail 'fixture account is not ordinary'; fi
if ! sudo -n -u "$actor" -H /bin/test -d "/Users/$actor"; then
    sudo -n /usr/sbin/createhomedir -c -u "$actor"
fi
sudo -n -u "$actor" -H /bin/test -d "/Users/$actor"
uid=$(id -u "$actor")
sock="$runtime/uid-$uid/api.sock"
modeFile="$runtime/uid-$uid/mode"

job_pid() {
    sudo -n /bin/launchctl print "system/$label" 2>/dev/null | awk '$1 == "pid" && $2 == "=" {print $3; exit}'
}
wait_status() {
    local wantVersion=$1 wantMode=$2 previousPid=${3:-} pid i
    for ((i=0;i<60;i++)); do
        pid=$(job_pid || true)
        if [[ "$pid" =~ ^[0-9]+$ && "$pid" != "$previousPid" ]] &&
            curl --silent --fail --max-time 2 --unix-socket "$sock" 'http://x/status?probe=0' >"$work/status.json" 2>/dev/null; then
            if python3 - "$work/status.json" "$pid" "$actor" "$wantVersion" "$wantMode" <<'PY'
import json,sys
try:
    st=json.load(open(sys.argv[1]));p=st.get('process') or {}
    assert p.get('pid')==int(sys.argv[2]) and p.get('user')==sys.argv[3] and p.get('version')==sys.argv[4] and p.get('mode')==sys.argv[5]
    assert not p.get('storageError') and st.get('state')!='foreign'
    if sys.argv[5]=='down':assert st.get('state')=='stopped'
except (AssertionError,ValueError,TypeError):sys.exit(1)
PY
            then
                [[ $(ps -p "$pid" -o uid= | tr -d ' ') == "$uid" ]] || fail 'kernel UID changed'
                echo "$pid"; return 0
            fi
        fi
        sleep 1
    done
    fail "expected verified $wantVersion / mode=$wantMode launchd service"
}
assert_cli_status() {
    local want=$1 pid=$2 mode=$3
    # This production CLI obtains the installed service identity from the
    # protected plist/Unix peer. A down status legitimately exits nonzero.
    # Do NOT run the active/auto CLI probe here, which would try network
    # endpoints. For Auto we use the explicitly no-probe verified socket.
    [[ "$mode" == down ]] || return 0
    sudo -n -u "$actor" -H "$cli" status -json > "$work/cli.json" || true
    python3 - "$work/cli.json" "$want" "$pid" <<'PY'
import json,sys
p=json.load(open(sys.argv[1])).get('process') or {}
assert p.get('version')==sys.argv[2] and p.get('pid')==int(sys.argv[3]) and p.get('mode')=='down'
PY
}
snapshot_bundle() {
    python3 - "$app" <<'PY'
from pathlib import Path
import hashlib,json,os,stat,sys
r=Path(sys.argv[1]);a=[]
for p in sorted(r.rglob('*')):
    s=p.lstat();base=[p.relative_to(r).as_posix(),s.st_mode,s.st_uid,s.st_gid]
    if p.is_symlink():base.append(os.readlink(p))
    elif p.is_file():base.append(hashlib.sha256(p.read_bytes()).hexdigest())
    elif not p.is_dir():raise AssertionError('unexpected bundle file type')
    a.append(base)
print(json.dumps(a,separators=(',',':')))
PY
}
snapshot_storage() {
    sudo -n shasum -a 256 "$support/routes.json" "$support/ssh/id_ed25519" "$support/ssh/id_ed25519.pub" "$support/ssh/awg/fixture.conf" "$modeFile" "$plist"
    for path in "$support" "$support/routes.json" "$support/ssh" "$support/ssh/id_ed25519" "$support/ssh/id_ed25519.pub" "$support/ssh/awg" "$support/ssh/awg/fixture.conf" "$modeFile"; do
        sudo -n stat -f '%u:%g:%Lp %N' "$path"
    done
}
snapshot_helper() {
    sudo -n shasum -a 256 "$helper"
    stat -f '%u:%g:%Lp %N' "$helper"
}
assert_unchanged() {
    local ver=$1 mode=$2 pid=$3 bundleSnapshot=$4 storageSnapshot=$5 helperSnapshot=$6
    [[ $(bundle_version "$app") == "$ver" ]]
    [[ $(wait_status "$ver" "$mode") == "$pid" ]] || fail 'service unexpectedly restarted before swap'
    snapshot_bundle > "$work/check-bundle.json"
    snapshot_storage > "$work/check-storage.txt"
    cmp "$bundleSnapshot" "$work/check-bundle.json"
    cmp "$storageSnapshot" "$work/check-storage.txt"
    snapshot_helper > "$work/check-helper.txt"
    cmp "$helperSnapshot" "$work/check-helper.txt"
    /usr/bin/codesign --verify --deep --strict "$app"
}
run_rejected() {
    local name=$1 expected=$2 manifest=$3 archive=$4
    if sudo -n "$helper" update apply "$manifest" "$archive" >"$work/$name.log" 2>&1; then
        fail "$name unexpectedly accepted"
    fi
    grep -F "$expected" "$work/$name.log" >/dev/null || {
        cat "$work/$name.log" >&2
        fail "$name failed for an unexpected reason"
    }
}

# Fresh service + update helper, exactly the fixed production paths. No
# installation on the host outside this isolated GitHub macOS runner.
sudo -n /usr/bin/ditto "$oldFixture" "$app"
sudo -n /usr/sbin/chown -R root:wheel "$app"
sudo -n /bin/chmod -R a+rX "$app"
/usr/bin/codesign --verify --deep --strict "$app"
sudo -n "$cli" service -user "$actor" install
oldpid=$(wait_status 0.3.0 down)
sudo -n "$cli" update setup
[[ -f "$helper" && ! -L "$helper" && $(stat -f '%u:%Lp' "$helper") == '0:755' ]] || fail 'helper owner/mode'
/usr/bin/codesign --verify --strict "$helper"
/usr/bin/cmp "$cli" "$helper"

# Populate a real synthetic route config and local keys using the service's
# normal API. The only possible SSH endpoint is closed loopback port 1.
ssh-keygen -q -t ed25519 -N '' -C proxai-update-acceptance-fixture -f "$work/fixture-host"
python3 - "$work/fixture-host.pub" > "$work/routes.json" <<'PY'
import json,sys
pin=' '.join(open(sys.argv[1]).read().split()[:2])
json.dump({'version':1,'listen':{'socks':'127.0.0.1:41081','http':'127.0.0.1:41082'},'noProxy':['localhost','127.0.0.1','::1'],'servers':{'fixture':{'host':'127.0.0.1','port':1,'user':'fixture','hostKey':pin,'exitServer':True,'city':'Synthetic','country':'ZZ','expectedIp':'192.0.2.1'}},'routes':[{'name':'synthetic','aliases':[],'via':[]}]},sys.stdout)
PY
sudo -n curl -fsS --max-time 5 --unix-socket "$sock" -X POST http://x/down >/dev/null
sudo -n curl -fsS --max-time 5 --unix-socket "$sock" -X PUT -H 'Content-Type: application/json' --data-binary "@$work/routes.json" http://x/config >/dev/null
printf '# Synthetic fixture only; no real key or endpoint\n' > "$work/fixture.conf"
sudo -n install -d -o "$actor" -g staff -m 0700 "$support/ssh/awg"
sudo -n install -m 0600 -o "$actor" -g staff "$work/fixture.conf" "$support/ssh/awg/fixture.conf"
[[ $(sudo -n cat "$modeFile") == down ]]
snapshot_bundle > "$work/old-bundle.json"
snapshot_storage > "$work/old-storage.txt"
snapshot_helper > "$work/old-helper.txt"
assert_cli_status 0.3.0 "$oldpid" down
pass 'canonical 0.3.0 launchd service and ordinary account running in down mode; root helper installed'

# Unauthorized invocation must fail, even with valid signed local inputs.
if "$helper" update apply "$nextManifest" "$nextArchive" >"$work/nonroot.log" 2>&1; then fail 'nonroot helper accepted'; fi
grep -F 'administrator authorization is required' "$work/nonroot.log" >/dev/null
assert_unchanged 0.3.0 down "$oldpid" "$work/old-bundle.json" "$work/old-storage.txt" "$work/old-helper.txt"

# Invalid signature; mutate only signature bytes, preserve the original
# signed payload and legal envelope representation.
mkdir -m 0700 "$work/bad-signature"
python3 - "$nextManifest" "$work/bad-signature/stable.json" <<'PY'
from pathlib import Path
import base64,json,sys
p=Path(sys.argv[2]);m=json.loads(Path(sys.argv[1]).read_bytes());s=bytearray(base64.b64decode(m['signature']));s[0]^=1;m['signature']=base64.b64encode(s).decode();p.write_text(json.dumps(m,separators=(',',':')))
PY
chmod 0600 "$work/bad-signature/stable.json"
run_rejected bad-signature 'invalid manifest signature' "$work/bad-signature/stable.json" "$nextArchive"
assert_unchanged 0.3.0 down "$oldpid" "$work/old-bundle.json" "$work/old-storage.txt" "$work/old-helper.txt"
pass 'invalid Ed25519 signature rejected before application swap/service restart'

# Correctly signed metadata + same-length archive corruption must be caught
# by the helper's SHA-256 verification before extracting or swapping.
mkdir -m 0700 "$work/bad-hash"
badArchive="$work/bad-hash/Proxai-0.3.1-macOS-arm64.zip"
python3 - "$nextArchive" "$badArchive" <<'PY'
from pathlib import Path
import sys
a=bytearray(Path(sys.argv[1]).read_bytes());a[len(a)//2]^=1;Path(sys.argv[2]).write_bytes(a)
PY
chmod 0600 "$badArchive"
run_rejected bad-hash 'archive SHA-256 mismatch' "$nextManifest" "$badArchive"
assert_unchanged 0.3.0 down "$oldpid" "$work/old-bundle.json" "$work/old-storage.txt" "$work/old-helper.txt"
pass 'corrupted ZIP rejected before swap; old signed bundle, config/key hashes, daemon PID unchanged'

# Real successful update: verify that the launchd process was replaced but
# stayed the same ordinary account, retained exact service configuration and
# still reports down. After commit, the root helper must be refreshed from
# the verified 0.3.1 candidate, not from caller-controlled paths.
sudo -n "$helper" update apply "$nextManifest" "$nextArchive"
[[ $(bundle_version "$app") == 0.3.1 ]] || fail 'installed bundle did not update'
newpid=$(wait_status 0.3.1 down "$oldpid")
assert_cli_status 0.3.1 "$newpid" down
snapshot_storage > "$work/new-storage.txt"
cmp "$work/old-storage.txt" "$work/new-storage.txt"
[[ $(sudo -n cat "$modeFile") == down ]]
/usr/bin/codesign --verify --deep --strict "$app"
snapshot_bundle > "$work/new-bundle.json"
/usr/bin/cmp "$cli" "$helper"
/usr/bin/codesign --verify --strict "$helper"
snapshot_helper > "$work/new-helper.txt"
if cmp -s "$work/old-helper.txt" "$work/new-helper.txt"; then fail 'helper was not refreshed after successful commit'; fi
pass '0.3.0 → 0.3.1: signed app and helper installed; launchd PID changed; UID, config/keys, saved down and plist preserved'

# Exercise Auto persistence without any real connection. Up can report the
# expected initial localhost SSH refusal, but it adopts an Auto retry loop
# and saves the mode. Do not use any external exit/API probes.
curl --silent --show-error --max-time 8 --unix-socket "$sock" -X POST http://x/up >"$work/auto.log" || true
[[ $(wait_status 0.3.1 auto) == "$newpid" ]] || fail 'unexpected process change setting Auto mode'
[[ $(sudo -n cat "$modeFile") == auto ]] || fail 'Auto mode was not saved'
snapshot_storage > "$work/auto-storage.txt"
# Force a post-swap startup error: signed candidate advertises 0.3.2 but
# its actual service executable reports 0.3.1. The installer must start it,
# reject its wrong version and restore the old bundle and service.
run_rejected wrong-service-version 'expected version' "$rollbackManifest" "$rollbackArchive"
[[ $(bundle_version "$app") == 0.3.1 ]] || fail 'rollback did not restore old app version'
rollbackpid=$(wait_status 0.3.1 auto "$newpid")
[[ "$rollbackpid" != "$newpid" ]] || fail 'rollback did not restart service'
snapshot_bundle > "$work/rolled-back-bundle.json"
snapshot_storage > "$work/rolled-back-storage.txt"
cmp "$work/new-bundle.json" "$work/rolled-back-bundle.json"
cmp "$work/auto-storage.txt" "$work/rolled-back-storage.txt"
snapshot_helper > "$work/rolled-back-helper.txt"
cmp "$work/new-helper.txt" "$work/rolled-back-helper.txt"
/usr/bin/cmp "$cli" "$helper"
/usr/bin/codesign --verify --deep --strict "$app"
pass '0.3.2 signed but wrong embedded service version: rejected after swap; rollback restored byte-identical 0.3.1 bundle, verified UID/PID, config/keys, 0.3.1 helper and saved Auto'

# Return to idle before fixture teardown. Manual connected mode requires a
# live working tunnel and is intentionally not claimed by this offline test.
sudo -n curl -fsS --max-time 5 --unix-socket "$sock" -X POST http://x/down >/dev/null
wait_status 0.3.1 down >/dev/null
echo 'ALL PRIVILEGED UPDATE ACCEPTANCE CHECKS PASSED (isolated CI, no real VPS)'
