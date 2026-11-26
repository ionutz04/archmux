#!/usr/bin/env bash
# Run a playbook from the Ansible container against hosts over SSH.
#   ansible/run.sh [-K] [--check] playbooks/site.yml
# The repo is mounted at /work; your SSH agent/keys are forwarded read-only.
set -euo pipefail
repo="$(cd "$(dirname "$0")/.." && pwd)"
image="${ARCHMOX_ANSIBLE_IMAGE:-archmox-ansible}"
if ! docker image inspect "$image" >/dev/null 2>&1; then
  docker build -t "$image" "$repo/ansible/docker"
fi
args=(--rm -it --network host -v "$repo:/work" -v "$HOME/.ssh:/root/.ssh:ro")
if [[ -n "${SSH_AUTH_SOCK:-}" ]]; then
  args+=(-v "$SSH_AUTH_SOCK:/ssh-agent" -e SSH_AUTH_SOCK=/ssh-agent)
fi
exec docker run "${args[@]}" "$image" -i inventory.yml "$@"
