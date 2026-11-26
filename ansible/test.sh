#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
#
# Collection tests, all inside the container (nothing touches the host):
#   ansible/test.sh            unit tests + yamllint + syntax checks + ansible-test sanity
#   ansible/test.sh unit       only the unit tests (fast)
#   ansible/test.sh sanity     only ansible-test sanity
set -euo pipefail
repo="$(cd "$(dirname "$0")/.." && pwd)"
image="${ARCHMOX_ANSIBLE_IMAGE:-archmox-ansible}"
docker image inspect "$image" >/dev/null 2>&1 || docker build -t "$image" "$repo/ansible/docker"
what="${1:-all}"

# Work on a copy so caches/bytecode never land in the checkout; the fake
# daemon uses unix sockets under /tmp inside the container.
exec docker run --rm -v "$repo:/src:ro" --entrypoint bash "$image" -c '
set -euo pipefail
what="'"$what"'"
mkdir -p /tmp/ac/ansible_collections/archmox
cp -r /src/ansible/collections/ansible_collections/archmox/platform /tmp/ac/ansible_collections/archmox/
mkdir -p /tmp/play && cp -r /src/ansible/playbooks /src/ansible/inventory.example.yml /tmp/play/
cd /tmp/ac/ansible_collections/archmox/platform
export ANSIBLE_COLLECTIONS_PATH=/tmp/ac:/usr/share/ansible/collections PYTHONDONTWRITEBYTECODE=1 PYTHONPATH=/tmp/ac
rc=0
if [[ $what == all || $what == unit ]]; then
  echo "== unit tests"; python -m pytest -q -p no:cacheprovider tests/unit || rc=1
fi
if [[ $what == all ]]; then
  echo "== yamllint"
  yamllint -d "{extends: relaxed, rules: {line-length: {max: 200}}}" roles galaxy.yml meta /tmp/play || rc=1
  echo "== playbook syntax"
  cp /tmp/play/inventory.example.yml /tmp/play/inventory.yml
  echo "== collection build"
  ansible-galaxy collection build --force --output-path /tmp/build . | tail -1 || rc=1
  echo "== role rendering"
  ansible-playbook -i localhost, -c local tests/render.yml 2>&1 | tail -12 || rc=1
  for pb in /tmp/play/playbooks/*.yml; do
    ansible-playbook -i /tmp/play/inventory.yml -e new_node=node2 --syntax-check "$pb" >/dev/null && echo "ok $(basename "$pb")" || { echo "FAILED $pb"; rc=1; }
  done
fi
if [[ $what == all || $what == sanity ]]; then
  echo "== ansible-test sanity"
  ansible-test sanity --local --python 3.13 || rc=1
fi
exit $rc
'
