#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
#
# Offline tests for packaging/libexec scripts. No root, no real tailscale:
# a stub `tailscale` records its calls and keeps a fake serve state in a file.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
lib="$here/../libexec"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fails=0
ok()   { echo "ok   - $1"; }
fail() { echo "FAIL - $1"; fails=$((fails + 1)); }
check() { local name="$1"; shift; if "$@"; then ok "$name"; else fail "$name"; fi; }

# ---- fake tailscale ----------------------------------------------------
cat > "$tmp/tailscale" <<'STUB'
#!/usr/bin/env bash
# serve state: lines "port target" in $FAKE_STATE; calls logged to $FAKE_LOG
echo "$*" >> "$FAKE_LOG"
if [[ "$1 $2 $3" == "serve status --json" ]]; then
  printf '{"TCP":{},"Web":{'
  first=1
  while read -r p t; do
    [[ -z "${p:-}" ]] && continue
    (( first )) || printf ','
    first=0
    printf '"node.ts.net:%s":{"Handlers":{"/":{"Proxy":"%s"}}}' "$p" "$t"
  done < "$FAKE_STATE"
  printf '}}\n'
  exit 0
fi
if [[ "$1" == serve ]]; then
  shift
  port="" target="" off=0
  for a in "$@"; do
    case "$a" in
      --https=*) port="${a#--https=}" ;;
      --bg) ;;
      off) off=1 ;;
      reset) echo "RESET CALLED" >> "$FAKE_LOG"; exit 9 ;;
      *) target="$a" ;;
    esac
  done
  grep -v "^$port " "$FAKE_STATE" > "$FAKE_STATE.new" || true
  mv "$FAKE_STATE.new" "$FAKE_STATE"
  (( off )) || echo "$port $target" >> "$FAKE_STATE"
fi
STUB
chmod +x "$tmp/tailscale"
export TAILSCALE="$tmp/tailscale" FAKE_STATE="$tmp/state" FAKE_LOG="$tmp/log"
export ARCHMOX_PROXY_SOCK="$tmp/proxy.sock" ARCHMOX_CONFIG="$tmp/archmox.yaml"
# other ports already in use, like on omarchyhq
printf '443 http://127.0.0.1:8787\n8443 http://127.0.0.1:8788\n10000 http://127.0.0.1:8790\n' > "$FAKE_STATE"
: > "$FAKE_LOG"
others() { grep -v "^8006 " "$FAKE_STATE" | sort; }
before="$(others)"

# ---- archmox-serve -----------------------------------------------------
"$lib/archmox-serve" up 2>/dev/null
check "serve up adds 8006"           grep -q "^8006 unix:$ARCHMOX_PROXY_SOCK$" "$FAKE_STATE"
check "serve up leaves other ports"  test "$(others)" = "$before"
n=$(wc -l < "$FAKE_LOG")
"$lib/archmox-serve" up 2>/dev/null
check "serve up twice is a no-op"    test "$(grep -c -- '--bg' "$FAKE_LOG")" = 1
"$lib/archmox-serve" status >/dev/null
check "serve status 0 when served"   test $? -eq 0
"$lib/archmox-serve" down 2>/dev/null
check "serve down removes 8006"      bash -c "! grep -q '^8006 ' '$FAKE_STATE'"
check "serve down leaves other ports" test "$(others)" = "$before"
"$lib/archmox-serve" down 2>/dev/null
check "serve down twice is a no-op"  test "$(grep -c -- 'off' "$FAKE_LOG")" = 1
check "never calls reset"            bash -c "! grep -q -i 'reset' '$FAKE_LOG'"

# port taken by something else: refuse both ways
echo "8006 http://127.0.0.1:9999" >> "$FAKE_STATE"
if "$lib/archmox-serve" up 2>/dev/null; then fail "up refuses foreign 8006"; else ok "up refuses foreign 8006"; fi
if "$lib/archmox-serve" down 2>/dev/null; then fail "down refuses foreign 8006"; else ok "down refuses foreign 8006"; fi
check "foreign 8006 untouched"       grep -q '^8006 http://127.0.0.1:9999$' "$FAKE_STATE"
grep -v '^8006 ' "$FAKE_STATE" > "$FAKE_STATE.n"; mv "$FAKE_STATE.n" "$FAKE_STATE"

# reserved ports are refused, config port is honoured
printf 'tailscale:\n  serve:\n    enabled: true\n    https_port: 443   # no\n' > "$ARCHMOX_CONFIG"
if "$lib/archmox-serve" up 2>/dev/null; then fail "refuses reserved port 443"; else ok "refuses reserved port 443"; fi
printf 'tailscale:\n  socket: /x\n  serve:\n    enabled: true\n    https_port: 8010\nlisten:\n  cluster_port: 8007\n' > "$ARCHMOX_CONFIG"
"$lib/archmox-serve" up 2>/dev/null
check "honours https_port from config" grep -q '^8010 ' "$FAKE_STATE"
"$lib/archmox-serve" down 2>/dev/null
check "down removes configured port"   bash -c "! grep -q '^8010 ' '$FAKE_STATE'"
check "other ports still intact"       test "$(others)" = "$before"

# ---- qemu-check --------------------------------------------------------
proc="$tmp/proc"
mkdir -p "$proc/100" "$proc/200" "$proc/300"
ln -s "/usr/bin/qemu-system-x86_64 (deleted)" "$proc/100/exe"
printf 'qemu-system-x86_64\0-name\0guest=ubuntu2204,debug-threads=on\0' > "$proc/100/cmdline"
ln -s "/usr/bin/qemu-system-x86_64" "$proc/200/exe"
printf 'qemu-system-x86_64\0-name\0guest=fresh\0' > "$proc/200/cmdline"
ln -s "/usr/bin/bash (deleted)" "$proc/300/exe"
printf 'bash\0' > "$proc/300/cmdline"
out="$(PROC_ROOT="$proc" "$lib/qemu-check")"
check "qemu-check lists the old VM"      grep -q 'ubuntu2204 (pid 100)' <<<"$out"
check "qemu-check ignores fresh QEMU"    bash -c "! grep -q fresh <<<'$out'"
check "qemu-check ignores other deleted" bash -c "! grep -q 'pid 300' <<<'$out'"
rm -rf "$proc/100"
out="$(PROC_ROOT="$proc" "$lib/qemu-check")"
check "qemu-check clean message"         grep -q 'no running VM' <<<"$out"

# ---- tmpfiles ------------------------------------------------------------
# archmox-proxy (User=archmox) must be able to read the config.
check "tmpfiles: config readable by group archmox" \
  grep -Eq '^z[[:space:]]+/etc/archmox/archmox.yaml[[:space:]]+0640[[:space:]]+root[[:space:]]+archmox' "$here/../archmox.tmpfiles"

check "serve unit: no Requires= on the proxy (upgrade must not cycle the port)" \
  bash -c "! grep -q '^Requires=archmox-proxy' '$here/../systemd/archmox-serve.service'"

# ufw writes /etc/ufw/user*.rules; under ProtectSystem=full that path must
# be writable or network.ufw_allow_bridges silently does nothing.
check "daemon unit: /etc/ufw writable (ufw_allow_bridges)" \
  grep -Eq '^ReadWritePaths=.*[[:space:]]-?/etc/ufw([[:space:]]|$)' "$here/../systemd/archmoxd.service"

echo
(( fails == 0 )) && echo "all packaging tests passed" || { echo "$fails failed"; exit 1; }
