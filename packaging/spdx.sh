#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
#
# Add (default) or verify (--check) SPDX license headers on source files.
# Idempotent: files that already carry an SPDX line are left alone. It works
# on the repository this script lives in. New files from other work packages
# are picked up by simply re-running it (make spdx).
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
mode=add
[[ "${1:-}" == "--check" ]] && mode=check

id='SPDX-License-Identifier: AGPL-3.0-or-later'
copy='Copyright (C) archmox contributors'
missing=0

list_files() {
  find . \( -name .git -o -name .claude -o -name node_modules -o -name vendor \
            -o -path ./packaging/src -o -path ./packaging/pkg -o -path ./bin \
            -o -path ./web/src/api/schema.d.ts -o -path ./web/dist -o -path ./web/dist-mock \) -prune -o \
       -type f \( -name '*.go' -o -name '*.ts' -o -name '*.tsx' -o -name '*.py' -o -name '*.sh' \) -print | sort
}

while IFS= read -r f; do
  if head -n 5 "$f" | grep -q 'SPDX-License-Identifier'; then continue; fi
  if [[ $mode == check ]]; then
    echo "missing SPDX header: $f"
    missing=1
    continue
  fi
  case "$f" in
    *.go|*.ts|*.tsx) hdr="// $id"$'\n'"// $copy"$'\n'$'\n'; hash=0 ;;
    *)               hdr="# $id"$'\n'"# $copy"$'\n'; hash=1 ;;
  esac
  tmp="$(mktemp)"
  if [[ $hash == 1 && "$(head -c2 "$f")" == '#!' ]]; then
    { head -n1 "$f"; printf '%s' "$hdr"; tail -n +2 "$f"; } > "$tmp"
  else
    { printf '%s' "$hdr"; cat "$f"; } > "$tmp"
  fi
  cat "$tmp" > "$f"
  rm -f "$tmp"
  echo "added: $f"
done < <(list_files)
exit $missing
