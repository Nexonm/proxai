#!/bin/sh
# Настройка сервера для Claude Proxy. Запускается от root (напрямую или через sudo),
# приложение передаёт его по SSH на stdin: `sudo -S -p '' sh -s -- <аргументы>`.
# Скрипт идемпотентный: повторный запуск приводит сервер к тому же состоянию.
#
# Аргументы:
#   setup  --pubkey "<ssh-ed25519 ...>" --role exit|relay [--exit-host H --exit-port P]
#          [--harden-fail2ban] [--harden-upgrades] [--wait-idle SECONDS]
#   revoke --pubkey "<ssh-ed25519 ...>"
#
# Открытые туннели скрипт не рвёт. Пользователь, ключ и правило sshd меняются без
# перезапуска sshd (reload не трогает открытые сессии). Установка пакетов (fail2ban,
# автообновления, curl) может перезапускать службы, поэтому идёт только когда через
# сервер никто не подключён: скрипт ждёт до --wait-idle секунд (по умолчанию 120),
# а если подключения так и не закрылись, пропускает установку с ::warn.
#
# Протокол вывода (приложение парсит построчно, остальные строки идут в лог как есть):
#   ::step <id> <текст>      начался шаг
#   ::ok   <id> [текст]      шаг прошёл
#   ::warn <id> <текст>      шаг прошёл с замечанием
#   ::fail <id> <текст>      шаг упал, скрипт завершается с кодом 1
#   ::fact <key> <value>     факт о сервере (os, public_ip, country, city, api_status, sessions)

set -u
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export LC_ALL=C

TUNNEL_USER=proxai
DROPIN=/etc/ssh/sshd_config.d/49-proxai.conf
OTHER_DROPIN=/etc/ssh/sshd_config.d/50-claude-proxy.conf
OTHER_CLP=0
STATE_DIR=/etc/ssh/proxai
AK=$STATE_DIR/authorized_keys
ACCOUNT_MARK=$STATE_DIR/account
LOCK=$STATE_DIR/lock
TXN= TARGET= CHANGED_KEY=0 CHANGED_CONF=0 CHANGED_DROPIN=0 CHANGED_MARK=0 COMMITTED=0 NEW_USER=0 LOCKED=0 FLOCKED=0 LEGACY=
MARK_BEGIN="# >>> proxai >>>"
MARK_END="# <<< proxai <<<"

# Строки протокола идут в дескриптор 3 (копия stdout), чтобы доходить до приложения
# и из шагов, чей вывод заглушён (pkg_install ... >/dev/null).
exec 3>&1
step() { CUR=$1; shift; echo "::step $CUR $*" >&3; }
ok()   { echo "::ok $CUR ${*:-}" >&3; }
warn() { echo "::warn $CUR $*" >&3; }
fail() { echo "::fail $CUR $*" >&3; exit 1; }
fact() { echo "::fact $1 $2" >&3; }
have() { command -v "$1" >/dev/null 2>&1; }

ACTION=${1:-}; [ $# -gt 0 ] && shift
PUBKEY= ROLE= EXIT_HOST= EXIT_PORT=22 F2B=0 UPGRADES=0 WAIT_IDLE=120
while [ $# -gt 0 ]; do
  case $1 in --pubkey|--role|--exit-host|--exit-port|--wait-idle) [ $# -ge 2 ] || { CUR=args; fail "нет значения аргумента $1"; } ;; esac
  case $1 in
    --pubkey) PUBKEY=$2; shift 2 ;;
    --role) ROLE=$2; shift 2 ;;
    --exit-host) EXIT_HOST=$2; shift 2 ;;
    --exit-port) EXIT_PORT=$2; shift 2 ;;
    --harden-fail2ban) F2B=1; shift ;;
    --harden-upgrades) UPGRADES=1; shift ;;
    --wait-idle) WAIT_IDLE=$2; shift 2 ;;
    *) CUR=args; fail "неизвестный аргумент $1" ;;
  esac
done

CUR=args
case $ACTION in setup|revoke) ;; *) fail "первый аргумент: setup или revoke" ;; esac
case $PUBKEY in *'
'*|*"$(printf '\r')"*) fail "ключ должен занимать одну строку" ;; esac
KEY_BODY=$(printf '%s\n' "$PUBKEY" | awk '$1 == "ssh-ed25519" && $2 ~ /^[A-Za-z0-9+\/]+$/ && length($2)==68 {print $2}')
[ -n "$KEY_BODY" ] || fail "нужен корректный ключ ssh-ed25519"
KEY_LINE="restrict,port-forwarding ssh-ed25519 $KEY_BODY"
case $WAIT_IDLE in ''|*[!0-9]*) fail "--wait-idle: нужно число секунд" ;; esac
[ "$WAIT_IDLE" -le 3600 ] 2>/dev/null || fail "--wait-idle: не больше 3600 секунд"
case $EXIT_HOST in -*|*[!A-Za-z0-9.:-]*) fail "неверный адрес выходного сервера" ;; esac
case $EXIT_PORT in ''|*[!0-9]*) fail "неверный порт выходного сервера" ;; esac
[ "$EXIT_PORT" -ge 1 ] 2>/dev/null && [ "$EXIT_PORT" -le 65535 ] || fail "неверный порт выходного сервера"
[ "$(id -u)" = 0 ] || fail "скрипт должен работать от root"

# Only root may modify the directories we use. Never follow a symlink.
secure_path() {
  [ ! -L "$1" ] || return 1
  [ "$(stat -c %u "$1" 2>/dev/null)" = 0 ] || return 1
  mode=$(stat -c %a "$1" 2>/dev/null) || return 1
  case $mode in *[2367][0-7]|*[2367]) return 1 ;; esac
}
secure_dir() { [ -d "$1" ] && secure_path "$1"; }
secure_file() { [ -f "$1" ] && secure_path "$1" && [ "$(stat -c %h "$1")" = 1 ]; }
exists() { [ -e "$1" ] || [ -L "$1" ]; }

