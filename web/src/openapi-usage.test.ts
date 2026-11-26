// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Guard: the UI calls every /api/v1 operation of api/openapi.yaml (peer API excluded).
import { readdirSync, readFileSync, statSync } from "node:fs";
import { join, resolve } from "node:path";
import { parse } from "yaml";
import { describe, expect, it } from "vitest";

const SRC = resolve(__dirname);
const SPEC = resolve(__dirname, "../../api/openapi.yaml");

function sources(dir: string): string[] {
  return readdirSync(dir).flatMap((f) => {
    const p = join(dir, f);
    if (statSync(p).isDirectory()) return ["mocks", "test"].includes(f) ? [] : sources(p);
    return /\.(ts|tsx)$/.test(f) && !f.endsWith(".test.ts") && !f.endsWith(".test.tsx") && !f.endsWith(".d.ts") ? [readFileSync(p, "utf8")] : [];
  });
}

// Operations reached without the typed client: SSE, WebSockets and the XHR upload.
const OTHER: Record<string, RegExp> = {
  "get /events": /\/events`/,
  "get /nodes/{node}/termproxy/ws": /termproxy\/ws/,
  "get /nodes/{node}/qemu/{vmid}/termproxy/ws": /termproxy\/ws/,
  "get /nodes/{node}/lxc/{vmid}/termproxy/ws": /termproxy\/ws/,
  "get /nodes/{node}/qemu/{vmid}/vncwebsocket": /vncwebsocket/,
  "post /nodes/{node}/storage/{storage}/upload": /\/upload`/,
};

// Operations deliberately not in the UI: root-only CLI operations and the
// forwarded API on the cluster peer port.
const NOT_IN_UI = new Set(["post /cluster/recover", "post /nodes/{node}/qemu/{vmid}/monitor", "get /api/v1/{path}"]);

// Operations added by backend work packages after the UI was written
// (integration of 2026-11-26). Each needs a view; remove the entry when
// the UI calls it. Pools (WP-auth), firewall groups/ipsets/ruleset (WP-net).
const UI_TODO = new Set([
  "get /pools",
  "post /pools",
  "get /pools/{poolid}",
  "put /pools/{poolid}",
  "delete /pools/{poolid}",
  "get /cluster/firewall/groups",
  "post /cluster/firewall/groups",
  "get /cluster/firewall/groups/{group}",
  "post /cluster/firewall/groups/{group}",
  "delete /cluster/firewall/groups/{group}",
  "put /cluster/firewall/groups/{group}/{pos}",
  "delete /cluster/firewall/groups/{group}/{pos}",
  "get /cluster/firewall/ipset",
  "post /cluster/firewall/ipset",
  "get /cluster/firewall/ipset/{name}",
  "post /cluster/firewall/ipset/{name}",
  "delete /cluster/firewall/ipset/{name}",
  "delete /cluster/firewall/ipset/{name}/{cidr}",
  "get /nodes/{node}/firewall/ruleset",
]);

const esc = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

describe("OpenAPI coverage", () => {
  it("every operation is used by the UI", () => {
    const spec = parse(readFileSync(SPEC, "utf8")) as { paths: Record<string, Record<string, unknown>> };
    const src = sources(SRC).join("\n");
    const missing: string[] = [];
    const stale: string[] = [];
    for (const [path, ops] of Object.entries(spec.paths)) {
      if (path.startsWith("/peer/")) continue;
      for (const method of Object.keys(ops).filter((m) => ["get", "post", "put", "delete"].includes(m))) {
        const key = `${method} ${path}`;
        const typed = new RegExp(`"${method}",\\s*"${esc(path)}"|fetchClient\\.${method.toUpperCase()}\\("${esc(path)}"`);
        const used = typed.test(src) || OTHER[key]?.test(src);
        if (used && UI_TODO.has(key)) stale.push(key);
        if (used || NOT_IN_UI.has(key) || UI_TODO.has(key)) continue;
        missing.push(key);
      }
    }
    expect(missing).toEqual([]);
    expect(stale, "UI_TODO entries the UI now uses: remove them").toEqual([]);
  });
});
