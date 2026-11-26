#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
#
# archmox host-readiness report. READ-ONLY: it installs nothing, starts nothing,
# writes nothing, never needs root and never calls sudo. Things only root can
# see (ufw rules, /etc/archmox, iptables) are reported as INFO "not visible".
#
#   preflight.sh [--repo DIR] [--port N]
#
#   --repo DIR   archmox checkout (to look for a built package); default: the
#                checkout this script lives in, when there is one
#   --port N     the tailscale serve HTTPS port archmox would use (default 8006)
#
# Output: one line per check, "[PASS|WARN|FAIL|INFO] text", then a summary.
# Exit status: 0 when nothing FAILed, 1 otherwise, 2 for a usage error.
set -u
export LC_ALL=C

PORT=8006
REPO=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --repo) REPO="${2:-}"; shift 2 ;;
    --port) PORT="${2:-}"; shift 2 ;;
    -h|--help) sed -n '5,17p' "$0"; exit 0 ;;
    *) echo "usage: preflight.sh [--repo DIR] [--port N]" >&2; exit 2 ;;
  esac
done
[[ "$PORT" =~ ^[0-9]+$ ]] || { echo "preflight.sh: invalid port '$PORT'" >&2; exit 2; }
if [[ -z "$REPO" ]]; then
  REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." 2>/dev/null && pwd)"
fi

pass=0 warn=0 fail=0
ok()   { printf '[PASS] %s\n' "$*"; pass=$((pass + 1)); }
wrn()  { printf '[WARN] %s\n' "$*"; warn=$((warn + 1)); }
bad()  { printf '[FAIL] %s\n' "$*"; fail=$((fail + 1)); }
info() { printf '[INFO] %s\n' "$*"; }
have() { command -v "$1" >/dev/null 2>&1; }
section() { printf '\n== %s ==\n' "$*"; }

# Ports archmox-serve refuses (packaging/libexec/archmox-serve).
RESERVED_PORTS="443 8443 8444 8445 10000"

section "Platform"
if [[ -r /etc/os-release ]]; then
  # shellcheck disable=SC1091
  . /etc/os-release
  case " ${ID:-} ${ID_LIKE:-} " in
    *" arch "*) ok "Arch-based OS: ${PRETTY_NAME:-$ID}" ;;
    *) bad "not Arch Linux (ID=${ID:-?} ID_LIKE=${ID_LIKE:-?}); archmox runs on Arch only" ;;
  esac
else
  bad "/etc/os-release not readable"
fi
if have pacman; then ok "pacman present"; else bad "pacman missing"; fi
if [[ "$(uname -m)" == x86_64 ]]; then ok "architecture x86_64"; else bad "architecture $(uname -m) (package is x86_64 only)"; fi
info "kernel $(uname -r), user $(id -un) (uid $(id -u)); groups: $(id -Gn)"
if [[ "$(id -u)" -eq 0 ]]; then info "running as root (this script does not need it)"; fi

section "Virtualization"
if grep -qE '(vmx|svm)' /proc/cpuinfo 2>/dev/null; then ok "CPU virtualization flag present (vmx/svm)"; else bad "no vmx/svm flag in /proc/cpuinfo (VT-x/AMD-V off in firmware?)"; fi
if [[ -e /dev/kvm ]]; then
  ok "/dev/kvm exists ($(stat -c '%U:%G %a' /dev/kvm))"
  if [[ -r /dev/kvm && -w /dev/kvm ]]; then info "this user can open /dev/kvm"; else info "this user cannot open /dev/kvm (fine: libvirt/QEMU open it, not archmox)"; fi
else
  bad "/dev/kvm missing: load kvm_intel or kvm_amd, or enable virtualization in firmware"
fi
for u in libvirtd virtqemud; do
  if systemctl is-active --quiet "$u.service" 2>/dev/null; then ok "$u.service active"; libvirt_unit=$u; fi
done
[[ -z "${libvirt_unit:-}" ]] && bad "neither libvirtd.service nor virtqemud.service is active (archmoxd needs libvirt)"
if have virsh; then
  if out="$(virsh -c qemu:///system list --all 2>&1)"; then
    n=$(printf '%s\n' "$out" | awk 'NR>2 && NF{c++} END{print c+0}')
    ok "virsh qemu:///system reachable; $n domain(s)"
    printf '%s\n' "$out" | awk 'NR>2 && NF{printf "       domain: %s (%s)\n", $2, $3 (NF>3? " " $4 : "")}'
    nets="$(virsh -c qemu:///system net-list --all --name 2>/dev/null | awk 'NF' | tr '\n' ' ')"
    info "libvirt networks: ${nets:-none}"
    info "these domains and networks are adoption candidates (references/adopt.md); never adopt without approval"
  else
    info "virsh qemu:///system not usable as $(id -un) (add to group libvirt, or use sudo): ${out%%$'\n'*}"
  fi
else
  wrn "virsh not found (libvirt client tools missing)"
fi

