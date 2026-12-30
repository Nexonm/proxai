#!/bin/bash
# Privileged acceptance tests: ONLY run inside a freshly provisioned GitHub-hosted
# macOS runner. Usage: script NEW.app LEGACY.app|LEGACY.zip [root-test-binary]
set -euo pipefail
[[ ${PROXAI_VM_ACCEPTANCE:-} == isolated-github-runner && ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted && ${RUNNER_OS:-} == macOS && ${GITHUB_REPOSITORY:-} == Nexonm/proxai && $(uname -s) == Darwin && $(uname -m) == arm64 && $(id -u) != 0 && $(id -un) == runner ]] || { echo 'Refusing: must be a fresh authorized GitHub macOS arm64 runner' >&2; exit 64; }
case "${GITHUB_EVENT_NAME:-}:${GITHUB_REF:-}" in push:refs/heads/fix/secure-local-ipc|workflow_dispatch:refs/heads/fix/secure-local-ipc|push:refs/heads/test/proxai-vm-acceptance|workflow_dispatch:refs/heads/test/proxai-vm-acceptance) ;; *) echo 'Refusing: not the trusted test branch/event' >&2; exit 64;; esac
[[ $# -ge 2 && $# -le 3 && -n ${RUNNER_TEMP:-} && -d "$RUNNER_TEMP" ]] || { echo 'Usage: script NEW.app LEGACY.app|LEGACY.zip [root-test-binary]' >&2; exit 64; }
case "$RUNNER_TEMP" in /Users/runner/work/_temp|/Users/runner/work/_temp/*) ;; *) echo 'Unexpected runner temp location' >&2; exit 64;; esac
sudo -n true
label=com.nexonm.proxai
oldlabel=com.proxai
plist="/Library/LaunchDaemons/$label.plist"
oldplist="/Library/LaunchDaemons/$oldlabel.plist"
watchdog=/Library/LaunchDaemons/com.proxai.watchdog-py.plist
support='/Library/Application Support/proxai'
runtime=/private/var/db/proxai-runtime
legacyRuntime=/private/tmp/proxai
newApp=/Applications/Proxai-vm-new.app
oldApp=/Applications/Proxai-vm-legacy.app
oldUser=proxaiacceptold
newUser=proxaiacceptnew
orphanUser=proxaiacceptmissing
newSrc=$1
oldSrc=$2
rootTest=${3:-}
# Initial absence checks prevent cleanup from ever deleting existing user data.
for path in "$plist" "$oldplist" "$watchdog" "$support" "$runtime" "$legacyRuntime" "$newApp" "$oldApp" /Applications/Proxai.app /usr/local/bin/prx /usr/local/bin/proxai; do
  if sudo -n /bin/test -e "$path" || sudo -n /bin/test -L "$path"; then echo "Refusing: pre-existing $path" >&2; exit 64; fi
done
for job in "$label" "$oldlabel" com.proxai.watchdog-py; do
  if sudo -n launchctl print "system/$job" >/dev/null 2>&1; then echo "Refusing: live service $job" >&2; exit 64; fi
done
for account in "$oldUser" "$newUser" "$orphanUser"; do
  if id "$account" >/dev/null 2>&1 || sudo -n /bin/test -e "/Users/$account"; then echo "Refusing: existing account $account" >&2; exit 64; fi
done
work=$(mktemp -d "$RUNNER_TEMP/proxai-vm.XXXXXX")
chmod 0755 "$work"
cleanup() {
  rc=$?
  trap - EXIT
  set +e
  if ((rc != 0)); then
    echo 'FAILURE: diagnostic launchd state:'
    sudo -n launchctl print "system/$label" | head -70
    sudo -n launchctl print "system/$oldlabel" | head -70
    # Only the synthetic test log locations, no real configuration.
    sudo -n find "$runtime" -maxdepth 1 -name '*.log' -type f -print 2>/dev/null | while IFS= read -r f; do sudo -n tail -30 "$f"; done
    if [[ -f "$legacyRuntime/daemon.log" && ! -L "$legacyRuntime/daemon.log" ]]; then sudo -n tail -30 "$legacyRuntime/daemon.log"; fi
  fi
  sudo -n launchctl bootout "system/$label" >/dev/null 2>&1 || true
  sudo -n launchctl bootout "system/$oldlabel" >/dev/null 2>&1 || true
  sudo -n rm -f "$plist" "$oldplist"
  # All these paths were checked absent before commencing and were created here.
  sudo -n rm -rf "$support" "$runtime" "$legacyRuntime" "$newApp" "$oldApp"
  for account in "$oldUser" "$newUser"; do
    if id "$account" >/dev/null 2>&1; then sudo -n sysadminctl -deleteUser "$account" >/dev/null 2>&1 || true; fi
  done
  rm -rf "$work"
  exit "$rc"
}
trap cleanup EXIT
unset CLP_CONFIG CLP_RUNTIME_DIR CLP_KEY
fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "PASS: $*"; }
plist_field() { /usr/libexec/PlistBuddy -c "Print :$2" "$1"; }
# Never trust an app path outside the checked test install destinations after copy.
[[ -d "$newSrc" && ! -L "$newSrc" ]] || fail 'missing new app bundle'
if [[ "$oldSrc" == *.zip ]]; then
  legacySHA=$(shasum -a 256 "$oldSrc" | awk '{print $1}')
  echo "Legacy ZIP SHA256=$legacySHA"
  mkdir "$work/legacy"
  ditto -x -k "$oldSrc" "$work/legacy"
  oldSrc="$work/legacy/Proxai.app"
fi
[[ -d "$oldSrc" && ! -L "$oldSrc" ]] || fail 'missing legacy app bundle'
legacyVersion=$(plist_field "$oldSrc/Contents/Info.plist" CFBundleShortVersionString)
case "$legacyVersion" in 0.2.3)
    [[ ${legacySHA:-} == '85541c393fd90dce8bc0bdf79a05bdfe7aa5bd7b5f8103ba054adc5d4f82aecf' ]] || fail '0.2.3 ZIP hash does not match the authorized package'
    legacyKind='exact old 0.2.3 package';; 0.2.4) legacyKind='synthetic insecure 0.2.4 source baseline, NOT exact 0.2.3';; *) fail "Unexpected legacy version $legacyVersion";; esac
newVersion=$(plist_field "$newSrc/Contents/Info.plist" CFBundleShortVersionString)
codesign --verify --deep --strict "$newSrc"
codesign --verify --deep --strict "$oldSrc"
pass "ad-hoc bundle integrity verified for new $newVersion and $legacyKind"
# Gatekeeper assessment is report-only. An ad-hoc unsigned publisher is expected
# to be rejected; do not remove quarantine, disable Gatekeeper or claim GUI passed.
spctl --status || true
if spctl --assess --type execute --verbose=4 "$newSrc"; then echo 'Gatekeeper assessment: accepted in runner policy'; else echo 'Gatekeeper assessment: rejected under current policy (not notarized; public-download blocker)'; fi
sudo -n ditto "$newSrc" "$newApp"
sudo -n ditto "$oldSrc" "$oldApp"
sudo -n chown -R root:wheel "$newApp" "$oldApp"
sudo -n chmod -R a+rX "$newApp" "$oldApp"
codesign --verify --deep --strict "$newApp"
codesign --verify --deep --strict "$oldApp"
new="$newApp/Contents/MacOS/Proxai-service"
old="$oldApp/Contents/MacOS/Proxai-service"
# Nonadmin accounts on this ephemeral runner, no real passwords or keys.
for account in "$oldUser" "$newUser"; do
  if ! sudo -n /usr/sbin/sysadminctl -addUser "$account" -fullName "Proxai acceptance $account" -password "$(openssl rand -hex 24)" -home "/Users/$account" >"$work/sysadminctl-$account.log" 2>&1; then
    cat "$work/sysadminctl-$account.log" >&2; fail "sysadminctl failed for $account"
  fi
  id "$account" || { cat "$work/sysadminctl-$account.log" >&2; fail "account not created: $account"; }
  if id -Gn "$account" | tr ' ' '\n' | grep -qx admin; then fail "$account unexpectedly admin"; fi
  if ! sudo -n -u "$account" -H /bin/test -d "/Users/$account"; then
    sudo -n /usr/sbin/createhomedir -c -u "$account" || fail "createhomedir failed for $account"
  fi
  sudo -n -u "$account" -H /bin/test -d "/Users/$account" || fail "missing $account home"
done
oldUID=$(id -u "$oldUser"); newUID=$(id -u "$newUser")
[[ "$oldUID" != "$newUID" ]]
socket_for() { printf '%s/uid-%s/api.sock' "$runtime" "$(id -u "$1")"; }
job_pid() { sudo -n launchctl print "system/${1:-$label}" 2>/dev/null | awk '$1 == "pid" && $2 == "=" {print $3; exit}'; }
wait_status() {
  local sock=$1 actor=$2 want=$3 labelArg=${4:-$label} previousPid=${5:-} pid= body="$work/status.json" i expectedExe="$new" allowMissingVersion=false
  # The exact hash-verified 0.2.3 binary has no process.version in its status
  # schema. Pin the installed executable as well as launchd PID and kernel UID.
  if [[ "$sock" == "$legacyRuntime/api.sock" ]]; then
    expectedExe="$old"
    if [[ "$legacyVersion" == 0.2.3 && "$want" == 0.2.3 ]]; then allowMissingVersion=true; fi
  fi
  [[ $(plist_field "$plist" ProgramArguments:0) == "$expectedExe" ]] || fail "wrong service executable: expected $expectedExe"
  for ((i=0;i<60;i++)); do
    pid=$(job_pid "$labelArg" || true)
    if [[ "$pid" =~ ^[0-9]+$ && "$pid" != "$previousPid" ]] && curl --silent --fail --max-time 2 --unix-socket "$sock" 'http://x/status?probe=0' > "$body" 2>/dev/null; then
      if python3 - "$body" "$pid" "$actor" "$want" "$allowMissingVersion" <<'PY'
import json,sys
try:
    p=json.load(open(sys.argv[1])).get('process') or {}
    version_ok = p.get('version')==sys.argv[4] or (sys.argv[5]=='true' and 'version' not in p)
    assert p.get('pid')==int(sys.argv[2]) and p.get('user')==sys.argv[3] and version_ok and not p.get('storageError')
except (AssertionError,ValueError,TypeError): sys.exit(1)
PY
      then
        [[ $(ps -p "$pid" -o uid= | tr -d ' ') == "$(id -u "$actor")" ]] || fail "kernel UID mismatch for PID $pid"
        echo "$pid"; return 0
      fi
    fi
    sleep 1
  done
  if [[ -s "$body" ]]; then python3 - "$body" <<'PY2' >&2 || true
import json,sys
print('Last observed synthetic process:',json.load(open(sys.argv[1])).get('process'))
PY2
  fi
  fail "no healthy $labelArg ($actor/$want) on $sock"
}
assert_cli_status() {
  local cli=$1 actor=$2 pid=$3 want=$4 allowMissingVersion=false
  [[ $(plist_field "$plist" ProgramArguments:0) == "$cli" ]] || fail 'CLI expected daemon executable does not match launchd'
  if [[ "$cli" == "$old" && "$legacyVersion" == 0.2.3 && "$want" == 0.2.3 ]]; then allowMissingVersion=true; fi
  # status exits 1 when intentionally down; JSON must still identify the real daemon.
  sudo -n -u "$actor" -H "$cli" status -json > "$work/cli.json" || true
  python3 - "$work/cli.json" "$pid" "$want" "$allowMissingVersion" <<'PY'
import json,sys
p=json.load(open(sys.argv[1])).get('process') or {}
version_ok=p.get('version')==sys.argv[3] or (sys.argv[4]=='true' and 'version' not in p)
assert p.get('pid')==int(sys.argv[2]) and version_ok,p
PY
}
check_runtime_metadata() {
  local actor=$1 uid sock; uid=$(id -u "$actor"); sock=$(socket_for "$actor")
  [[ $(stat -f '%u:%Lp' "$runtime") == '0:755' ]] || fail 'runtime root not root-owned 0755'
  [[ $(stat -f '%u:%Lp' "$runtime/uid-$uid") == "$uid:755" ]] || fail 'runtime child wrong owner/perms'
  [[ -S "$sock" && $(stat -f '%u:%Lp' "$sock") == "$uid:666" ]] || fail 'socket wrong owner/perms'
  local logfile="$runtime/daemon-$uid.log"
  [[ -f "$logfile" && ! -L "$logfile" && $(stat -f '%u:%Lp' "$logfile") == "$uid:644" ]] || fail 'launchd log wrong owner/perms'
  [[ $(plist_field "$plist" ProgramArguments:0) == "$new" ]] || fail 'unexpected managed executable'
  [[ $(plist_field "$plist" StandardErrorPath) == "$logfile" ]] || fail 'launchd stderr not in protected parent'
}
checksum() {
  sudo -n shasum -a 256 "$support/routes.json" "$support/ssh/id_ed25519" "$support/ssh/id_ed25519.pub" "$support/ssh/awg/fixture.conf"
}
stop_service() { sudo -n launchctl bootout "system/$label"; for ((i=0;i<30;i++)); do if ! sudo -n launchctl print "system/$label" >/dev/null 2>&1; then return; fi; sleep 1; done; fail 'launchd still loaded'; }
if [[ -n "$rootTest" ]]; then
  sudo -n "$rootTest" -test.v -test.run '^TestRepairStorage'
  pass 'direct root-only migrated UID/ACL/link/rollback unit tests'
fi
# Phase 1: genuine clean install entrypoint, no user app/daemon or config exists.
sudo -n "$new" service -user "$oldUser" install
sock=$(socket_for "$oldUser")
pid=$(wait_status "$sock" "$oldUser" "$newVersion")
check_runtime_metadata "$oldUser"
assert_cli_status "$new" "$oldUser" "$pid" "$newVersion"
assert_cli_status "$new" "$newUser" "$pid" "$newVersion"
pass 'fresh install; both ordinary users see the same kernel-verified launchd PID'
# Cross-user attack surface: protected namespace, unprivileged writes rejected.
if sudo -n -u "$newUser" rm "$sock" 2>/dev/null; then fail 'ordinary user removed another user socket'; fi
if sudo -n -u "$newUser" ln -s /private/tmp/does-not-exist "$runtime/uid-$(id -u "$oldUser")/injected.sock" 2>/dev/null; then fail 'ordinary user inserted namespace entry'; fi
status=$(sudo -n -u "$newUser" curl -sS --max-time 3 --unix-socket "$sock" -X PUT -H 'Content-Type: application/json' --data '{}' -o /dev/null -w '%{http_code}' http://x/config)
[[ "$status" == 403 ]] || fail "regular user config write returned $status"
pass 'cross-user socket replacement blocked; unauthorized config mutation rejected'
# Create a non-empty synthetic route using only loopback, and public test key.
ssh-keygen -q -t ed25519 -N '' -C proxai-vm-fixture -f "$work/hostkey"
python3 - "$work/hostkey.pub" > "$work/routes.json" <<'PY'
import json,sys
pin=' '.join(open(sys.argv[1]).read().split()[:2])
json.dump({'version':1,'listen':{'socks':'127.0.0.1:41081','http':'127.0.0.1:41082'},'noProxy':['localhost','127.0.0.1','::1'],'servers':{'fixture':{'host':'127.0.0.1','port':1,'user':'fixture','hostKey':pin,'exitServer':True,'city':'Synthetic','country':'ZZ','expectedIp':'192.0.2.1'}},'routes':[{'name':'synthetic','aliases':[],'via':[]}]},sys.stdout)
PY
sudo -n curl -fsS --max-time 4 --unix-socket "$sock" -X POST http://x/down >/dev/null
sudo -n curl -fsS --max-time 4 --unix-socket "$sock" -X PUT -H 'Content-Type: application/json' --data-binary "@$work/routes.json" http://x/config >/dev/null
printf '# synthetic fixture only; no real key or endpoint\n' > "$work/fixture.conf"
sudo -n install -d -o "$oldUser" -g staff -m 0700 "$support/ssh/awg"
sudo -n install -m 0600 -o "$oldUser" -g staff "$work/fixture.conf" "$support/ssh/awg/fixture.conf"
checksum > "$work/original.sha"
pass 'fixture route/key saved via actual API; synthetic AWG file added'
# Fresh uninstall, retaining fixture storage. Remove only the new runtime created
# in this ephemeral runner to recreate the legacy environment faithfully.
sudo -n "$new" service uninstall
sudo -n rm -rf "$runtime"
[[ ! -e "$plist" ]] || fail 'uninstall left plist'
# Legacy installation uses exact old binary where available; no data from host.
sudo -n "$old" service -user "$oldUser" install
legacySock="$legacyRuntime/api.sock"
legacyPid=$(wait_status "$legacySock" "$oldUser" "$legacyVersion")
[[ -e "$legacySock" && $(stat -f '%Lp' "$legacyRuntime") == 777 ]] || fail 'legacy insecure directory not reproduced'
assert_cli_status "$old" "$newUser" "$legacyPid" "$legacyVersion"
# The new client cannot trust old insecure socket, and read-only status does not
# stop or replace a healthy old daemon before the operator chooses repair.
sudo -n -u "$newUser" -H "$new" status -json > "$work/new-before-repair.json" || true
python3 - "$work/new-before-repair.json" <<'PY'
import json,sys
assert json.load(open(sys.argv[1])).get('process') is None
PY
[[ $(job_pid) == "$legacyPid" ]] || fail 'new client replaced healthy old daemon without repair'
pass "legacy $legacyKind retained until explicit repair; new client refused old socket"
# Force a repair failure on an unsafe existing hardlink. Old daemon should be
# recoverable and data unchanged; old binary is intentionally in a separate path.
sudo -n ln "$support/ssh/id_ed25519" "$support/ssh/acceptance-link"
if sudo -n "$new" service -user "$oldUser" repair; then fail 'unsafe storage hardlink repair unexpectedly succeeded'; fi
legacyPid=$(wait_status "$legacySock" "$oldUser" "$legacyVersion")
checksum > "$work/rollback.sha"
cmp "$work/original.sha" "$work/rollback.sha"
sudo -n /bin/test -e "$support/ssh/acceptance-link" || fail 'repair removed preexisting link'
[[ $(sudo -n stat -f '%i' "$support/ssh/id_ed25519") == "$(sudo -n stat -f '%i' "$support/ssh/acceptance-link")" ]] || fail 'repair replaced preexisting hardlink'
sudo -n rm "$support/ssh/acceptance-link"
pass 'failed repair rejected hardlink without altering data; old service stayed/restored'
# Explicit operator repair: actual launchd service replacement, root-protected
# socket, new client trust, exact preserved old storage.
sudo -n "$new" service -user "$oldUser" repair
sock=$(socket_for "$oldUser")
pid=$(wait_status "$sock" "$oldUser" "$newVersion")
check_runtime_metadata "$oldUser"
assert_cli_status "$new" "$newUser" "$pid" "$newVersion"
checksum > "$work/after-upgrade.sha"
cmp "$work/original.sha" "$work/after-upgrade.sha"
pass "explicit $legacyKind to $newVersion upgrade; route/key/AWG bytes unchanged"
# Simulate Migration Assistant ownership + account-name drift using only fixture
# entries. Keep old UID as oldUser; obsolete plist UserName must be unresolvable.
stop_service
sudo -n /usr/libexec/PlistBuddy -c "Set :UserName $orphanUser" "$plist"
sudo -n /usr/libexec/PlistBuddy -c "Set :EnvironmentVariables:HOME /Users/$orphanUser" "$plist"
sudo -n chown -R "$oldUser":staff "$support"
sudo -n chmod 0555 "$support"
sudo -n chmod +a "$newUser deny delete" "$support/routes.json"
if sudo -n -u "$newUser" touch "$support/.routes-acceptance-denied" 2>/dev/null; then fail 'old ownership/ACL did not deny writes'; fi
sudo -n "$new" service -user "$newUser" repair
sock=$(socket_for "$newUser")
pid=$(wait_status "$sock" "$newUser" "$newVersion")
check_runtime_metadata "$newUser"
for path in "$support" "$support/routes.json" "$support/ssh" "$support/ssh/id_ed25519" "$support/ssh/id_ed25519.pub" "$support/ssh/awg" "$support/ssh/awg/fixture.conf"; do
  [[ $(sudo -n stat -f '%u' "$path") == "$newUID" ]] || fail "stale UID remained on $path"
done
if sudo -n ls -le "$support/routes.json" | grep -q 'deny delete'; then fail 'stale ACL remained'; fi
checksum > "$work/after-migration.sha"
cmp "$work/original.sha" "$work/after-migration.sha"
assert_cli_status "$new" "$oldUser" "$pid" "$newVersion"
# Exercise actual metadata-preserving atomic rename, not merely a chown check.
sudo -n curl -fsS --max-time 4 --unix-socket "$sock" -X POST http://x/down >/dev/null
sudo -n curl -fsS --max-time 4 --unix-socket "$sock" -X PUT -H 'Content-Type: application/json' --data-binary "@$work/routes.json" http://x/config >/dev/null
[[ $(sudo -n stat -f '%u:%Lp' "$support/routes.json") == "$newUID:644" ]] || fail 'atomic update changed owner/perms'
checksum > "$work/after-save.sha"
# Private key/profile must still have byte-identical hashes; routes may be
# canonically serialized by the API, verify their semantics after the save.
tail -3 "$work/original.sha" > "$work/keys-before.sha"; tail -3 "$work/after-save.sha" > "$work/keys-after.sha"
cmp "$work/keys-before.sha" "$work/keys-after.sha"
python3 - "$support/routes.json" <<'PY'
import json,sys
c=json.load(open(sys.argv[1])); assert c['servers']['fixture']['host']=='127.0.0.1' and c['routes'][0]['name']=='synthetic'
PY
pass 'stale UID/ACL repaired for renamed account; atomic route save works, keys unchanged'
# launchd restart approximates service persistence but is NOT full macOS reboot.
sudo -n launchctl kickstart -k "system/$label"
restartPid=$(wait_status "$sock" "$newUser" "$newVersion" "$label" "$pid")
[[ "$restartPid" != "$pid" ]] || fail 'no new launchd PID after kickstart'
checksum > "$work/after-restart.sha"
cmp "$work/after-save.sha" "$work/after-restart.sha"
assert_cli_status "$new" "$oldUser" "$restartPid" "$newVersion"
pass 'launchd process restart, same routes/key bytes and cross-user status'
# Normal uninstall entrypoint, no user routes removed; private runner is destroyed.
sudo -n "$new" service uninstall
[[ ! -e "$plist" ]] || fail 'service plist remains'
if sudo -n launchctl print "system/$label" >/dev/null 2>&1; then fail 'service still loaded'; fi
checksum > "$work/after-uninstall.sha"
cmp "$work/after-save.sha" "$work/after-uninstall.sha"
pass 'uninstall stops launchd service and retains routes/key/profile'
echo 'LIMITATIONS: no Finder launch or full Migration Assistant/reboot on headless GitHub runner. Gatekeeper assessment report-only. No live VPS. Legacy version reported above.'