reload_sshd() {
  systemctl reload ssh 2>/dev/null || systemctl reload sshd 2>/dev/null \
    || rc-service sshd reload 2>/dev/null \
    || kill -HUP "$(cat /run/sshd.pid /var/run/sshd.pid 2>/dev/null | head -n1)" 2>/dev/null
}
restore_file() {
  if [ -f "$2" ]; then mv -f "$2" "$1"; else rm -f "$1"; fi
}
cleanup() {
  status=$?
  recovery_failed=0
  trap - EXIT HUP INT TERM
  if [ "$COMMITTED" = 0 ] && [ -n "$TXN" ]; then
    if [ "$CHANGED_CONF" = 1 ] || [ "$CHANGED_DROPIN" = 1 ]; then
      restored=1
      if [ "$CHANGED_CONF" = 1 ]; then restore_file "$TARGET" "$TXN/config.old" || restored=0; fi
      if [ "$CHANGED_DROPIN" = 1 ]; then restore_file "$DROPIN" "$TXN/dropin.old" || restored=0; fi
      if [ "$restored" != 1 ] || ! "$SSHD" -t || ! reload_sshd; then recovery_failed=1; warn "не удалось восстановить конфигурацию SSH: требуется ручная проверка"; fi
    fi
    if [ "$CHANGED_KEY" = 1 ]; then
      if [ -n "$LEGACY" ] && [ "$recovery_failed" = 1 ]; then
        # sshd may still have the migrated config in memory. Keep precisely the
        # legacy peers in the root file as well as the untouched old home file;
        # do not accidentally revoke them or retain a newly requested key.
        if cp "$TXN/legacy.keys" "$TXN/key.recovery" && chmod 644 "$TXN/key.recovery" && mv -f "$TXN/key.recovery" "$AK"; then
          warn "сохранены исходные ключи в обоих расположениях до восстановления SSH; требуется ручная проверка"
        else warn "не удалось восстановить исходные ключи в новом расположении; требуется ручная проверка"; fi
      else
        restore_file "$AK" "$TXN/key.old" || { recovery_failed=1; warn "не удалось восстановить файл ключей: требуется ручная проверка"; }
      fi
    fi
    if [ "$CHANGED_MARK" = 1 ]; then
      restore_file "$ACCOUNT_MARK" "$TXN/account.old" || { recovery_failed=1; warn "не удалось восстановить маркер учётки"; }
    fi
    if [ "$NEW_USER" = 1 ]; then
      # Remove only an account made by this operation; never an existing account.
      # Do not forcibly terminate a session if userdel refuses. Retain the marker for diagnosis.
      removed=0
      if have userdel; then userdel "$TUNNEL_USER" && removed=1;
      elif have deluser; then deluser "$TUNNEL_USER" && removed=1; fi
      if [ "$removed" = 1 ]; then rm -f "$ACCOUNT_MARK" || recovery_failed=1;
      else recovery_failed=1; warn "не удалось удалить новую учётку; требуется проверка частичной установки"; fi
    fi
  fi
  if [ "$recovery_failed" = 1 ]; then
    warn "сохранено состояние отката: $TXN"
  else
    [ -z "$TXN" ] || rm -rf "$TXN"
  fi
  if [ "$FLOCKED" = 1 ]; then
    # The lock is on an open-file description. Explicit unlock also releases
    # any copy inherited by a privileged helper after its parent exits.
    flock -u 9 || warn "не удалось явно снять блокировку SSH"
    exec 9>&-
  fi
  [ "$LOCKED" = 0 ] || rmdir "$LOCK"
  exit "$status"
}
prepare_state() {
  step preflight "Проверяю состояние SSH"
  secure_dir /etc && secure_dir /etc/ssh || fail "небезопасный каталог /etc/ssh"
  # Classify legacy/unmanaged accounts before creating the new state directory.
  if id "$TUNNEL_USER" >/dev/null 2>&1 && { ! exists "$STATE_DIR" || ! exists "$ACCOUNT_MARK"; }; then check_managed_account; fi
  if ! exists "$STATE_DIR"; then mkdir -m 755 "$STATE_DIR" || fail "не удалось создать состояние"; fi
  secure_dir "$STATE_DIR" || fail "небезопасное состояние proxai"
  trap cleanup EXIT
  trap 'exit 1' HUP INT TERM
  if have flock; then
    # Keep descriptor open for the transaction; lock file is root-owned.
    if exists "$LOCK"; then secure_file "$LOCK" || fail "небезопасная блокировка"; fi
    exec 9>"$LOCK" || fail "не удалось открыть блокировку"
    flock -n 9 || fail "другая операция proxai уже выполняется"
    FLOCKED=1
  else
    mkdir -m 700 "$LOCK" || fail "другая операция proxai выполняется; после аварии проверьте состояние блокировки"
    LOCKED=1
  fi
  for pending in "$STATE_DIR"/.txn.*; do
    if exists "$pending"; then fail "найдена незавершённая операция $pending; проверьте состояние SSH перед повтором"; fi
  done
  TXN=$(mktemp -d "$STATE_DIR/.txn.XXXXXX") || fail "не удалось создать временный каталог"
  chmod 700 "$TXN" || fail "не удалось защитить временный каталог"
  printf 'ssh-ed25519 %s\n' "$KEY_BODY" > "$TXN/public_key" || fail "не удалось проверить ключ"
  ssh-keygen -l -f "$TXN/public_key" >/dev/null 2>&1 || fail "невалидный ключ ssh-ed25519"
  if exists "$AK"; then secure_file "$AK" || fail "небезопасный файл ключей"; fi
  if exists "$ACCOUNT_MARK"; then secure_file "$ACCOUNT_MARK" || fail "небезопасный маркер учётки"; fi
  ok
}

