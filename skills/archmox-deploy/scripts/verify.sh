#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
#
# Verify a running archmox install. READ-ONLY: only GET requests, `virsh list`,
# `systemctl show`, `tailscale serve status`. No sudo, nothing is started,
# stopped, restarted or written (except, with --save, files in the directory you
# name).
#
#   verify.sh [--save DIR | --baseline DIR] [--url URL] [--port N]
#
#   --save DIR       also write a pre-state snapshot of guests, networks,
#                    serve entries and unit start times to DIR (run it BEFORE
#                    an install, adoption or upgrade)
#   --baseline DIR   compare the guests, serve entries and unit start times
#                    with a snapshot taken by --save ("guests unchanged")
#   --url URL        API base URL (default https://<this node's DNS name>:<port>)
#   --port N         tailscale serve HTTPS port (default 8006)
#
# The API is read through the tailnet URL (so the real proxy, serve and
# Tailscale-identity path is tested). If the daemon socket is readable by you
# (root or group archmox) it is also asked directly.
#
# Output: "[PASS|WARN|FAIL|INFO] text" lines and a summary.
# Exit status: 0 when nothing FAILed, 1 otherwise, 2 for a usage error.
set -u
export LC_ALL=C

PORT=8006
URL=""
SAVE=""
BASE=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --save) SAVE="${2:-}"; shift 2 ;;
    --baseline) BASE="${2:-}"; shift 2 ;;
    --url) URL="${2:-}"; shift 2 ;;
    --port) PORT="${2:-}"; shift 2 ;;
    -h|--help) sed -n '5,28p' "$0"; exit 0 ;;
    *) echo "usage: verify.sh [--save DIR | --baseline DIR] [--url URL] [--port N]" >&2; exit 2 ;;
  esac
done
[[ "$PORT" =~ ^[0-9]+$ ]] || { echo "verify.sh: invalid port '$PORT'" >&2; exit 2; }
if [[ -n "$SAVE" && -n "$BASE" ]]; then echo "verify.sh: use --save or --baseline, not both" >&2; exit 2; fi
if [[ -n "$BASE" && ! -d "$BASE" ]]; then echo "verify.sh: baseline directory '$BASE' not found" >&2; exit 2; fi

pass=0 warn=0 fail=0
ok()   { printf '[PASS] %s\n' "$*"; pass=$((pass + 1)); }
wrn()  { printf '[WARN] %s\n' "$*"; warn=$((warn + 1)); }
bad()  { printf '[FAIL] %s\n' "$*"; fail=$((fail + 1)); }
info() { printf '[INFO] %s\n' "$*"; }
have() { command -v "$1" >/dev/null 2>&1; }
section() { printf '\n== %s ==\n' "$*"; }

