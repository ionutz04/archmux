#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
#
# Run Ansible from a container that targets the host(s) over SSH. Nothing is
# installed on the workstation.
#
#   ansible/run.sh [-K] [--check --diff] playbooks/site.yml        ansible-playbook
#   ansible/run.sh --shell                                          shell in the container
#   ansible/run.sh --test                                           unit tests + sanity (ansible/test.sh)
#   ansible/run.sh --build                                          (re)build the image
#
# The repo is mounted at /work. Your ~/.ssh is mounted read-only and the SSH
# agent is forwarded when SSH_AUTH_SOCK is set. Use -K to be asked for the
# sudo (become) password. Inventory: ansible/inventory.yml (copy of
# inventory.example.yml). Env: ARCHMOX_ANSIBLE_IMAGE (default archmox-ansible).
set -euo pipefail
repo="$(cd "$(dirname "$0")/.." && pwd)"
image="${ARCHMOX_ANSIBLE_IMAGE:-archmox-ansible}"

build() { docker build -t "$image" "$repo/ansible/docker"; }

case "${1:-}" in
  --build) build; exit 0 ;;
  --test)  shift; exec "$repo/ansible/test.sh" "$@" ;;
esac
if ! docker image inspect "$image" >/dev/null 2>&1; then build; fi

args=(--rm --network host -v "$repo:/work" -v "$HOME/.ssh:/root/.ssh:ro")
[[ -t 0 && -t 1 ]] && args+=(-it)
if [[ -n "${SSH_AUTH_SOCK:-}" && -S "${SSH_AUTH_SOCK}" ]]; then
  args+=(-v "$SSH_AUTH_SOCK:/ssh-agent" -e SSH_AUTH_SOCK=/ssh-agent)
fi
if [[ "${1:-}" == "--shell" ]]; then
  exec docker run "${args[@]}" --entrypoint bash "$image"
fi
# Inventory comes from ansible.cfg (ansible/inventory.yml).
exec docker run "${args[@]}" "$image" "$@"
