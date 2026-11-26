// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Contract test: every GET answered by the MSW mock (both data sets) must
// match the response schema of api/openapi.yaml for the status it returns.
// Objects with declared `properties` are closed here (a field the spec does
// not declare is drift), unless the schema sets additionalProperties. The Go
// types in internal/api are the source of truth: when this fails, fix the
// spec to match Go, then the mock to match the spec.
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { parse } from "yaml";
import { describe, expect, it } from "vitest";
import { NODE, db, resetDB, type Scenario } from "./mocks/db";

type Schema = Record<string, unknown>;
interface Spec {
  paths: Record<string, Record<string, { parameters?: Schema[]; responses?: Record<string, Schema> } | Schema[]>>;
  components: { schemas: Record<string, Schema>; responses: Record<string, Schema>; parameters: Record<string, Schema> };
}

const spec = parse(readFileSync(resolve(__dirname, "../../api/openapi.yaml"), "utf8")) as Spec;

function deref<T = Schema>(s: Schema): T {
  let cur = s;
  while (cur && typeof cur.$ref === "string") {
    const parts = (cur.$ref as string).replace(/^#\//, "").split("/");
    cur = parts.reduce<Schema>((o, k) => o[k] as Schema, spec as unknown as Schema);
  }
  return cur as T;
}

/** Minimal JSON Schema (OpenAPI 3.1 subset) validator; returns error strings. */
function validate(schema: Schema | boolean | undefined, v: unknown, path = "$"): string[] {
  if (schema === undefined || schema === true) return [];
  if (schema === false) return [`${path}: not allowed`];
  const s = deref(schema);
  const errs: string[] = [];
  if (s.allOf) {
    // allOf members are merged for the closed-object check below.
    const parts = (s.allOf as Schema[]).map((x) => deref(x));
    const merged: Schema = { type: "object", properties: Object.assign({}, ...parts.map((p) => p.properties ?? {})), required: parts.flatMap((p) => (p.required as string[]) ?? []) };
    const extra = parts.find((p) => p.additionalProperties !== undefined);
    if (extra) merged.additionalProperties = extra.additionalProperties;
    return validate(merged, v, path);
  }
  for (const k of ["oneOf", "anyOf"] as const) {
    if (s[k]) {
      const ok = (s[k] as Schema[]).some((x) => validate(x, v, path).length === 0);
      if (!ok) errs.push(`${path}: matches no ${k} alternative (${JSON.stringify(v)?.slice(0, 80)})`);
      return errs;
    }
  }
  if (v === null) {
    const types = ([] as unknown[]).concat(s.type ?? []);
    if (types.includes("null") || s.nullable) return [];
    return [`${path}: null`];
  }
  const types = ([] as string[]).concat((s.type as string | string[] | undefined) ?? []).filter((t) => t !== "null");
  if (types.length) {
    const actual = Array.isArray(v) ? "array" : typeof v === "number" ? (Number.isInteger(v) ? "integer" : "number") : typeof v;
    const fits = types.some((t) => t === actual || (t === "number" && actual === "integer"));
    if (!fits) return [`${path}: expected ${types.join("|")}, got ${actual} (${JSON.stringify(v)?.slice(0, 60)})`];
  }
  if (s.enum && !(s.enum as unknown[]).includes(v)) errs.push(`${path}: ${JSON.stringify(v)} not in enum ${JSON.stringify(s.enum)}`);
  if (s.const !== undefined && s.const !== v) errs.push(`${path}: expected const ${JSON.stringify(s.const)}`);
  if (Array.isArray(v)) {
    v.forEach((x, i) => errs.push(...validate(s.items as Schema | undefined, x, `${path}[${i}]`)));
  } else if (v && typeof v === "object") {
    const props = (s.properties ?? {}) as Record<string, Schema>;
    const obj = v as Record<string, unknown>;
    for (const r of (s.required as string[] | undefined) ?? []) if (!(r in obj)) errs.push(`${path}.${r}: required but missing`);
    for (const [k, x] of Object.entries(obj)) {
      if (x === undefined) continue;
      if (k in props) errs.push(...validate(props[k], x, `${path}.${k}`));
      else if (s.additionalProperties !== undefined) errs.push(...validate(s.additionalProperties as Schema | boolean, x, `${path}.${k}`));
      else if (s.properties) errs.push(`${path}.${k}: not in the spec`);
    }
  }
  return errs;
}

// Paths the mock cannot or should not answer with JSON.
const SKIP = new Set(["/events", "/api/v1/{path}", "/nodes/{node}/termproxy/ws", "/nodes/{node}/qemu/{vmid}/termproxy/ws", "/nodes/{node}/lxc/{vmid}/termproxy/ws", "/nodes/{node}/qemu/{vmid}/vncwebsocket"]);

const QUERY: Record<string, string> = { timeframe: "hour", name: "linux", type: "user", disk: "/dev/nvme0n1", server: "nas.lan" };

/** Path parameter values per data set; a path whose parameters have no value there is skipped. */
function pathValues(scenario: Scenario, path: string): Record<string, string> | null {
  const upid = db.tasks[0]?.upid;
  const common: Record<string, string | undefined> = { node: NODE, storage: "local", userid: db.users[0]?.userid, roleid: "Administrator", realm: "pam", upid };
  if (scenario === "fresh") return fill(path, common);
  const guest = path.includes("/lxc/") ? "9100" : "9000";
  return fill(path, {
    ...common,
    vmid: guest,
    guesttype: "qemu",
    snapname: "fresh",
    volume: "local:iso/archlinux-2026.11.01-x86_64.iso",
    userid: path.includes("/tokens") ? "ionutz.jr@gmail.com@tailscale" : "root@pam",
    tokenid: "ansible",
    groupid: "admins",
    poolid: "lab",
    iface: "default",
    group: "webserver",
    name: "management",
    id: "nightly",
  });
}

function fill(path: string, vals: Record<string, string | undefined>): Record<string, string> | null {
  const out: Record<string, string> = {};
  for (const [, k] of path.matchAll(/\{(\w+)\}/g)) {
    if (vals[k] === undefined) return null;
    out[k] = vals[k]!;
  }
  return out;
}

interface Case {
  path: string;
  url: string;
  responses: Record<string, Schema>;
}

function cases(scenario: Scenario): Case[] {
  const out: Case[] = [];
  for (const [path, item] of Object.entries(spec.paths)) {
    const get = (item as Record<string, Schema>).get as { parameters?: Schema[]; responses?: Record<string, Schema> } | undefined;
    if (!get || SKIP.has(path) || path.startsWith("/peer/")) continue;
    const vals = pathValues(scenario, path);
    if (!vals) continue;
    const params = [...((item as { parameters?: Schema[] }).parameters ?? []), ...(get.parameters ?? [])].map((p) => deref<{ name: string; in: string; required?: boolean }>(p));
    const query = params.filter((p) => p.in === "query" && p.required).map((p) => `${p.name}=${encodeURIComponent(QUERY[p.name] ?? "x")}`);
    const url = `http://mock.test/api/v1${path.replace(/\{(\w+)\}/g, (_, k: string) => encodeURIComponent(vals[k]))}${query.length ? `?${query.join("&")}` : ""}`;
    out.push({ path, url, responses: get.responses ?? {} });
  }
  return out;
}

async function check(c: Case): Promise<string[]> {
  const r = await fetch(c.url);
  const resp = c.responses[String(r.status)] ?? c.responses[`${String(r.status)[0]}XX`] ?? c.responses.default;
  if (!resp) return [`GET ${c.path}: status ${r.status} is not documented (${(await r.text()).slice(0, 160)})`];
  const content = (deref(resp).content ?? {}) as Record<string, { schema?: Schema }>;
  const ctype = (r.headers.get("content-type") ?? "").split(";")[0];
  if (!ctype.includes("json")) return [];
  const media = content[ctype] ?? content["application/json"] ?? content["application/problem+json"];
  if (!media) return [`GET ${c.path}: ${r.status} ${ctype} has no schema in the spec`];
  const body = await r.json();
  return validate(media.schema, body).map((e) => `GET ${c.path} (${r.status}): ${e}`);
}

describe("mock responses match api/openapi.yaml", () => {
  it("the validator rejects drift", () => {
    const s = { type: "object", required: ["a"], properties: { a: { type: "integer" }, b: { type: "string", enum: ["x"] } } };
    expect(validate(s, { a: 1, b: "x" })).toEqual([]);
    expect(validate(s, { a: 1.5 })).toHaveLength(1);
    expect(validate(s, { b: "y" })).toHaveLength(2);
    expect(validate(s, { a: 1, c: true })).toEqual(["$.c: not in the spec"]);
    expect(validate({ type: "object", additionalProperties: { type: "number" } }, { x: 1, y: "no" })).toHaveLength(1);
  });

  for (const scenario of ["rich", "fresh"] as Scenario[]) {
    it(`every GET (${scenario} data set)`, async () => {
      resetDB(scenario);
      const list = cases(scenario);
      expect(list.length).toBeGreaterThan(scenario === "rich" ? 80 : 40);
      const errors: string[] = [];
      for (const c of list) errors.push(...(await check(c)));
      expect(errors).toEqual([]);
    });
  }
});