SOCK_PROXY=/run/archmox/proxy/proxy.sock
VIRSH=(virsh -c qemu:///system)

# ---- state collectors (also used for --save) --------------------------------
state_guests() {
  have virsh || return 0
  local n id st
  while read -r n; do
    [[ -n "$n" ]] || continue
    id="$("${VIRSH[@]}" domid "$n" 2>/dev/null)"
    st="$("${VIRSH[@]}" domstate "$n" 2>/dev/null | head -n1)"
    printf '%s id=%s state=%s autostart=%s pid=%s\n' "$n" "${id:--}" "$st" \
      "$("${VIRSH[@]}" dominfo "$n" 2>/dev/null | awk -F': *' '/^Autostart:/{print $2}')" \
      "$(cat "/run/libvirt/qemu/$n.pid" 2>/dev/null || echo -)"
  done < <("${VIRSH[@]}" list --all --name 2>/dev/null | sort)
}
state_nets() {
  have virsh || return 0
  "${VIRSH[@]}" net-list --all 2>/dev/null | awk 'NR>2 && NF{print $1, $2, $3}' | sort
}
state_serve() {
  have tailscale || return 0
  have jq || return 0
  tailscale serve status --json 2>/dev/null | jq -r '(.Web // {}) | to_entries[] | .key as $k | (.value.Handlers // {}) | to_entries[] | "\($k) \(.key) \(.value.Proxy // .value.Path // .value.Text // "other")"' 2>/dev/null | sort
}
state_units() {
  local u
  # archmoxd and archmox-proxy are left out: an upgrade restarts them on purpose.
  for u in archmox-serve archmox-guests libvirtd; do
    printf '%s %s\n' "$u" "$(systemctl show "$u.service" -p ActiveEnterTimestamp --value 2>/dev/null)"
  done
}
state_docker() {
  have docker || return 0
  docker ps --format '{{.Names}}' 2>/dev/null | sort
}

compare() { # compare <label> <name> <current command output file>
  local label="$1" name="$2" cur="$3"
  if [[ ! -f "$BASE/$name" ]]; then info "$label: no baseline file $name"; return; fi
  if diff -u "$BASE/$name" "$cur" >/dev/null 2>&1; then
    ok "$label unchanged since the baseline"
  else
    bad "$label differs from the baseline:"
    diff -u "$BASE/$name" "$cur" | sed '1,2d; s/^/         /'
  fi
}

# ---- version, package -------------------------------------------------------
section "Package and version"
pkgver=""
if have pacman && pkgver="$(pacman -Q archmox 2>/dev/null)"; then ok "package installed: $pkgver"; else bad "package archmox is not installed"; fi
if have archmox; then info "$(archmox version 2>&1 | head -n1)"; else bad "/usr/bin/archmox missing"; fi
if have archmoxd; then info "$(archmoxd version 2>&1 | head -n1)"; else bad "/usr/bin/archmoxd missing"; fi
for f in /usr/lib/archmox/archmox-serve /usr/share/libalpm/hooks/archmox-self.hook /usr/lib/systemd/system/archmoxd.service /usr/lib/systemd/system/archmox-proxy.service; do
  [[ -e "$f" ]] || bad "package file missing: $f"
done
if [[ -d /usr/share/archmox/skills ]]; then info "agent skills installed: $(find /usr/share/archmox/skills -maxdepth 1 -mindepth 1 -type d -printf '%f ' 2>/dev/null)"; fi

# ---- units ------------------------------------------------------------------
section "Units"
for u in archmoxd archmox-proxy; do
  act="$(systemctl is-active "$u.service" 2>/dev/null)"
  en="$(systemctl is-enabled "$u.service" 2>/dev/null)"
  if [[ "$act" == active ]]; then ok "$u active (enabled=$en)"; else bad "$u is $act (enabled=$en): journalctl -u $u -b"; fi
  res="$(systemctl show "$u.service" -p NRestarts --value 2>/dev/null)"
  if [[ -n "$res" && "$res" != 0 ]]; then wrn "$u restarted $res time(s) since it started (crash loop? see the journal)"; fi
done
sact="$(systemctl is-active archmox-serve.service 2>/dev/null)"
if [[ "$sact" == active ]]; then ok "archmox-serve active (enabled=$(systemctl is-enabled archmox-serve.service 2>/dev/null))"; else info "archmox-serve is $sact (the UI is not published on the tailnet, which is a valid state until the user asks for it)"; fi
gact="$(systemctl is-active archmox-guests.service 2>/dev/null)"
info "archmox-guests is $gact (enabled=$(systemctl is-enabled archmox-guests.service 2>/dev/null)); never stop it by hand: stopping runs 'node stopall'"
if [[ "$sact" == active ]]; then
  t="$(systemctl show archmox-serve.service -p ActiveEnterTimestamp --value 2>/dev/null)"
  info "archmox-serve has been active since: $t (an upgrade must not change this)"
fi
if cfgperm="$(stat -c '%U:%G %a' /etc/archmox/archmox.yaml 2>/dev/null)"; then
  if [[ "$cfgperm" == "root:archmox 640" ]]; then ok "config /etc/archmox/archmox.yaml is root:archmox 0640"; else bad "config is $cfgperm, expected root:archmox 640 (archmox-proxy cannot read it otherwise: systemd-tmpfiles --create, as root)"; fi
else
  info "config file not visible to $(id -un) (directory is 0750 root:archmox); permission check skipped"
fi
if [[ -S /run/archmox/archmoxd.sock ]]; then
  ok "daemon socket present ($(stat -c '%U:%G %a' /run/archmox/archmoxd.sock))"
else
  info "daemon socket not visible to $(id -un) (/run/archmox is 0750 root:archmox): API is checked through the tailnet URL"
fi
if [[ -S "$SOCK_PROXY" ]]; then ok "proxy socket present"; fi
if have journalctl; then
  if errs="$(journalctl -u archmoxd -u archmox-proxy -p err --since '-1h' --no-pager -q 2>/dev/null)"; then
    n="$(printf '%s' "$errs" | grep -c .)"
    if [[ "$n" -eq 0 ]]; then ok "no error-level journal lines for archmoxd/archmox-proxy in the last hour"; else wrn "$n error-level journal line(s) in the last hour; last: $(printf '%s\n' "$errs" | tail -n1)"; fi
  fi
fi

# ---- tailscale serve entry ----------------------------------------------------
section "tailscale serve"
if have tailscale && have jq; then
  tsj="$(tailscale status --json --peers=false 2>/dev/null)"
  dns="$(jq -r '.Self.DNSName // "" | rtrimstr(".")' <<<"$tsj" 2>/dev/null)"
  tsstate="$(jq -r '.BackendState // ""' <<<"$tsj" 2>/dev/null)"
  if [[ "$tsstate" == Running ]]; then ok "Tailscale Running as ${dns:-?}"; else bad "Tailscale BackendState='${tsstate:-unknown}'"; fi
  sv="$(state_serve)"
  target="$(printf '%s\n' "$sv" | awk -v p=":$PORT " 'index($0, p) {print $3; exit}')"
  if [[ -z "$target" ]]; then
    if [[ "$sact" == active ]]; then bad "archmox-serve is active but port $PORT has no serve entry"; else info "no serve entry on port $PORT"; fi
  elif [[ "$target" == *"$SOCK_PROXY" ]]; then
    ok "serve entry https:$PORT -> $target"
  else
    bad "port $PORT serves '$target', not the archmox proxy socket"
  fi
  others="$(printf '%s\n' "$sv" | awk -v p=":$PORT " 'index($0, p) == 0 {split($1, a, ":"); print a[length(a)]}' | sort -un | tr '\n' ' ')"
  info "other serve ports (not ours, must stay as they are): ${others:-none}"
else
  wrn "tailscale or jq missing; serve checks skipped"
fi

# ---- API ----------------------------------------------------------------------
section "API and auth"
[[ -z "$URL" && -n "${dns:-}" ]] && URL="https://$dns:$PORT"
api() { # api <path>: GET /api/v1<path> through the tailnet URL
  [[ -n "$URL" ]] || return 1
  curl -sS -m 10 -H 'Accept: application/json' "$URL/api/v1$1" 2>/dev/null
}
node=""
if have curl && have jq && [[ -n "$URL" ]]; then
  if v="$(api /version)" && jq -e .version >/dev/null 2>&1 <<<"$v"; then
    node="$(jq -r .node <<<"$v")"
    ok "GET $URL/api/v1/version -> archmox $(jq -r .version <<<"$v") ($(jq -r .commit <<<"$v")) api $(jq -r .api <<<"$v") node $node"
    if [[ -n "$pkgver" ]]; then
      pv="${pkgver#archmox }"; pv="${pv%-*}"
      if [[ "$(jq -r .version <<<"$v")" == "$pv" ]]; then ok "running daemon version matches the installed package ($pv)"; else wrn "daemon runs $(jq -r .version <<<"$v") but the package is $pv: archmoxd was not restarted after the upgrade?"; fi
    fi
  else
    bad "no valid answer from $URL/api/v1/version (serve not up, proxy down, or this device is not allowed by the tailnet policy)"
  fi
  if me="$(api /access/me)" && jq -e .userid >/dev/null 2>&1 <<<"$me"; then
    nperm="$(jq -r '[.permissions["/"] // [] | .[]] | length' <<<"$me")"
    ok "auth: $(jq -r .userid <<<"$me") via $(jq -r .method <<<"$me"), $nperm privileges on /"
    if [[ "$(jq -r .method <<<"$me")" != tailscale ]]; then wrn "expected method 'tailscale' (is this request coming from a user-owned tailnet device?)"; fi
  else
    msg="$(jq -r '.message // .code // empty' 2>/dev/null <<<"${me:-}")"
    bad "auth: GET /access/me failed${msg:+ ($msg)}: tailnet user not mapped in auth.tailscale.users (autocreate is off), or a tagged device (tagged devices carry no identity)"
  fi
  if cs="$(api /cluster/status)" && jq -e .mode >/dev/null 2>&1 <<<"$cs"; then
    mode="$(jq -r .mode <<<"$cs")"; q="$(jq -r .quorate <<<"$cs")"; nn="$(jq -r '.nodes | length' <<<"$cs")"
    if [[ "$q" == true ]]; then ok "cluster: mode=$mode quorate=true nodes=$nn leader=$(jq -r .leader <<<"$cs")"; else bad "cluster: mode=$mode quorate=$q (writes fail with no_quorum)"; fi
    off="$(jq -r '.nodes[] | select(.online|not) | .node' <<<"$cs" | tr '\n' ' ')"
    if [[ -n "$off" ]]; then wrn "nodes offline: $off"; fi
  else
    bad "GET /cluster/status failed"
  fi
  if [[ -n "$node" ]]; then
    if st="$(api "/nodes/$node/storage")" && jq -e 'type=="array"' >/dev/null 2>&1 <<<"$st"; then
      info "storages on $node: $(jq -r '[.[] | .storage] | join(", ")' <<<"$st")"
    fi
    if jb="$(api /cluster/backup)" && jq -e 'type=="array"' >/dev/null 2>&1 <<<"$jb"; then
      info "backup jobs: $(jq -r 'if length==0 then "none" else [.[] | "\(.id)(\(if .enabled then "on" else "off" end))"] | join(", ") end' <<<"$jb")"
    fi
  fi
else
  wrn "curl, jq or the tailnet DNS name missing: API checks skipped"
fi
if have archmox && archmox version >/dev/null 2>&1; then
  ok "daemon socket answers 'archmox version' directly (this user is root or in group archmox)"
fi

# ---- guests and the rest of the host -------------------------------------------
section "Guests and host (should be untouched)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
state_guests >"$tmp/guests.txt"
state_nets >"$tmp/nets.txt"
state_serve >"$tmp/serve.txt"
state_units >"$tmp/units.txt"
state_docker >"$tmp/docker.txt"
if [[ -s "$tmp/guests.txt" ]]; then
  while read -r l; do info "guest: $l"; done <"$tmp/guests.txt"
else
  info "no libvirt domains visible (or virsh not usable by $(id -un))"
fi
if [[ -s "$tmp/nets.txt" ]]; then info "libvirt networks: $(tr '\n' ';' <"$tmp/nets.txt")"; fi

if [[ -n "$BASE" ]]; then
  # The PID is part of the guest line: the same QEMU process must still run.
  compare "libvirt domains (id, state, autostart, QEMU pid)" guests.txt "$tmp/guests.txt"
  compare "libvirt networks" nets.txt "$tmp/nets.txt"
  compare "tailscale serve entries" serve.txt "$tmp/serve.txt"
  compare "unit start times (archmox-serve and libvirtd must not have restarted)" units.txt "$tmp/units.txt"
  compare "Docker containers" docker.txt "$tmp/docker.txt"
else
  info "no --baseline given: the above is a listing, not a comparison (take one first with --save DIR)"
fi

if [[ -n "$SAVE" ]]; then
  if mkdir -p "$SAVE" && cp "$tmp"/*.txt "$SAVE"/; then info "snapshot written to $SAVE (guests, nets, serve, units, docker)"; else bad "cannot write the snapshot to $SAVE"; fi
fi

section "Summary"
printf 'PASS=%d WARN=%d FAIL=%d (read-only: nothing was changed)\n' "$pass" "$warn" "$fail"
if [[ "$fail" -gt 0 ]]; then
  echo "Verification FAILED: see the FAIL lines and references/troubleshooting.md."
  exit 1
fi
echo "Verification passed."
exit 0
