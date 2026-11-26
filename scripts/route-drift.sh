#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
# route-drift.sh: compare the routes archmoxd registers with api/openapi.yaml.
#
#   ERROR    a route is implemented but missing from the spec (exit 1)
#   WARNING  the spec lists an operation that is not implemented yet
#
# Path parameter names are ignored ({vmid} == {id}); spec paths under
# /peer/ and operations tagged "peer" (the forwarded /api/v1/{path}) are
# the cluster port API and are not served under /api/v1.
#
# Usage: scripts/route-drift.sh [--routes FILE] [--spec FILE] [--quiet]
#   --routes FILE  use a saved `archmoxd routes` listing instead of running it
#   --quiet        print only errors and the summary
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
spec=$repo/api/openapi.yaml
routes_file=""
quiet=0
while [ $# -gt 0 ]; do
	case "$1" in
	--routes) routes_file=$2; shift 2 ;;
	--spec) spec=$2; shift 2 ;;
	--quiet) quiet=1; shift ;;
	-h | --help) sed -n '2,13p' "$0"; exit 0 ;;
	*) echo "unknown argument $1" >&2; exit 2 ;;
	esac
done

[ -n "$routes_file" ] && routes_file=$(realpath "$routes_file")
spec=$(realpath "$spec")
cd "$repo"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

if [ -z "$routes_file" ]; then
	routes_file=$tmp/routes.txt
	# The routes subcommand builds every module with an in-memory store; it
	# needs no root and touches nothing on the host.
	printf 'version: 1\nnode: {name: drift}\n' >"$tmp/cfg.yaml"
	go run ./cmd/archmoxd routes --config "$tmp/cfg.yaml" >"$routes_file"
fi

python3 - "$spec" "$routes_file" "$quiet" <<'EOF'
import re, sys, yaml

spec_path, routes_path, quiet = sys.argv[1], sys.argv[2], sys.argv[3] == "1"
norm = lambda p: re.sub(r"\{[^}]*\}", "{}", p.rstrip("/") or "/")

with open(spec_path) as f:
    spec = yaml.safe_load(f)
methods = {"get", "post", "put", "delete", "patch"}
in_spec = {}
for path, ops in (spec.get("paths") or {}).items():
    if path.startswith("/peer/"):
        continue
    for m in ops:
        # Operations tagged "peer" are served on the cluster port only
        # (e.g. /api/v1/{path}, the forwarded API), never under /api/v1.
        if m in methods and "peer" not in (ops[m].get("tags") or []):
            in_spec[(m.upper(), norm(path))] = path

implemented = {}
with open(routes_path) as f:
    for line in f:
        parts = line.split()
        if len(parts) != 2:
            continue
        method, path = parts
        path = path.removeprefix("/api/v1")
        implemented[(method, norm(path))] = path

errors = sorted(k for k in implemented if k not in in_spec)
missing = sorted(k for k in in_spec if k not in implemented)
for m, p in errors:
    print(f"ERROR    {m:6} {implemented[(m, p)]}  implemented but not in {spec_path}")
if not quiet:
    for m, p in missing:
        print(f"WARNING  {m:6} {in_spec[(m, p)]}  in the spec but not implemented")
print(f"route drift: {len(implemented)} implemented, {len(in_spec)} in spec, "
      f"{len(errors)} error(s), {len(missing)} not implemented yet")
sys.exit(1 if errors else 0)
EOF