# Only this precise legacy block was emitted by the previous installer.
legacy_block() {
  printf '%s\n' "$MARK_BEGIN
Match User $TUNNEL_USER
    AllowTcpForwarding yes
    PermitTTY no
    X11Forwarding no
    AllowAgentForwarding no
    PermitTunnel no
    ClientAliveInterval 30
    ClientAliveCountMax 3
Match all
$MARK_END"
}
# The previous, separate Claude Proxy installation may coexist. Only its
# exact historical rule for the distinct account is accepted. Never edit it.
other_legacy_block() {
  printf '%s\n' '# >>> claude-proxy >>>
Match User claude-proxy
    AllowTcpForwarding yes
    PermitTTY no
    X11Forwarding no
    AllowAgentForwarding no
    PermitTunnel no
    ClientAliveInterval 30
    ClientAliveCountMax 3
Match all
# <<< claude-proxy <<<'
}
legacy_main_block() {
  awk -v begin="$MARK_BEGIN" -v end="$MARK_END" '
    $0==begin {if (seen++) exit 2; inside=1}
    inside {print}
    $0==end {if (!inside) exit 2; inside=0}
    END {if (inside || seen!=1) exit 2}
  ' /etc/ssh/sshd_config
}
marker_uid() { sed -n '1p' "$ACCOUNT_MARK"; }
marker_home() {
  recorded=$(sed -n '2p' "$ACCOUNT_MARK") || return 1
  printf '%s\n' "${recorded:-$STATE_DIR/home}"
}
check_account_groups() {
  groups=$(id -G "$TUNNEL_USER") || fail "не удалось проверить группы выделенной учётки"
  case $groups in ''|*[!0-9]*) fail "неожиданные дополнительные группы выделенной учётки" ;; esac
  [ "$groups" -gt 0 ] || fail "выделенная учётка входит в привилегированную группу"
  group=$(id -gn "$TUNNEL_USER") || fail "не удалось проверить основную группу"
  case $group in proxai|nogroup) ;; *) fail "неожиданная основная группа выделенной учётки" ;; esac
}
check_managed_account() {
  LEGACY=
  if exists "$DROPIN"; then
    secure_dir /etc/ssh/sshd_config.d && secure_file "$DROPIN" || fail "небезопасный путь к конфигурации старой версии"
  fi
  if ! id "$TUNNEL_USER" >/dev/null 2>&1; then return; fi
  if exists "$ACCOUNT_MARK"; then
    secure_dir "$STATE_DIR" && secure_file "$ACCOUNT_MARK" || fail "небезопасный маркер учётки"
    [ "$(marker_uid)" = "$(id -u "$TUNNEL_USER")" ] || fail "не совпадает UID управляемой учётки"
    check_account_groups
    return
  fi
  secure_file /etc/ssh/sshd_config || fail "небезопасный sshd_config"
  if exists "$DROPIN" && [ "$(cat "$DROPIN")" = "$(legacy_block)" ] &&
      ! grep -Fxq "$MARK_BEGIN" /etc/ssh/sshd_config &&
      grep -Eq '^[[:space:]]*[Ii][Nn][Cc][Ll][Uu][Dd][Ee][[:space:]]+/etc/ssh/sshd_config\.d/\*\.conf([[:space:]]|$)' /etc/ssh/sshd_config; then
    LEGACY=dropin
  elif ! exists "$DROPIN"; then
    block=$(legacy_main_block) && [ "$block" = "$(legacy_block)" ] && LEGACY=main
  fi
  if [ -z "$LEGACY" ]; then
    fact ssh_layout unmanaged
    fail "существующая учётка или конфигурация не соответствует известной установке Proxai; нужна ручная проверка"
  fi
  fact ssh_layout legacy_proxai
  if [ "$ACTION" != setup ]; then fail "старая установка Proxai: сначала повторите авторизованную настройку сервера для миграции ключей; существующие ключи и соединения не изменены"; fi
  entry=$(getent passwd "$TUNNEL_USER") || fail "нет записи старой учётки"
  oldhome=$(printf '%s' "$entry" | cut -d: -f6)
  oldshell=$(printf '%s' "$entry" | cut -d: -f7)
  case $oldshell in /usr/sbin/nologin|/sbin/nologin) [ -x "$oldshell" ] || fail "нет nologin старой учётки" ;; *) fail "неожиданный shell старой учётки" ;; esac
  [ "$oldhome" = /home/proxai ] && [ "$(id -u "$TUNNEL_USER")" -ne 0 ] || fail "неожиданные атрибуты старой учётки"
  check_account_groups
  [ "$(awk -F: -v u="$TUNNEL_USER" '$1==u {print $2}' /etc/shadow)" = '*' ] || fail "старый пароль учётки не имеет безопасного значения"
  if exists "$AK"; then fail "найдено незавершённое состояние новой установки; требуется ручная проверка"; fi
}

# All access to the legacy user's writable home happens with that user's UID.
# The root shell does not traverse its .ssh tree, even if a link is swapped there.
legacy_snapshot() {
  secure_dir /home || fail "небезопасный родитель старого домашнего каталога"
  have timeout || fail "для безопасной миграции нужен timeout"
  # Every guard explicitly exits: POSIX set -e does not abort on failures
  # in non-final positions of an AND/OR list.
  reader='set -eu
    uid=$(id -u) || exit 1; [ "$uid" -ne 0 ] || exit 1
    home=/home/proxai; sshdir=$home/.ssh; keys=$sshdir/authorized_keys
    check_paths() {
      [ -d "$home" ] && [ ! -L "$home" ] && [ "$(stat -c %u "$home")" = "$uid" ] || exit 1
      case $(stat -c %a "$home") in 700|750|755) ;; *) exit 1 ;; esac
      [ -d "$sshdir" ] && [ ! -L "$sshdir" ] && [ "$(stat -c %u:%a "$sshdir")" = "$uid:700" ] || exit 1
      [ -f "$keys" ] && [ ! -L "$keys" ] && [ "$(stat -c %u:%a:%h "$keys")" = "$uid:600:1" ] || exit 1
      [ ! -e "$sshdir/authorized_keys2" ] && [ ! -L "$sshdir/authorized_keys2" ] || exit 1
    }
    check_paths
    before=$(stat -c %d:%i:%s:%Y:%Z "$keys") || exit 1
    size=$(stat -c %s "$keys") || exit 1
    [ "$size" -gt 0 ] && [ "$size" -le 1048576 ] || exit 1
    head -c 1048577 "$keys" || exit 1
    check_paths
    [ "$(stat -c %d:%i:%s:%Y:%Z "$keys")" = "$before" ] || exit 1'
  if have runuser; then timeout 5 runuser -u "$TUNNEL_USER" -- sh -c "$reader" 9>&-;
  elif have su; then timeout 5 su -s /bin/sh -c "$reader" "$TUNNEL_USER" 9>&-;
  else fail "нет runuser или su для безопасной миграции"; fi
}

stage_legacy_keys() {
  step migrate "Проверяю и переношу ключи старой установки"
  # The old installer used the default SSH key file; never silently drop keys
  # delivered by alternate sources (a custom file, CA or command).
  SSHD=$(sshd_bin)
  "$SSHD" -T -C "user=$TUNNEL_USER,host=localhost,addr=127.0.0.1" > "$TXN/legacy.effective.raw" || fail "не удалось проверить старую конфигурацию SSH"
  awk '{$1=tolower($1); print}' "$TXN/legacy.effective.raw" > "$TXN/legacy.effective" || fail "не удалось прочитать старую конфигурацию SSH"
  grep -Eq '^authorizedkeysfile (\.ssh/authorized_keys|%h/\.ssh/authorized_keys)( \.ssh/authorized_keys2)?$' "$TXN/legacy.effective" &&
    grep -Fxq 'authorizedkeyscommand none' "$TXN/legacy.effective" && grep -Fxq 'trustedusercakeys none' "$TXN/legacy.effective" &&
    grep -Fxq 'allowtcpforwarding yes' "$TXN/legacy.effective" || fail "старые ключи используют неподдерживаемый источник; миграция остановлена"
  legacy_snapshot > "$TXN/legacy.raw" || fail "не удалось безопасно прочитать старые ключи; проверьте владельца, режимы, ссылки и дополнительные key files"
  size=$(wc -c < "$TXN/legacy.raw")
  [ "$size" -gt 0 ] && [ "$size" -le 1048576 ] || fail "неожиданный размер старых ключей"
  # Convert only the known old restricted Ed25519 line; retain every distinct identity.
  awk '$1!="restrict,port-forwarding" || $2!="ssh-ed25519" || $3!~/^[A-Za-z0-9+\/]+$/ || length($3)!=68 {bad=1; next}
       !seen[$3]++ {print $1, $2, $3}
       END {if (bad || NR==0) exit 1}' "$TXN/legacy.raw" > "$TXN/legacy.keys" || fail "обнаружен неканонический старый ключ; требуются ручная проверка и миграция"
  while read -r options type body; do
    printf '%s %s\n' "$type" "$body" > "$TXN/check.key" && ssh-keygen -l -f "$TXN/check.key" >/dev/null 2>&1 || fail "обнаружен невалидный старый ключ"
  done < "$TXN/legacy.keys"
  ok "ключи проверены; прежняя учётка остаётся неизменной"
}

