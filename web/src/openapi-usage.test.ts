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

const esc = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

describe("OpenAPI coverage", () => {
  it("every operation is used by the UI", () => {
    const spec = parse(readFileSync(SPEC, "utf8")) as { paths: Record<string, Record<string, unknown>> };
    const src = sources(SRC).join("\n");
    const missing: string[] = [];
    for (const [path, ops] of Object.entries(spec.paths)) {
      if (path.startsWith("/peer/")) continue;
      for (const method of Object.keys(ops).filter((m) => ["get", "post", "put", "delete"].includes(m))) {
        const key = `${method} ${path}`;
        const typed = new RegExp(`"${method}",\\s*"${esc(path)}"|fetchClient\\.${method.toUpperCase()}\\("${esc(path)}"`);
        if (typed.test(src) || OTHER[key]?.test(src)) continue;
        missing.push(key);
      }
    }
    expect(missing).toEqual([]);
  });
});