section "Packages (pacman -Q)"
runtime=(libvirt qemu-base edk2-ovmf swtpm dnsmasq nftables iptables-nft tailscale jq lxc lxcfs btrfs-progs pam)
optional=(lvm2 nfs-utils smartmontools qemu-guest-agent)
build=(go nodejs npm git)
if have pacman; then
  missing=()
  for p in "${runtime[@]}"; do pacman -Q "$p" >/dev/null 2>&1 || missing+=("$p"); done
  if [[ ${#missing[@]} -eq 0 ]]; then ok "all runtime dependencies installed"; else wrn "runtime dependencies missing (pacman -U pulls them in; root): ${missing[*]}"; fi
  for p in "${optional[@]}"; do
    if pacman -Q "$p" >/dev/null 2>&1; then info "optional $p installed"; else info "optional $p not installed"; fi
  done
  if ! pacman -Q lvm2 >/dev/null 2>&1; then
    info "installing lvm2 (LVM-thin storage) rebuilds the initramfs and the bootloader entries (limine): do it deliberately, with approval"
  fi
  if pacman -Q archmox >/dev/null 2>&1; then info "archmox already installed: $(pacman -Q archmox); this is an upgrade, not a first install"; else info "archmox not installed"; fi
  bmissing=()
  for p in "${build[@]}"; do have "$p" || pacman -Q "$p" >/dev/null 2>&1 || bmissing+=("$p"); done
  have makepkg || bmissing+=(makepkg)
  if [[ ${#bmissing[@]} -eq 0 ]]; then ok "build tools present (go nodejs npm git makepkg)"; else info "build tools missing (only needed to build from source): ${bmissing[*]}"; fi
fi
if have go; then
  gv="$(go env GOVERSION 2>/dev/null | sed 's/^go//; s/-.*//')"
  gmin="$(awk '/^go /{print $2; exit}' "$REPO/go.mod" 2>/dev/null)"
  if [[ -n "$gv" && -n "$gmin" ]] && [[ "$(printf '%s\n%s\n' "$gmin" "$gv" | sort -V | head -n1)" == "$gmin" ]]; then ok "go $gv >= $gmin (go.mod)"; else wrn "go ${gv:-?} may be older than go.mod's ${gmin:-?}"; fi
fi

section "Tailscale"
if systemctl is-active --quiet tailscaled.service 2>/dev/null; then ok "tailscaled.service active"; else bad "tailscaled.service not active"; fi
if have tailscale && have jq; then
  if st="$(tailscale status --json --peers=false 2>/dev/null)" && [[ -n "$st" ]]; then
    state="$(jq -r '.BackendState // "?"' <<<"$st")"
    dns="$(jq -r '.Self.DNSName // "" | rtrimstr(".")' <<<"$st")"
    tags="$(jq -r '(.Self.Tags // []) | join(",")' <<<"$st")"
    if [[ "$state" == Running ]]; then ok "Tailscale logged in and Running as ${dns:-?}"; else bad "Tailscale BackendState=$state (log in first; archmox never runs tailscale up on a node)"; fi
    if [[ -n "$tags" ]]; then info "node tags: $tags"; else info "node is untagged (fine for a single node; tag:archmox is needed for a node that others must discover)"; fi
    ver="$(jq -r '.Version // ""' <<<"$st")"; [[ -n "$ver" ]] && info "tailscale $ver"
  else
    bad "tailscale status failed (no access to tailscaled? you may need to be the operator: tailscale set --operator, or use sudo)"
  fi
  if sv="$(tailscale serve status --json 2>/dev/null)" && [[ -n "$sv" ]]; then
    ports="$(jq -r '(.Web // {}) | keys[] | sub(".*:"; "")' <<<"$sv" 2>/dev/null | sort -n | tr '\n' ' ')"
    info "tailscale serve HTTPS ports in use: ${ports:-none}"
    target="$(jq -r --arg p ":$PORT" '(.Web // {}) | to_entries[] | select(.key|endswith($p)) | .value.Handlers // {} | to_entries[] | (.value.Proxy // .value.Path // .value.Text // "other")' <<<"$sv" 2>/dev/null | head -n1)"
    if [[ " $RESERVED_PORTS " == *" $PORT "* ]]; then
      bad "port $PORT is reserved by archmox-serve (${RESERVED_PORTS}); pick another tailscale.serve.https_port"
    elif [[ -z "$target" ]]; then
      ok "serve port $PORT is free"
    elif [[ "$target" == *"/run/archmox/proxy/proxy.sock" ]]; then
      ok "serve port $PORT already serves the archmox proxy"
    else
      bad "serve port $PORT already serves '$target' (not archmox): choose another port; never serve reset"
    fi
    for p in 443 8443 8444 8445 10000; do
      [[ " $ports " == *" $p "* ]] && info "port $p is served by something else: leave it alone"
    done
  else
    info "tailscale serve status not readable (needs operator rights); the port check was skipped"
  fi
fi
if have ss; then
  listen="$(ss -Hltn 2>/dev/null | awk '{print $4}' | grep -E ":(8007)$" | head -n1)"
  if [[ -n "$listen" ]]; then info "something listens on :8007 ($listen): archmoxd cluster port, or a conflict if archmox is not installed"; else info "nothing listens on :8007 (archmoxd opens it on the Tailscale IP when it runs)"; fi
fi

section "Firewall, Docker, network"
if systemctl is-active --quiet ufw.service 2>/dev/null; then
  info "ufw active: ssh may be rate limited (use ONE multiplexed ssh connection); new bridges need network.ufw_allow_bridges; a second node needs 'ufw allow in on tailscale0 to any port 8007 proto tcp'"
  info "ufw rules are only visible to root; nothing was read"
else
  info "ufw not active"
fi
if systemctl is-active --quiet nftables.service 2>/dev/null; then info "nftables.service active: archmox firewall.enabled stays false unless asked"; fi
if systemctl is-active --quiet docker.service 2>/dev/null; then
  info "Docker active: FORWARD policy is DROP; archmox adds DOCKER-USER accepts only for bridges it creates (network.docker_compat); never touch Docker"
  have docker && docker ps --format '       container: {{.Names}}' 2>/dev/null | head -n 20
fi
for u in libvirt-docker-forward.service libvirt-guests.service; do
  systemctl cat "$u" >/dev/null 2>&1 && info "$u: $(systemctl is-active "$u" 2>/dev/null)"
done
if have ip; then
  up="$(ip -o route show default 2>/dev/null | awk '{for(i=1;i<NF;i++) if($i=="dev"){print $(i+1)}}' | sort -u | tr '\n' ' ')"
  info "uplink NIC(s): ${up:-none}: never enslave it to a bridge, never touch its connection"
fi
if systemctl is-active --quiet NetworkManager.service 2>/dev/null; then info "network backend: NetworkManager"; elif systemctl is-active --quiet systemd-networkd.service 2>/dev/null; then info "network backend: systemd-networkd"; fi

section "Storage, subuid"
for d in /var/lib/archmox /var/lib/libvirt/images /var/lib/lxc; do
  [[ -e "$d" ]] || { [[ "$d" == /var/lib/archmox ]] && info "$d does not exist yet (tmpfiles creates it on install)"; continue; }
  fs="$(findmnt -n -o FSTYPE -T "$d" 2>/dev/null)"
  free="$(df -h --output=avail "$d" 2>/dev/null | tail -n1 | tr -d ' ')"
  info "$d: filesystem ${fs:-?}, ${free:-?} free"
  if [[ "$fs" == btrfs && -d "$d" ]]; then
    attr="$(lsattr -d "$d" 2>/dev/null | awk '{print $1}')"
    if [[ "$attr" == *C* ]]; then
      info "$d is nodatacow (+C)"
    elif [[ "$d" == /var/lib/libvirt/images ]]; then
      info "$d is copy-on-write: existing images are NOT converted; adopt it as a storage with nocow: false"
    else
      info "$d is copy-on-write (archmox sets +C on new image dirs while empty)"
    fi
  fi
done
if [[ -r /etc/subuid && -r /etc/subgid ]]; then
  if grep -q '^root:' /etc/subuid && grep -q '^root:' /etc/subgid; then ok "root has subuid and subgid ranges (unprivileged LXC containers)"; else wrn "root has no subuid/subgid range; archmoxd appends one on the first unprivileged container (its unit may write /etc/subuid and /etc/subgid), check the result"; fi
fi

section "Existing archmox install"
if have pacman && pacman -Q archmox >/dev/null 2>&1; then
  for u in archmoxd archmox-proxy archmox-serve archmox-guests; do
    printf '[INFO] %-16s active=%s enabled=%s\n' "$u" "$(systemctl is-active "$u.service" 2>/dev/null)" "$(systemctl is-enabled "$u.service" 2>/dev/null)"
  done
  if [[ -e /etc/archmox/archmox.yaml ]]; then
    perm="$(stat -c '%U:%G %a' /etc/archmox/archmox.yaml 2>/dev/null)"
    if [[ "$perm" == "root:archmox 640" ]]; then ok "/etc/archmox/archmox.yaml is root:archmox 0640"; else bad "/etc/archmox/archmox.yaml is $perm, expected 'root:archmox 640' (archmox-proxy cannot read it otherwise; fix: systemd-tmpfiles --create)"; fi
  else
    info "/etc/archmox/archmox.yaml not visible to this user (directory is 0750 root:archmox) or missing"
  fi
fi
if [[ -n "$REPO" && -d "$REPO/packaging" ]]; then
  pk="$(find "$REPO/packaging" -maxdepth 1 -name 'archmox-*.pkg.tar.zst' 2>/dev/null | sort | tail -n1)"
  if [[ -n "$pk" ]]; then info "built package: $pk"; else info "no built package in $REPO/packaging (build: cd packaging && makepkg -f)"; fi
fi

section "Summary"
printf 'PASS=%d WARN=%d FAIL=%d (read-only: nothing was changed)\n' "$pass" "$warn" "$fail"
if [[ "$fail" -gt 0 ]]; then
  echo "Not ready: fix the FAIL lines first."
  exit 1
fi
echo "Ready (review the WARN and INFO lines)."
exit 0