check_sshd_layout() {
  step sshd_preflight "Проверяю пользовательские правила SSH"
  secure_file /etc/ssh/sshd_config || fail "небезопасный sshd_config"
  if grep -Fxq "$MARK_BEGIN" /etc/ssh/sshd_config || grep -Fxq "$MARK_END" /etc/ssh/sshd_config; then
    found=$(legacy_main_block) || fail "повреждён блок настроек Proxai"
    if [ "$LEGACY" = main ]; then
      [ "$found" = "$(legacy_block)" ] || fail "неизвестный старый блок Proxai"
    elif [ -f "$ACCOUNT_MARK" ]; then
      set_managed_block
      [ "$found" = "$BLOCK" ] || fail "блок настроек Proxai изменён вручную; требуется ручная проверка"
    else fail "найден неизвестный блок настроек Proxai"; fi
  elif [ -f "$ACCOUNT_MARK" ]; then fail "маркер учётки есть, но отсутствует управляемый блок SSH"; fi
  awk -v begin="$MARK_BEGIN" -v end="$MARK_END" '
    $0==begin {owned=1; next} $0==end {owned=0; next} owned {next}
    tolower($0) ~ /^[[:space:]]*match([[:space:]]|=)/ {bad=1}
    tolower($0) ~ /^[[:space:]]*include([[:space:]]|=)/ && !(tolower($1)=="include" && $2=="/etc/ssh/sshd_config.d/*.conf" && (NF==2 || $3 ~ /^#/)) {bad=1}
    END {exit bad || owned}
  ' /etc/ssh/sshd_config || fail "найдены пользовательские Match/Include: безопасную конфигурацию нельзя гарантировать без ручной проверки"
  if exists /etc/ssh/sshd_config.d; then
    secure_dir /etc/ssh/sshd_config.d || fail "небезопасный каталог конфигурации SSH"
    for config in /etc/ssh/sshd_config.d/*.conf; do
      exists "$config" || continue
      secure_file "$config" || fail "небезопасный файл SSH: $config"
      if [ "$LEGACY" = dropin ] && [ "$config" = "$DROPIN" ] && [ "$(cat "$config")" = "$(legacy_block)" ]; then continue; fi
      if [ "$config" = "$OTHER_DROPIN" ] && [ "$(cat "$config")" = "$(other_legacy_block)" ]; then
        other_uid=$(id -u claude-proxy 2>/dev/null) || fail "отсутствует отдельная учётка Claude Proxy"
        [ "$other_uid" -gt 0 ] && [ "$other_uid" != "$(id -u "$TUNNEL_USER" 2>/dev/null)" ] || fail "небезопасная учётка Claude Proxy"
        OTHER_CLP=1
        continue
      fi
      awk 'tolower($0) ~ /^[[:space:]]*(match|include)([[:space:]]|=)/ {bad=1} END{exit bad}' "$config" || fail "найдены пользовательские Match/Include: $config; нужна ручная проверка"
    done
  fi
  ok
}

detect_os() {
  step os "Определяю систему"
  . /etc/os-release 2>/dev/null || fail "нет /etc/os-release, система не поддерживается"
  fact os "$ID $VERSION_ID"
  fact sessions "$(tunnel_sessions)"
  case $ID in
    debian|ubuntu) PKG=apt ;;
    rhel|centos|rocky|almalinux|fedora) PKG=dnf ;;
    alpine) PKG=apk ;;
    *) PKG=; warn "система $ID не проверялась, продолжаю без установки пакетов"; return ;;
  esac
  ok "$PRETTY_NAME"
}

# Число SSH-сессий пользователя туннеля: sshd держит на каждую сессию процесс от его имени
# (sshd или sshd-session в OpenSSH 9.8+). Через /proc, чтобы работало и в busybox.
tunnel_sessions() {
  TUID=$(id -u "$TUNNEL_USER" 2>/dev/null) || { echo 0; return; }
  n=0
  for d in /proc/[0-9]*; do
    [ "$(stat -c %u "$d" 2>/dev/null)" = "$TUID" ] || continue
    case $(cat "$d/comm" 2>/dev/null) in sshd*) n=$((n + 1)) ;; esac
  done
  echo $n
}

# Ждёт, пока через сервер никто не подключён. 0, если подключений нет, иначе 1.
wait_idle() {
  n=$(tunnel_sessions)
  [ "$n" -gt 0 ] || return 0
  [ -n "${IDLE_SKIPPED:-}" ] && return 1
  PREV=$CUR
  step idle "Жду, пока закроются подключения через сервер ($n)"
  waited=0
  while [ "$n" -gt 0 ] && [ "$waited" -lt "$WAIT_IDLE" ]; do
    sleep 5
    waited=$((waited + 5))
    n=$(tunnel_sessions)
  done
  fact sessions "$n"
  if [ "$n" -gt 0 ]; then
    IDLE_SKIPPED=1
    warn "через сервер открыто подключений: $n, установку пакетов пропускаю; повторите настройку, когда они закроются"
    CUR=$PREV
    return 1
  fi
  ok "подключений нет"
  CUR=$PREV
  return 0
}

pkg_failed() {
  if [ -n "${IDLE_SKIPPED:-}" ]; then warn "пропущено, пока через сервер есть подключения"; else warn "не удалось установить"; fi
}

pkg_install() {
  wait_idle || return 1
  case $PKG in
    apt) DEBIAN_FRONTEND=noninteractive apt-get -qq update && DEBIAN_FRONTEND=noninteractive apt-get -qq install -y "$@" ;;
    dnf) dnf -q install -y "$@" ;;
    apk) apk add -q "$@" ;;
    *) return 1 ;;
  esac
}

ensure_user() {
  step user "Проверяю выделенную учётку $TUNNEL_USER"
  NOLOGIN=$(command -v nologin || echo /sbin/nologin)
  [ -x "$NOLOGIN" ] || fail "нет nologin"
  HOME_DIR=$STATE_DIR/home
  if id "$TUNNEL_USER" >/dev/null 2>&1; then
    if [ -n "$LEGACY" ]; then
      HOME_DIR=/home/proxai
    else
      [ -f "$ACCOUNT_MARK" ] && [ "$(marker_uid)" = "$(id -u "$TUNNEL_USER")" ] || fail "существующая учётка не управляется этой версией"
      HOME_DIR=$(marker_home) || fail "не удалось прочитать домашний каталог"
    fi
  else
    [ ! -f "$ACCOUNT_MARK" ] && [ ! -f "$AK" ] || fail "состояние есть, а учётка отсутствует; нужна ручная проверка"
    if ! exists "$HOME_DIR"; then mkdir -m 755 "$HOME_DIR" || fail "не удалось создать домашний каталог"; fi
    secure_dir "$HOME_DIR" || fail "небезопасный домашний каталог"
    if have useradd; then
      useradd --system --no-create-home --home-dir "$HOME_DIR" --shell "$NOLOGIN" "$TUNNEL_USER" || fail "useradd не сработал"
    elif have adduser; then
      adduser -S -D -H -h "$HOME_DIR" -s "$NOLOGIN" "$TUNNEL_USER" || fail "adduser не сработал"
    else
      fail "нет ни useradd, ни adduser"
    fi
    NEW_USER=1
    # With UsePAM no, an account marked ! cannot authenticate even by public key.
    # '*' is not a valid password hash. Alpine/BusyBox supports encrypted input.
    if have usermod; then usermod -p '*' "$TUNNEL_USER" || fail "не удалось настроить пароль учётки";
    elif have chpasswd; then printf '%s:*\n' "$TUNNEL_USER" | chpasswd -e || fail "не удалось настроить пароль учётки";
    else fail "нет usermod или chpasswd для безопасной настройки учётки"; fi
  fi
  entry=$(getent passwd "$TUNNEL_USER") || fail "нет записи учётки"
  shell=$(printf '%s' "$entry" | cut -d: -f7)
  case $HOME_DIR in
    "$STATE_DIR/home") secure_dir "$HOME_DIR" && [ "$shell" = "$NOLOGIN" ] || fail "небезопасный домашний каталог или shell" ;;
    /home/proxai) case $shell in /usr/sbin/nologin|/sbin/nologin) [ -x "$shell" ] || fail "нет nologin" ;; *) fail "неожиданный shell старой учётки" ;; esac ;;
    *) fail "неожиданный домашний каталог" ;;
  esac
  [ "$(printf '%s' "$entry" | cut -d: -f6)" = "$HOME_DIR" ] || fail "учётка имеет неожиданный home"
  hash=$(awk -F: -v u="$TUNNEL_USER" '$1==u {print $2}' /etc/shadow)
  [ "$hash" = '*' ] || fail "пароль учётки не имеет безопасного значения"
  [ "$(id -u "$TUNNEL_USER")" -ne 0 ] || fail "учётка не должна быть root"
  check_account_groups
  if [ "$NEW_USER" = 1 ]; then
    id -u "$TUNNEL_USER" > "$TXN/account.new" && chmod 600 "$TXN/account.new" && mv "$TXN/account.new" "$ACCOUNT_MARK" || fail "не удалось записать маркер учётки"
  fi
  ok
}

update_key() {
  step key "Обновляю ключ приложения"
  if [ -f "$AK" ]; then
    cp -p "$AK" "$TXN/key.old" || fail "не удалось сохранить ключи"
    awk -v key="$KEY_BODY" '!($2=="ssh-ed25519" && $3==key)' "$AK" > "$TXN/key.new" || fail "не удалось обработать ключи"
  elif [ -n "$LEGACY" ]; then
    awk -v key="$KEY_BODY" '!($2=="ssh-ed25519" && $3==key)' "$TXN/legacy.keys" > "$TXN/key.new" || fail "не удалось подготовить миграцию ключей"
  else
    : > "$TXN/key.new" || fail "не удалось создать файл ключей"
  fi
  if [ "$ACTION" = setup ]; then printf '%s\n' "$KEY_LINE" >> "$TXN/key.new" || fail "не удалось добавить ключ"; fi
  chmod 644 "$TXN/key.new" || fail "не удалось выставить права ключей"
  CHANGED_KEY=1
  mv -f "$TXN/key.new" "$AK" || fail "не удалось применить ключи"
  ok
}

sshd_bin() { command -v sshd || echo /usr/sbin/sshd; }

set_managed_block() {
  BLOCK="$MARK_BEGIN
Match User $TUNNEL_USER
    AuthorizedKeysFile $AK
    AuthorizedKeysCommand none
    TrustedUserCAKeys none
    AuthenticationMethods publickey
    PubkeyAuthentication yes
    PasswordAuthentication no
    KbdInteractiveAuthentication no
    PermitEmptyPasswords no
    MaxSessions 0
    AllowTcpForwarding local
    AllowStreamLocalForwarding no
    PermitListen none
    GatewayPorts no
    PermitTTY no
    PermitUserRC no
    X11Forwarding no
    AllowAgentForwarding no
    PermitTunnel no
    ClientAliveInterval 30
    ClientAliveCountMax 3
Match all
$MARK_END"
}

configure_sshd() {
  step sshd "Настраиваю выделенную учётку SSH"
  SSHD=$(sshd_bin)
  secure_file /etc/ssh/sshd_config || fail "небезопасный sshd_config"
  set_managed_block
  # Only the recognized legacy block may be replaced. No external drop-in is modified.
  if [ -n "$LEGACY" ]; then
    legacy_snapshot > "$TXN/legacy.recheck" && cmp -s "$TXN/legacy.raw" "$TXN/legacy.recheck" || fail "старые ключи изменились во время миграции; повторите настройку"
    if [ "$LEGACY" = dropin ]; then
      secure_file "$DROPIN" && [ "$(cat "$DROPIN")" = "$(legacy_block)" ] || fail "старая конфигурация изменилась во время миграции"
    else
      block=$(legacy_main_block) && [ "$block" = "$(legacy_block)" ] || fail "старая конфигурация изменилась во время миграции"
    fi
  fi
  if exists "$DROPIN" && [ "$LEGACY" != dropin ]; then fail "найдена неизвестная конфигурация старой версии; нужна ручная проверка"; fi
  if [ -n "$LEGACY" ]; then
    admin=${SUDO_USER:-root}
    case $admin in ''|*[!A-Za-z0-9_.-]*) fail "неожиданная учётка администратора" ;; esac
    [ "$admin" != "$TUNNEL_USER" ] || fail "миграция требует отдельной административной учётки"
    admin_context="user=$admin,host=localhost,addr=127.0.0.1"
    if [ -n "${SSH_CONNECTION:-}" ]; then
      admin_peer=$(printf '%s' "$SSH_CONNECTION" | awk '{print $1}')
      admin_local=$(printf '%s' "$SSH_CONNECTION" | awk '{print $3}')
      admin_port=$(printf '%s' "$SSH_CONNECTION" | awk '{print $4}')
      case $admin_peer:$admin_local in *[!0-9A-Fa-f.:]*) fail "неожиданный SSH_CONNECTION" ;; esac
      case $admin_port in ''|*[!0-9]*) fail "неожиданный порт SSH_CONNECTION" ;; esac
      admin_context="user=$admin,host=$admin_peer,addr=$admin_peer,laddr=$admin_local,lport=$admin_port"
    fi
    "$SSHD" -T -C "$admin_context" > "$TXN/admin.old" || fail "не удалось проверить текущие настройки администратора"
  fi
  if [ "$OTHER_CLP" = 1 ]; then
    secure_file "$OTHER_DROPIN" && [ "$(cat "$OTHER_DROPIN")" = "$(other_legacy_block)" ] || fail "конфигурация Claude Proxy изменилась во время настройки"
    "$SSHD" -T -C user=claude-proxy,host=localhost,addr=127.0.0.1 > "$TXN/other.old" || fail "не удалось проверить текущие настройки Claude Proxy"
  fi
  TARGET=/etc/ssh/sshd_config
  cp -p "$TARGET" "$TXN/config.old" && cp -p "$TARGET" "$TXN/config.new" || fail "не удалось сохранить конфигурацию"
  # Preserve unrelated lines and replace our marker block in place.
  awk -v begin="$MARK_BEGIN" -v end="$MARK_END" -v block="$BLOCK" '
    $0==begin {if (seen++) exit 2; print block; skip=1; next}
    $0==end {if (!skip) exit 2; skip=0; next}
    !skip {print}
    END {if (skip) exit 2; if (!seen) {print ""; print block}}
  ' "$TARGET" > "$TXN/config.new" || fail "не удалось подготовить конфигурацию"
  if [ "$LEGACY" = dropin ]; then
    cp -p "$DROPIN" "$TXN/dropin.old" || fail "не удалось сохранить старый SSH drop-in"
    CHANGED_DROPIN=1
    rm -f "$DROPIN" || fail "не удалось убрать старый SSH drop-in"
  fi
  if ! cmp -s "$TARGET" "$TXN/config.new"; then
    CHANGED_CONF=1
    mv -f "$TXN/config.new" "$TARGET" || fail "не удалось применить конфигурацию"
  fi
  "$SSHD" -t 2>"$TXN/sshd.err" || fail "sshd -t не принял конфиг: $(head -c 300 "$TXN/sshd.err")"
  if [ -n "$LEGACY" ]; then
    "$SSHD" -T -C "$admin_context" > "$TXN/admin.new" && cmp -s "$TXN/admin.old" "$TXN/admin.new" || fail "миграция изменила эффективные настройки административной учётки"
  fi
  if [ "$OTHER_CLP" = 1 ]; then
    secure_file "$OTHER_DROPIN" && [ "$(cat "$OTHER_DROPIN")" = "$(other_legacy_block)" ] || fail "конфигурация Claude Proxy изменилась во время настройки"
    "$SSHD" -T -C user=claude-proxy,host=localhost,addr=127.0.0.1 > "$TXN/other.new" && cmp -s "$TXN/other.old" "$TXN/other.new" || fail "настройка изменила эффективные настройки отдельной учётки Claude Proxy"
  fi
  # This is the peer address of the provisioning connection when preserved by sudo.
  # The preflight rejects arbitrary conditional rules even if SSH_CONNECTION is unavailable.
  context="user=$TUNNEL_USER,host=localhost,addr=127.0.0.1"
  if [ -n "${SSH_CONNECTION:-}" ]; then
    peer=$(printf '%s' "$SSH_CONNECTION" | awk '{print $1}')
    localaddr=$(printf '%s' "$SSH_CONNECTION" | awk '{print $3}')
    localport=$(printf '%s' "$SSH_CONNECTION" | awk '{print $4}')
    case $peer:$localaddr in *[!0-9A-Fa-f.:]*) fail "неожиданный SSH_CONNECTION" ;; esac
    case $localport in ''|*[!0-9]*) fail "неожиданный порт SSH_CONNECTION" ;; esac
    context="user=$TUNNEL_USER,host=$peer,addr=$peer,laddr=$localaddr,lport=$localport"
  fi
  "$SSHD" -T -C "$context" > "$TXN/effective.raw" || fail "не удалось проверить эффективные настройки SSH"
  awk '{$1=tolower($1); print}' "$TXN/effective.raw" > "$TXN/effective" || fail "не удалось обработать эффективные настройки SSH"
  for setting in "authorizedkeysfile $AK" "authenticationmethods publickey" "pubkeyauthentication yes" "passwordauthentication no" "kbdinteractiveauthentication no" "maxsessions 0" "allowtcpforwarding local" "allowstreamlocalforwarding no" "permitlisten none" "gatewayports no" "permittty no" "permituserrc no" "disableforwarding no" "x11forwarding no" "allowagentforwarding no" "permittunnel no" "authorizedkeyscommand none" "trustedusercakeys none"; do
    grep -Fxq "$setting" "$TXN/effective" || fail "настройка SSH не вступает в силу: $setting"
  done
  if grep -Eq '^allowusers ' "$TXN/effective" && ! grep -Eq '^allowusers (.* )?proxai( |$)' "$TXN/effective"; then
    fail "AllowUsers не разрешает выделенную учётку (проверьте правила вручную)"
  fi
  if grep -Eq '^allowgroups ' "$TXN/effective"; then
    allowed=0
    for group in $(id -Gn "$TUNNEL_USER"); do
      if awk -v g="$group" '$1=="allowgroups" {for (i=2;i<=NF;i++) if ($i==g) ok=1} END {exit !ok}' "$TXN/effective"; then allowed=1; fi
    done
    [ "$allowed" = 1 ] || fail "AllowGroups не разрешает выделенную учётку (проверьте правила вручную)"
  fi
  if grep -Eq '^denyusers (.* )?proxai( |$)' "$TXN/effective"; then fail "DenyUsers запрещает выделенную учётку"; fi
  for group in $(id -Gn "$TUNNEL_USER"); do
    if awk -v g="$group" '$1=="denygroups" {for (i=2;i<=NF;i++) if ($i==g) ok=1} END {exit !ok}' "$TXN/effective"; then fail "DenyGroups запрещает выделенную учётку"; fi
  done
  if [ "$CHANGED_CONF" = 1 ] || [ "$CHANGED_DROPIN" = 1 ]; then reload_sshd || fail "не удалось перечитать sshd"; fi
  wait_sshd || fail "sshd не принимает подключения после перечитывания"
  ok "конфиг в $TARGET"
}

# После SIGHUP sshd перезапускает сам себя и на долю секунды не принимает подключения.
# Приложение входит своим ключом сразу после скрипта, поэтому скрипт ждёт, пока порт оживёт.
wait_sshd() {
  # Prefer the actual provisioning connection's local address and port when present.
  # Otherwise inspect configured listener addresses, including IPv6 and non-default ports.
  listeners=""
  if [ -n "${localaddr:-}" ] && [ -n "${localport:-}" ]; then
    listeners="$localaddr $localport"
  else
    listeners=$("$SSHD" -T 2>/dev/null | awk 'tolower($1)=="listenaddress" {
      addr=$2; port=addr; sub(/^.*:/,"",port); sub(/:[^:]*$/,"",addr)
      sub(/^\[/,"",addr); sub(/\]$/,"",addr)
      if(addr=="0.0.0.0") addr="127.0.0.1"; if(addr=="::") addr="::1"
      if(addr!="" && port~/^[0-9]+$/) print addr,port
    }')
  fi
  [ -n "$listeners" ] || fail "не удалось определить адрес готовности SSH"
  have ssh-keyscan || fail "нет ssh-keyscan для проверки готовности SSH"
  i=0
  while [ "$i" -lt 5 ]; do
    sleep 0.5
    if printf '%s\n' "$listeners" | (while read -r addr port; do
      if ssh-keyscan -T 1 -p "$port" "$addr" 2>/dev/null | grep -q "ssh-"; then exit 0; fi
    done; exit 1); then return 0; fi
    i=$((i + 1))
  done
  warn "sshd не принимает подключения на проверяемых адресах после перечитывания"
  return 1
}

http_get() {
  if have curl; then curl -fsS -m 10 "$1"
  elif have wget; then wget -qO- -T 10 "$1"
  else return 127; fi
}

http_code() {
  if have curl; then curl -sS -o /dev/null -m 10 -w '%{http_code}' "$1"
  else wget -S -O /dev/null -T 10 "$1" 2>&1 | awk '/^  HTTP/{c=$2} END{print c}'; fi
}

check_exit() {
  step internet "Проверяю выход в интернет"
  have curl || have wget || pkg_install curl >/dev/null 2>&1 \
    || fail "нет ни curl, ни wget${IDLE_SKIPPED:+, а поставить curl сейчас нельзя: через сервер есть подключения}"
  IP=$(http_get https://api.ipify.org) || fail "сервер не выходит в интернет по HTTPS"
  fact public_ip "$IP"
  ok "$IP"

  step geo "Определяю страну и город"
  GEO=$(http_get "https://ipinfo.io/$IP/json" 2>/dev/null || true)
  CITY=$(printf '%s' "$GEO" | sed -n 's/.*"city": *"\([^"]*\)".*/\1/p' | head -n1)
  COUNTRY=$(printf '%s' "$GEO" | sed -n 's/.*"country": *"\([^"]*\)".*/\1/p' | head -n1)
  [ -n "$CITY" ] && fact city "$CITY"
  [ -n "$COUNTRY" ] && fact country "$COUNTRY"
  if [ -n "$COUNTRY" ]; then ok "$CITY, $COUNTRY"; else warn "не удалось определить, заполните вручную"; fi

  step api "Проверяю доступ к api.anthropic.com"
  CODE=$(http_code https://api.anthropic.com/v1/models)
  fact api_status "$CODE"
  case $CODE in
    401|404|405) ok "HTTP $CODE, API доступен из этой страны" ;;
    403) warn "Anthropic ответил HTTP 403; другие сервисы могут работать" ;;
    000|"") warn "api.anthropic.com не отвечает; другие сервисы могут работать" ;;
    *) warn "неожиданный ответ HTTP $CODE" ;;
  esac
}

check_relay() {
  [ -n "$EXIT_HOST" ] || return 0
  step reach "Проверяю, что сервер достаёт до выходного $EXIT_HOST:$EXIT_PORT"
  if have nc; then nc -z -w 5 "$EXIT_HOST" "$EXIT_PORT" && ok && return
  elif have bash; then timeout 5 bash -c '</dev/tcp/$1/$2' sh "$EXIT_HOST" "$EXIT_PORT" 2>/dev/null && ok && return
  else warn "нет nc и bash, проверку пропускаю"; return; fi
  fail "порт $EXIT_PORT на $EXIT_HOST недоступен с этого сервера"
}

harden() {
  if [ "$F2B" = 1 ]; then
    step fail2ban "Ставлю fail2ban"
    if pkg_install fail2ban >/dev/null 2>&1; then
      if have systemctl && systemctl enable --now fail2ban >/dev/null 2>&1; then ok; else warn "fail2ban установлен, но не удалось включить службу"; fi
    else
      pkg_failed
    fi
  fi
  if [ "$UPGRADES" = 1 ]; then
    step upgrades "Включаю автоматические обновления безопасности"
    case $PKG in
      apt) pkg_install unattended-upgrades >/dev/null 2>&1 \
             && echo 'APT::Periodic::Update-Package-Lists "1"; APT::Periodic::Unattended-Upgrade "1";' \
                > /etc/apt/apt.conf.d/20auto-upgrades && ok || pkg_failed ;;
      dnf) pkg_install dnf-automatic >/dev/null 2>&1 \
             && systemctl enable --now dnf-automatic-install.timer >/dev/null 2>&1 && ok || pkg_failed ;;
      *) warn "для этой системы не поддерживается" ;;
    esac
  fi
}

revoke() {
  # AWG v2 metadata is root-owned. Never follow or remove untrusted legacy state.
  awg_metadata() { secure_file "$1" && [ "$(stat -c %a "$1")" = 600 ]; }
  step awg_revoke "Убираю AmneziaWG этого приложения"
  AWG_STATE=/var/lib/claude-proxy-awg
  if exists "$AWG_STATE"; then
    secure_dir /var && secure_dir /var/lib && secure_dir "$AWG_STATE" || fail "небезопасный каталог AWG; нужна ручная проверка"
    have sha256sum && have flock || fail "для проверки AWG нужны sha256sum и flock"
    AWG_LOCK_DIR=/run/proxai-awg-locks
    secure_dir /run || fail "небезопасный каталог блокировок AWG"
    if ! exists "$AWG_LOCK_DIR"; then mkdir -m 700 "$AWG_LOCK_DIR" || fail "не удалось создать блокировку AWG"; fi
    secure_dir "$AWG_LOCK_DIR" && [ "$(stat -c %a "$AWG_LOCK_DIR")" = 700 ] || fail "небезопасный каталог блокировок AWG"
    if exists "$AWG_LOCK_DIR/install.lock"; then awg_metadata "$AWG_LOCK_DIR/install.lock" || fail "небезопасная блокировка AWG"; fi
    umask 077
    exec 8>"$AWG_LOCK_DIR/install.lock" || fail "не удалось открыть блокировку AWG"
    flock -w 20 8 || fail "другая операция AWG выполняется"
    OWNER=$(printf '%s' "$KEY_BODY" | sha256sum | awk '{print $1}')
    for STATE in "$AWG_STATE"/*; do
      exists "$STATE" || continue
      if ! secure_dir "$STATE" || [ "$(stat -c %a "$STATE" 2>/dev/null)" != 700 ] || ! awg_metadata "$STATE/lifecycle-v2" || ! awg_metadata "$STATE/owner"; then
        warn "найдено старое или недоверенное состояние AWG; оно не изменено, требуется ручная проверка"
        continue
      fi
      [ "$(cat "$STATE/owner")" = "$OWNER" ] || continue
      ID=${STATE##*/}
      case $ID in ''|*[!0-9a-f]*) fail "небезопасный идентификатор AWG" ;; esac
      [ "${#ID}" -eq 16 ] || fail "неверная длина идентификатора AWG"
      awg_metadata "$STATE/operation" || fail "небезопасный маркер операции AWG"
      operation=$(cat "$STATE/operation")
      case $operation in ''|*[!0-9a-f]*) fail "неверный маркер операции AWG" ;; esac
      [ "${#operation}" -eq 32 ] || fail "неверная длина маркера операции AWG"
      awg_metadata "$STATE/port" || fail "небезопасный порт AWG"
      PORT=$(cat "$STATE/port")
      case $PORT in ''|*[!0-9]*) fail "неверный порт AWG" ;; esac
      [ "$PORT" -ge 1 ] 2>/dev/null && [ "$PORT" -le 65535 ] || fail "неверный порт AWG"
      UNIT="proxai-awg-$ID"
      UNIT_FILE=/etc/systemd/system/$UNIT.service
      BIN_ROOT=/usr/local/lib/claude-proxy-awg
      secure_dir /etc/systemd && secure_dir /etc/systemd/system || fail "небезопасный каталог systemd"
      if exists "$UNIT_FILE"; then secure_file "$UNIT_FILE" || fail "небезопасный файл службы AWG"; fi
      if exists "$BIN_ROOT/$ID"; then secure_dir /usr/local && secure_dir /usr/local/lib && secure_dir "$BIN_ROOT" && secure_dir "$BIN_ROOT/$ID" || fail "небезопасный каталог бинарника AWG"; fi
      if exists "$UNIT_FILE"; then
        systemctl stop "$UNIT" && systemctl disable "$UNIT" || fail "не удалось остановить $UNIT"
      fi
      active=$(systemctl show -p ActiveState --value "$UNIT") || fail "не удалось проверить $UNIT"
      case "$active" in inactive|failed) ;; *) fail "служба AWG ещё активна: $active" ;; esac
      if exists "$STATE/ufw-added"; then
        awg_metadata "$STATE/ufw-added" && have ufw || fail "не удалось подтвердить правило UFW для $PORT/udp"
        # `show added` reports stored rules even when UFW is inactive. Match only
        # the generic rule created by Proxai, not unrelated source-specific rules.
        rules=$(ufw show added) || fail "не удалось проверить сохранённые правила UFW"
        if printf '%s\n' "$rules" | grep -Fxq "ufw allow $PORT/udp"; then
          ufw --force delete allow "$PORT/udp" >/dev/null 2>&1 || fail "не удалось убрать правило UFW для $PORT/udp"
          rules=$(ufw show added) || fail "не удалось проверить удаление правила UFW"
          if printf '%s\n' "$rules" | grep -Fxq "ufw allow $PORT/udp"; then fail "правило UFW ещё существует"; fi
        fi
        rm -f "$STATE/ufw-added" || fail "не удалось записать результат очистки UFW"
      fi
      rm -f "$UNIT_FILE" || fail "не удалось удалить unit AWG"
      systemctl daemon-reload || fail "не удалось перечитать systemd"
      rm -rf "$BIN_ROOT/$ID" "$STATE" || fail "не удалось удалить состояние AWG"
    done
  fi
  ok
  update_key
  # Other peers and the installed account/config stay intact.
}

case $ACTION in
  setup)
    case $ROLE in exit|relay) ;; *) CUR=args; fail "--role должен быть exit или relay" ;; esac
    prepare_state
    check_managed_account
    check_sshd_layout
    detect_os
    if [ "$ROLE" = exit ]; then check_exit; else check_relay; fi
    if [ -n "$LEGACY" ]; then stage_legacy_keys; fi
    ensure_user
    update_key
    configure_sshd
    if [ -n "$LEGACY" ]; then
      step migrate_commit "Завершаю миграцию SSH"
      # Old installers did not share our lock. Detect any edit during the
      # cutover before committing; the old home file is never modified.
      legacy_snapshot > "$TXN/legacy.after" && cmp -s "$TXN/legacy.raw" "$TXN/legacy.after" || fail "старые ключи изменились при перечитывании SSH; повторите настройку"
      printf '%s\n/home/proxai\n' "$(id -u "$TUNNEL_USER")" > "$TXN/account.new" && chmod 600 "$TXN/account.new" || fail "не удалось подготовить маркер миграции"
      CHANGED_MARK=1
      mv "$TXN/account.new" "$ACCOUNT_MARK" || fail "не удалось записать маркер миграции"
      fact ssh_layout migrated
      ok "старые ключи перенесены; исходный домашний каталог и UID не изменены"
    fi
    COMMITTED=1
    harden
    ;;
  revoke)
    prepare_state
    check_managed_account
    [ -f "$ACCOUNT_MARK" ] && [ "$(marker_uid)" = "$(id -u "$TUNNEL_USER" 2>/dev/null)" ] || fail "неуправляемая учётка; отзыв требует безопасной миграции"
    revoke
    COMMITTED=1
    ;;
  *) CUR=args; fail "первый аргумент: setup или revoke" ;;
esac
echo "::done" >&3
