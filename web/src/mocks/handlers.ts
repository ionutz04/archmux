// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// MSW request handlers implementing every /api/v1 operation of api/openapi.yaml
// against the in-memory DB in ./db.ts. Not a faithful server: just enough
// behaviour (tasks, pending changes, network apply/confirm, join flow) to drive the UI.
import { http, HttpResponse, type HttpResponseResolver, type PathParams } from "msw";
import type {
  ACLEntry,
  AdoptRequest,
  APIToken,
  BackupJob,
  BackupRequest,
  CloneRequest,
  CTConfig,
  FirewallGroup,
  FirewallIPSet,
  FirewallOptions,
  FirewallRule,
  Group,
  IPSetEntry,
  Pool,
  NetworkConfig,
  PendingChange,
  Resource,
  RestoreRequest,
  Role,
  StorageConfig,
  User,
  VMConfig,
  Volume,
} from "../api/types";
import { db, digest, emit, mockConfig, nextVMID, NODE, startTask, subscribe } from "./db";

const B = "*/api/v1";
const GiB = 1024 ** 3;

type Body = Record<string, unknown>;
const json = (data: unknown, status = 200) => HttpResponse.json(data as never, { status });
const noContent = () => new HttpResponse(null, { status: 204 });
const problem = (status: number, code: string, detail: string, fields?: Record<string, string>) =>
  HttpResponse.json({ status, code, detail, fields }, { status, headers: { "Content-Type": "application/problem+json" } });
const task = (upid: string) => json({ upid }, 202);
const updated = () => json({ changed: true, digest: digest() });

async function body<T = Body>(req: Request): Promise<T> {
  try {
    return (await req.json()) as T;
  } catch {
    return {} as T;
  }
}

function q(req: Request) {
  return new URL(req.url).searchParams;
}

/** Wraps a resolver with the auth + CSRF rules of ARCHITECTURE §8.3. */
function authed<P extends PathParams>(fn: HttpResponseResolver<P>): HttpResponseResolver<P> {
  return (info) => {
    const { request } = info;
    if (!currentUser()) {
      return mockConfig.auth === "unmapped"
        ? problem(403, "forbidden", "tailnet user stranger@example.com is not mapped to an archmox user")
        : problem(401, "unauthorized", "authentication required");
    }
    if (!["GET", "HEAD"].includes(request.method)) {
      if (request.headers.get("X-Requested-With") !== "archmox") return problem(403, "forbidden", "missing X-Requested-With");
      if (db.me?.method === "ticket" && request.headers.get("CSRFPreventionToken") !== db.csrf)
        return problem(403, "forbidden", "invalid CSRF prevention token");
    }
    return fn(info);
  };
}

function currentUser() {
  if (db.me) return db.me;
  if (mockConfig.auth === "tailscale") return { userid: "ionutz.jr@gmail.com@tailscale", method: "tailscale" as const, display_name: "Ionut" };
  return null;
}

const vmid = (p: PathParams) => Number(p.vmid);

function guestStatus(id: number, cfg: VMConfig | CTConfig, kind: "qemu" | "lxc") {
  const st = db.state.get(id) ?? { status: "stopped", started: 0 };
  const running = st.status === "running";
  const memMiB = kind === "qemu" ? ((cfg as VMConfig).memory?.size ?? 512) : ((cfg as CTConfig).memory ?? 512);
  const cpus = kind === "qemu" ? ((cfg as VMConfig).cpu?.cores ?? 1) * ((cfg as VMConfig).cpu?.sockets ?? 1) : ((cfg as CTConfig).cores ?? 1);
  const disks = kind === "qemu" ? Object.values((cfg as VMConfig).disks ?? {}) : [(cfg as CTConfig).rootfs].filter(Boolean);
  const maxdisk = disks.reduce((s, d) => s + (d?.size ?? 0), 0);
  if (kind === "lxc") {
    // api.CTStatus: no disk I/O counters, agent or needs_restart; swap instead.
    const swapMiB = (cfg as CTConfig).swap ?? 0;
    return {
      vmid: id,
      name: (cfg as CTConfig).hostname,
      status: st.status,
      cpu: running ? 0.03 + Math.random() * 0.1 : 0,
      cpus,
      mem: running ? Math.round(memMiB * 1024 * 1024 * 0.42) : 0,
      maxmem: memMiB * 1024 * 1024,
      swap: 0,
      maxswap: swapMiB * 1024 * 1024,
      disk: running ? Math.round(maxdisk * 0.1) : 0,
      maxdisk,
      netin: running ? 123_456_789 : 0,
      netout: running ? 23_456_789 : 0,
      uptime: running ? Math.floor((Date.now() - st.started) / 1000) : 0,
      pid: running ? 4242 + id : undefined,
      lock: cfg.lock,
      ips: running ? ["192.168.122.58"] : undefined,
    };
  }
  return {
    vmid: id,
    name: kind === "qemu" ? (cfg as VMConfig).name : (cfg as CTConfig).hostname,
    status: st.status,
    cpu: running ? 0.03 + Math.random() * 0.1 : 0,
    cpus,
    mem: running ? Math.round(memMiB * 1024 * 1024 * 0.42) : 0,
    maxmem: memMiB * 1024 * 1024,
    disk: 0,
    maxdisk,
    netin: running ? 123_456_789 : 0,
    netout: running ? 23_456_789 : 0,
    diskread: running ? 456_789_012 : 0,
    diskwrite: running ? 98_765_432 : 0,
    uptime: running ? Math.floor((Date.now() - st.started) / 1000) : 0,
    pid: running ? 4242 + id : undefined,
    agent: kind === "qemu" ? (cfg as VMConfig).agent?.enabled && running : undefined,
    needs_restart: false,
    lock: cfg.lock,
    ips: running ? ["192.168.122.57"] : undefined,
  };
}

function resources(): Resource[] {
  const out: Resource[] = [
    { id: `node/${NODE}`, type: "node", node: NODE, status: "online", cpu: 0.12, maxcpu: 16, mem: 18 * GiB, maxmem: 64 * GiB, disk: 210 * GiB, maxdisk: 930 * GiB, uptime: 5 * 86400 },
  ];
  for (const [id, cfg] of db.vms) {
    const s = guestStatus(id, cfg, "qemu");
    out.push({ id: `qemu/${id}`, type: "qemu", node: NODE, vmid: id, name: cfg.name, status: s.status, cpu: s.cpu, maxcpu: s.cpus, mem: s.mem, maxmem: s.maxmem, maxdisk: s.maxdisk, uptime: s.uptime, tags: cfg.tags, template: cfg.template, lock: cfg.lock, managed_by: cfg.managed_by || undefined });
  }
  for (const [id, cfg] of db.cts) {
    const s = guestStatus(id, cfg, "lxc");
    out.push({ id: `lxc/${id}`, type: "lxc", node: NODE, vmid: id, name: cfg.hostname, status: s.status, cpu: s.cpu, maxcpu: s.cpus, mem: s.mem, maxmem: s.maxmem, maxdisk: s.maxdisk, uptime: s.uptime, tags: cfg.tags, template: cfg.template, lock: cfg.lock, managed_by: cfg.managed_by || undefined });
  }
  for (const s of db.storages) {
    const st = storageStatus(s);
    out.push({ id: `storage/${NODE}/${s.storage}`, type: "storage", node: NODE, storage: s.storage, name: s.storage, status: s.disabled ? "disabled" : "available", disk: st.used, maxdisk: st.total });
  }
  for (const n of db.networks.filter((n) => n.type === "libvirt" || n.type === "bridge")) {
    out.push({ id: `network/${NODE}/${n.id}`, type: "network", node: NODE, name: n.id, status: n.active ? "active" : "inactive", managed_by: n.managed_by || undefined });
  }
  return out;
}

function storageStatus(s: StorageConfig) {
  const used = Math.round((db.volumes.get(s.storage) ?? []).reduce((a, v) => a + (v.used ?? v.size ?? 0), 0) + 120 * GiB);
  const total = 930 * GiB;
  return { storage: s.storage, type: s.type, content: s.content, active: !s.disabled, enabled: !s.disabled, shared: !!s.shared, total, used, avail: total - used };
}

function rrd(keys: Record<string, () => number>, timeframe: string | null) {
  const step = { hour: 60, day: 1800, week: 3 * 3600, month: 12 * 3600, year: 7 * 86400 }[timeframe ?? "hour"] ?? 60;
  const now = Math.floor(Date.now() / 1000);
  return Array.from({ length: 70 }, (_, i) => {
    const p: Record<string, number> = { time: now - (69 - i) * step };
    for (const [k, f] of Object.entries(keys)) p[k] = f();
    return p;
  });
}

function wave(base: number, amp: number) {
  let t = Math.random() * 10;
  return () => {
    t += 0.3;
    return Math.max(0, base + amp * Math.sin(t) + amp * 0.3 * (Math.random() - 0.5));
  };
}

function applyPartial<T extends object>(target: T, patch: Body, deleteKeys: string[] = []): T {
  const out = structuredClone(target) as Record<string, unknown>;
  for (const [k, v] of Object.entries(patch)) {
    if (["delete", "revert", "digest", "start", "import_from", "takeover", "ostemplate", "password", "ssh_public_keys"].includes(k)) continue;
    if (v && typeof v === "object" && !Array.isArray(v) && out[k] && typeof out[k] === "object" && !Array.isArray(out[k]) && ["disks", "nets", "mountpoints", "serials"].includes(k)) {
      out[k] = { ...(out[k] as object), ...(v as object) };
    } else out[k] = v;
  }
  for (const key of deleteKeys) {
    const [a, b] = key.split(".");
    if (b && out[a] && typeof out[a] === "object") delete (out[a] as Record<string, unknown>)[b];
    else delete out[a];
  }
  out.digest = digest();
  return out as T;
}

function allocDisks(id: number, disks: Record<string, { volume: string; size?: number }> | undefined) {
  for (const [slot, d] of Object.entries(disks ?? {})) {
    const m = /^([a-z][a-z0-9_.-]*):(\d+)$/.exec(d.volume);
    if (!m) continue;
    const [, storage, size] = m;
    const vol = `${storage}:${id}/vm-${id}-disk-${slot}.qcow2`;
    d.volume = vol;
    d.size = Number(size) * GiB;
    const list = db.volumes.get(storage) ?? [];
    list.push({ volid: vol, content: "images", format: "qcow2", size: Number(size) * GiB, used: 0, vmid: id });
    db.volumes.set(storage, list);
  }
}

const LIVE_KEYS = /^(nets\.|disks\.|memory\.balloon|name|description|tags|boot\.onboot|boot\.startup|protection|agent)/;

function changedKeys(patch: Body): string[] {
  const keys: string[] = [];
  for (const [k, v] of Object.entries(patch)) {
    if (["delete", "revert", "digest"].includes(k)) continue;
    if (v && typeof v === "object" && !Array.isArray(v)) for (const sub of Object.keys(v)) keys.push(`${k}.${sub}`);
    else keys.push(k);
  }
  return keys;
}

function getPath(obj: unknown, key: string): unknown {
  return key.split(".").reduce<unknown>((o, k) => (o && typeof o === "object" ? (o as Record<string, unknown>)[k] : undefined), obj);
}

// Defaults of a level without a stored document (internal/firewall): no
// digest; node firewalls are on by default and leave the policies to the
// compiler; cluster and guests report DROP in / ACCEPT out.
function fw(scope: string) {
  if (!db.fw.has(scope))
    db.fw.set(scope, { options: scope.startsWith("node/") ? { enable: true } : { enable: false, policy_in: "DROP", policy_out: "ACCEPT" }, rules: [] });
  return db.fw.get(scope)!;
}

function renumber(rules: FirewallRule[]) {
  rules.forEach((r, i) => ((r as { pos?: number }).pos = i));
}

function fwHandlers(prefix: string, scopeOf: (p: PathParams) => string) {
  return [
    http.get(`${B}${prefix}/options`, authed(({ params }) => json(fw(scopeOf(params)).options))),
    http.put(
      `${B}${prefix}/options`,
      authed(async ({ request, params }) => {
        const s = fw(scopeOf(params));
        s.options = { ...s.options, ...(await body<FirewallOptions>(request)), digest: digest() };
        return updated();
      }),
    ),
    http.get(`${B}${prefix}/rules`, authed(({ params }) => json(fw(scopeOf(params)).rules))),
    http.post(
      `${B}${prefix}/rules`,
      authed(async ({ request, params }) => {
        const s = fw(scopeOf(params));
        s.rules.unshift(await body<FirewallRule>(request));
        renumber(s.rules);
        return noContent();
      }),
    ),
    http.put(
      `${B}${prefix}/rules/:pos`,
      authed(async ({ request, params }) => {
        const s = fw(scopeOf(params));
        const pos = Number(params.pos);
        if (!s.rules[pos]) return problem(404, "not_found", "no such rule");
        const b = await body<FirewallRule & { moveto?: number }>(request);
        s.rules[pos] = { ...s.rules[pos], ...b };
        if (typeof b.moveto === "number") {
          const [r] = s.rules.splice(pos, 1);
          s.rules.splice(b.moveto, 0, r);
        }
        renumber(s.rules);
        return noContent();
      }),
    ),
    http.delete(
      `${B}${prefix}/rules/:pos`,
      authed(({ params }) => {
        const s = fw(scopeOf(params));
        s.rules.splice(Number(params.pos), 1);
        renumber(s.rules);
        return noContent();
      }),
    ),
  ];
}

function snapshotHandlers(kind: "qemu" | "lxc") {
  const base = `${B}/nodes/:node/${kind}/:vmid/snapshot`;
  const short = kind === "qemu" ? "qm" : "vz";
  return [
    http.get(base, authed(({ params }) => json([...(db.snapshots.get(vmid(params)) ?? []), { name: "current", description: "You are here!", current: true, parent: currentParent(vmid(params)) }]))),
    http.post(
      base,
      authed(async ({ request, params }) => {
        const id = vmid(params);
        const b = await body<{ name: string; description?: string; vmstate?: boolean }>(request);
        if (!/^[A-Za-z][A-Za-z0-9_-]{0,39}$/.test(b.name ?? "")) return problem(400, "validation_failed", "invalid snapshot name", { name: "must match ^[A-Za-z][A-Za-z0-9_-]{0,39}$" });
        return task(
          startTask(`${short}snapshot`, id, [`snapshotting '${b.name}'`], () => {
            const list = db.snapshots.get(id) ?? [];
            list.push({ name: b.name, description: b.description, vmstate: b.vmstate, snaptime: new Date().toISOString(), parent: currentParent(id) });
            db.snapshots.set(id, list);
          }),
        );
      }),
    ),
    http.get(`${base}/:snapname`, authed(({ params }) => json((db.snapshots.get(vmid(params)) ?? []).find((s) => s.name === params.snapname) ?? {}))),
    http.delete(
      `${base}/:snapname`,
      authed(({ params }) =>
        task(
          startTask(`${short}delsnapshot`, vmid(params), [`deleting snapshot ${params.snapname}`], () => {
            const id = vmid(params);
            const list = db.snapshots.get(id) ?? [];
            const gone = list.find((s) => s.name === params.snapname);
            db.snapshots.set(
              id,
              list.filter((s) => s.name !== params.snapname).map((s) => (s.parent === params.snapname ? { ...s, parent: gone?.parent } : s)),
            );
          }),
        ),
      ),
    ),
    http.post(`${base}/:snapname/rollback`, authed(({ params }) => task(startTask(`${short}rollback`, vmid(params), [`rolling back to ${params.snapname}`])))),
  ];
}

function currentParent(id: number) {
  const list = db.snapshots.get(id) ?? [];
  return list.length ? list[list.length - 1].name : undefined;
}

function consoleTicket(path: string) {
  return json({ ticket: `PVEVNC:${Math.random().toString(36).slice(2)}`, port: 5900, ws_path: path, user: currentUser()?.userid });
}

let tokenCounter = 0;

export const handlers = [
  // ------------------------------------------------------------------ system
  http.get(`${B}/version`, () => json({ version: "0.1.0-mock", commit: "mock", api: "1", node: NODE })),
  http.get(
    `${B}/events`,
    authed(() => {
      const enc = new TextEncoder();
      let unsub: (() => void) | undefined;
      const stream = new ReadableStream({
        start(ctrl) {
          ctrl.enqueue(enc.encode(": connected\n\n"));
          unsub = subscribe((e) => ctrl.enqueue(enc.encode(`event: ${e.type}\ndata: ${JSON.stringify(e)}\n\n`)));
        },
        cancel() {
          unsub?.();
        },
      });
      return new HttpResponse(stream, { headers: { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" } });
    }),
  ),
  http.post(
    `${B}/apply`,
    authed(async ({ request }) => {
      const b = await body<Record<string, unknown[] | boolean | string>>(request);
      const changes: { kind: string; id: string; action: string; fields?: Record<string, string> }[] = [];
      const kinds: [string, string, string][] = [
        ["storages", "storage", "storage"],
        ["networks", "network", "id"],
        ["users", "user", "userid"],
        ["groups", "group", "groupid"],
        ["roles", "role", "roleid"],
        ["vms", "vm", "vmid"],
        ["cts", "ct", "vmid"],
        ["backup_jobs", "backup_job", "id"],
      ];
      for (const [k, kind, idKey] of kinds) {
        for (const item of (b[k] as Record<string, unknown>[] | undefined) ?? []) {
          const id = String(item[idKey] ?? "?");
          const exists =
            (kind === "storage" && db.storages.some((s) => s.storage === id)) ||
            (kind === "user" && db.users.some((u) => u.userid === id)) ||
            (kind === "vm" && db.vms.has(Number(id)));
          changes.push({ kind, id, action: exists ? "update" : "create", fields: Object.fromEntries(Object.entries(item).filter(([f]) => f !== idKey).map(([f, v]) => [f, JSON.stringify(v)])) });
        }
      }
      for (const a of (b.acl as ACLEntry[] | undefined) ?? []) changes.push({ kind: "acl", id: `${a.path}:${a.ugid}:${a.roleid}`, action: "create" });
      if (b.dry_run) return json({ changed: changes.length > 0, changes });
      const upid = startTask("apply", "resources", changes.map((c) => `${c.action} ${c.kind} ${c.id}`));
      return json({ changed: changes.length > 0, changes, upid });
    }),
  ),
  http.get(
    `${B}/cluster/resources`,
    authed(({ request }) => {
      const t = q(request).get("type");
      const all = resources();
      return json(t ? all.filter((r) => r.type === t || (t === "vm" && (r.type === "qemu" || r.type === "lxc"))) : all);
    }),
  ),
  http.get(`${B}/cluster/tasks`, authed(() => json(db.tasks.slice(0, 50).map(({ log: _l, ...t }) => t)))),
  http.get(
    `${B}/cluster/nextid`,
    authed(({ request }) => {
      const want = q(request).get("vmid");
      if (want) return db.vms.has(Number(want)) || db.cts.has(Number(want)) ? problem(409, "conflict", `VMID ${want} already exists`) : json({ vmid: Number(want) });
      return json({ vmid: nextVMID() });
    }),
  ),
  http.get(`${B}/cluster/options`, authed(() => json(db.options))),
  http.put(
    `${B}/cluster/options`,
    authed(async ({ request }) => {
      db.options = { ...db.options, ...(await body(request)), digest: digest() };
      return json(db.options);
    }),
  ),

  // ------------------------------------------------------------------ access
  http.post(`${B}/access/ticket`, async ({ request }) => {
    const b = await body<{ username?: string; password?: string }>(request);
    if (!b.username || !b.password || b.password === "wrong") return problem(401, "unauthorized", "authentication failure");
    db.me = { userid: b.username, method: "ticket", display_name: b.username };
    return json({ username: b.username, ticket: `AMX:${b.username}:FFFFFFFF::mock`, csrf_token: db.csrf, expires: new Date(Date.now() + 7200_000).toISOString() });
  }),
  http.delete(`${B}/access/ticket`, () => {
    db.me = null;
    return noContent();
  }),
  http.get(
    `${B}/access/me`,
    authed(() => {
      const u = currentUser()!;
      return json({ ...u, permissions: { "/": ["Sys.Audit", "Sys.Modify", "VM.Allocate", "Cluster.Modify", "Permissions.Modify"] } });
    }),
  ),
  http.get(
    `${B}/access/permissions`,
    authed(({ request }) => {
      const user = q(request).get("userid") ?? currentUser()!.userid;
      const out: Record<string, string[]> = {};
      for (const a of db.acl) {
        const u = db.users.find((x) => x.userid === user);
        if ((a.type === "user" && a.ugid === user) || (a.type === "group" && u?.groups?.includes(a.ugid))) {
          out[a.path] = [...new Set([...(out[a.path] ?? []), ...(db.roles.find((r) => r.roleid === a.roleid)?.privs ?? [])])];
        }
      }
      return json(out);
    }),
  ),
  http.put(`${B}/access/password`, authed(() => noContent())),
  http.get(`${B}/access/realms`, () =>
    json([
      { realm: "pam", type: "pam", comment: "Linux PAM standard authentication", default: true },
      { realm: "local", type: "local", comment: "archmox authentication server" },
      { realm: "tailscale", type: "tailscale", comment: "Tailscale identity (automatic)" },
    ]),
  ),
  http.get(`${B}/access/users`, authed(() => json(db.users))),
  http.post(
    `${B}/access/users`,
    authed(async ({ request }) => {
      const u = await body<User>(request);
      if (db.users.some((x) => x.userid === u.userid)) return problem(409, "conflict", `user ${u.userid} already exists`);
      const { password: _p, ...rest } = u;
      db.users.push({ enable: true, ...rest });
      syncGroups();
      return json(rest);
    }),
  ),
  http.get(`${B}/access/users/:userid`, authed(({ params }) => json(db.users.find((u) => u.userid === params.userid) ?? {}))),
  http.put(
    `${B}/access/users/:userid`,
    authed(async ({ request, params }) => {
      const i = db.users.findIndex((u) => u.userid === params.userid);
      if (i < 0) return problem(404, "not_found", "no such user");
      const { password: _p, ...rest } = await body<User>(request);
      db.users[i] = { ...db.users[i], ...rest };
      syncGroups();
      return updated();
    }),
  ),
  http.delete(
    `${B}/access/users/:userid`,
    authed(({ params }) => {
      db.users = db.users.filter((u) => u.userid !== params.userid);
      syncGroups();
      return noContent();
    }),
  ),
  http.get(`${B}/access/users/:userid/tokens`, authed(({ params }) => json(db.tokens.get(String(params.userid)) ?? []))),
  http.post(
    `${B}/access/users/:userid/tokens/:tokenid`,
    authed(async ({ request, params }) => {
      const uid = String(params.userid);
      const list = db.tokens.get(uid) ?? [];
      if (list.some((t) => t.tokenid === params.tokenid)) return problem(409, "conflict", "token exists");
      const b = await body<APIToken>(request);
      list.push({ privsep: true, ...b, tokenid: String(params.tokenid), userid: uid, created_at: new Date().toISOString() });
      db.tokens.set(uid, list);
      return json({ full_tokenid: `${uid}!${params.tokenid}`, value: `mock-secret-${++tokenCounter}-${Math.random().toString(36).slice(2, 12)}` });
    }),
  ),
  http.get(`${B}/access/users/:userid/tokens/:tokenid`, authed(({ params }) => json((db.tokens.get(String(params.userid)) ?? []).find((t) => t.tokenid === params.tokenid) ?? {}))),
  http.put(
    `${B}/access/users/:userid/tokens/:tokenid`,
    authed(async ({ request, params }) => {
      const list = db.tokens.get(String(params.userid)) ?? [];
      const i = list.findIndex((t) => t.tokenid === params.tokenid);
      if (i >= 0) list[i] = { ...list[i], ...(await body<APIToken>(request)) };
      return updated();
    }),
  ),
  http.delete(
    `${B}/access/users/:userid/tokens/:tokenid`,
    authed(({ params }) => {
      const uid = String(params.userid);
      db.tokens.set(uid, (db.tokens.get(uid) ?? []).filter((t) => t.tokenid !== params.tokenid));
      return noContent();
    }),
  ),
  http.get(`${B}/access/groups`, authed(() => json(db.groups))),
  http.post(
    `${B}/access/groups`,
    authed(async ({ request }) => {
      const g = await body<Group>(request);
      if (db.groups.some((x) => x.groupid === g.groupid)) return problem(409, "conflict", "group exists");
      db.groups.push({ ...g, members: [] });
      syncGroups();
      return json(g);
    }),
  ),
  http.get(`${B}/access/groups/:groupid`, authed(({ params }) => json(db.groups.find((g) => g.groupid === params.groupid) ?? {}))),
  http.put(
    `${B}/access/groups/:groupid`,
    authed(async ({ request, params }) => {
      const g = db.groups.find((x) => x.groupid === params.groupid);
      if (g) Object.assign(g, await body<Group>(request));
      return updated();
    }),
  ),
  http.delete(
    `${B}/access/groups/:groupid`,
    authed(({ params }) => {
      db.groups = db.groups.filter((g) => g.groupid !== params.groupid);
      return noContent();
    }),
  ),
  http.get(`${B}/access/roles`, authed(() => json(db.roles))),
  http.post(
    `${B}/access/roles`,
    authed(async ({ request }) => {
      const r = await body<Role>(request);
      if (db.roles.some((x) => x.roleid === r.roleid)) return problem(409, "conflict", "role exists");
      db.roles.push({ ...r, builtin: false });
      return json(r);
    }),
  ),
  http.get(`${B}/access/roles/:roleid`, authed(({ params }) => json(db.roles.find((r) => r.roleid === params.roleid) ?? {}))),
  http.put(
    `${B}/access/roles/:roleid`,
    authed(async ({ request, params }) => {
      const r = db.roles.find((x) => x.roleid === params.roleid);
      if (!r) return problem(404, "not_found", "no such role");
      if (r.builtin) return problem(409, "conflict", "built-in roles are read-only");
      Object.assign(r, await body<Role>(request));
      return updated();
    }),
  ),
  http.delete(
    `${B}/access/roles/:roleid`,
    authed(({ params }) => {
      if (db.roles.find((x) => x.roleid === params.roleid)?.builtin) return problem(409, "conflict", "built-in roles cannot be deleted");
      db.roles = db.roles.filter((r) => r.roleid !== params.roleid);
      return noContent();
    }),
  ),
  http.get(`${B}/access/acl`, authed(() => json(db.acl))),
  http.put(
    `${B}/access/acl`,
    authed(async ({ request }) => {
      const b = await body<ACLEntry & { delete?: boolean }>(request);
      const same = (a: ACLEntry) => a.path === b.path && a.type === b.type && a.ugid === b.ugid && a.roleid === b.roleid;
      db.acl = db.acl.filter((a) => !same(a));
      if (!b.delete) db.acl.push({ path: b.path, type: b.type, ugid: b.ugid, roleid: b.roleid, propagate: b.propagate ?? true });
      return updated();
    }),
  ),

  // ------------------------------------------------------------------ cluster
  http.get(`${B}/cluster/status`, authed(() =>
    json({
      cluster_id: "5d0f6a1e-2b3c-4d5e-8f90-a1b2c3d4e5f6",
      name: NODE,
      mode: db.members.length > 1 ? "cluster" : "single",
      quorate: true,
      leader: NODE,
      nodes: db.members,
      policy: { auto_accept: "none", accept_invitations: "fresh", discovery_enabled: true, discovery_tags: ["tag:archmox"], discovery_interval: "30s", max_voters: 5 },
    }),
  )),
  http.get(`${B}/cluster/nodes`, authed(() => json(db.members))),
  http.delete(
    `${B}/cluster/nodes/:node`,
    authed(({ params }) => {
      if (params.node === NODE) return problem(409, "conflict", "cannot remove the local node");
      return task(startTask("clusterremove", String(params.node), [`removing ${params.node} from raft`], () => {
        db.members = db.members.filter((m) => m.node !== params.node);
        emit("cluster.member");
      }));
    }),
  ),
  http.get(`${B}/cluster/pending`, authed(({ request }) => json(q(request).get("all") === "true" || q(request).get("all") === "1" ? db.pending : db.pending.filter((p) => p.state !== "rejected")))),
  http.post(
    `${B}/cluster/pending/:id/accept`,
    authed(async ({ request, params }) => {
      const p = db.pending.find((x) => x.id === params.id);
      if (!p) return problem(404, "not_found", "no such candidate");
      if (p.state === "incompatible") return problem(409, "conflict", p.reason ?? "incompatible");
      const { role } = await body<{ role?: string }>(request);
      p.state = "joining";
      emit("cluster.pending");
      return task(
        startTask(
          "clusterjoin",
          p.node ?? "",
          [`checking ${p.node}: protocol ok, name unique, no VMID conflicts`, `sending join offer to ${p.tailscale_ip}:8007`, "candidate accepted (fresh)", `signing node certificate`, `raft.${role === "voter" ? "AddVoter" : "AddNonvoter"}(${p.node})`],
          () => {
            db.pending = db.pending.filter((x) => x.id !== p.id);
            db.members.push({ node: p.node, id: p.id, tailscale_ip: p.tailscale_ip, tailscale_dns: p.tailscale_dns, role: role === "voter" ? "voter" : "nonvoter", leader: false, online: true, version: p.version, fingerprint: p.fingerprint, joined_at: new Date().toISOString() });
            emit("cluster.member");
          },
        ),
      );
    }),
  ),
  http.post(
    `${B}/cluster/pending/:id/reject`,
    authed(({ params }) => {
      const p = db.pending.find((x) => x.id === params.id);
      if (p) p.state = "rejected";
      emit("cluster.pending");
      return noContent();
    }),
  ),
  http.delete(
    `${B}/cluster/pending/:id/reject`,
    authed(({ params }) => {
      const p = db.pending.find((x) => x.id === params.id);
      if (p) p.state = "pending";
      emit("cluster.pending");
      return noContent();
    }),
  ),
  http.post(`${B}/cluster/discovery/scan`, authed(() => {
    for (const p of db.pending) p.last_seen = new Date().toISOString();
    return json(db.pending.filter((p) => p.state !== "rejected"));
  })),
  http.get(`${B}/cluster/invitations`, authed(() => json(db.invitations))),
  http.post(
    `${B}/cluster/invitations/:id/:decision`,
    authed(({ params }) => {
      const inv = db.invitations.find((i) => i.id === params.id);
      db.invitations = db.invitations.filter((i) => i.id !== params.id);
      if (params.decision === "decline") return noContent();
      return task(startTask("clusterjoin", inv?.cluster_name ?? "cluster", ["joining cluster", "catching up via snapshot"]));
    }),
  ),

  // ------------------------------------------------------------------ nodes
  http.get(`${B}/nodes`, authed(() => json([nodeInfo()]))),
  http.get(`${B}/nodes/:node/status`, authed(() => json(nodeInfo()))),
  http.post(
    `${B}/nodes/:node/status`,
    authed(async ({ request }) => {
      const { command } = await body<{ command: string }>(request);
      return task(startTask(command === "reboot" ? "noderestart" : "nodeshutdown", NODE, [`${command} requested (mock: nothing happens)`]));
    }),
  ),
  http.get(`${B}/nodes/:node/prereqs`, authed(() =>
    json([
      { id: "libvirt", status: "ok", message: "libvirtd 11.9.0 reachable at /run/libvirt/libvirt-sock" },
      { id: "swtpm", status: "missing", message: "swtpm not installed (needed for TPM 2.0)", fix: "pacman -S swtpm" },
      { id: "lxc", status: "ok", message: "lxc 6.0.5" },
      { id: "subuid", status: "warning", message: "no subuid range for root", fix: "usermod --add-subuids 100000-165535 root" },
      { id: "btrfs-nocow", status: "ok", message: "/var/lib/archmox/images has +C" },
      { id: "tailscale", status: "ok", message: "tailscaled running, serve configured on 8006" },
      { id: "ufw-8007", status: "warning", message: "ufw may block tcp/8007 on tailscale0 (only needed with a second node)", fix: "ufw allow in on tailscale0 to any port 8007 proto tcp" },
      { id: "docker-forward", status: "ok", message: "libvirt-docker-forward.service active" },
    ]),
  )),
  http.get(
    `${B}/nodes/:node/rrddata`,
    authed(({ request }) => json(rrd({ cpu: wave(0.15, 0.08), iowait: wave(0.01, 0.01), loadavg: wave(1.2, 0.6), maxmem: () => 64 * GiB, mem: wave(18 * GiB, 2 * GiB), netin: wave(200_000, 150_000), netout: wave(80_000, 60_000) }, q(request).get("timeframe")))),
  ),
  http.get(`${B}/nodes/:node/services`, authed(() => json(db.services))),
  http.post(
    `${B}/nodes/:node/services/:service/:action`,
    authed(({ params }) => {
      const s = db.services.find((x) => x.name === params.service);
      if (!s) return problem(400, "bad_request", "unit not in allow-list");
      return task(startTask(`srv${params.action}`, String(params.service), [`systemctl ${params.action} ${params.service}`], () => {
        if (params.action === "stop") Object.assign(s, { active: "inactive", sub: "dead" });
        else Object.assign(s, { active: "active", sub: "running" });
      }));
    }),
  ),
  http.get(
    `${B}/nodes/:node/journal`,
    authed(({ request }) => {
      const n = Number(q(request).get("lastentries") ?? 500);
      const unit = q(request).get("unit") || "archmoxd";
      return json(Array.from({ length: Math.min(n, 60) }, (_, i) => `Nov 26 15:${String(i).padStart(2, "0")}:00 ${NODE} ${unit}[812]: mock journal line ${i + 1}`));
    }),
  ),
  http.get(`${B}/nodes/:node/dns`, authed(() => json(db.dns))),
  http.put(
    `${B}/nodes/:node/dns`,
    authed(async ({ request }) => {
      db.dns = { ...db.dns, ...(await body(request)) };
      return updated();
    }),
  ),
  http.get(`${B}/nodes/:node/time`, authed(() => json({ timezone: db.timezone, localtime: new Date().toISOString(), ntp_synced: true }))),
  http.put(
    `${B}/nodes/:node/time`,
    authed(async ({ request }) => {
      db.timezone = (await body<{ timezone: string }>(request)).timezone;
      return updated();
    }),
  ),
  http.post(`${B}/nodes/:node/termproxy`, authed(({ params }) => consoleTicket(`/api/v1/nodes/${params.node}/termproxy/ws`))),
  http.post(
    `${B}/nodes/:node/startall`,
    authed(() => task(startTask("startall", NODE, [...db.vms.values()].filter((v) => v.boot?.onboot).map((v) => `starting VM ${v.vmid}`)))),
  ),
  http.post(`${B}/nodes/:node/stopall`, authed(() => task(startTask("stopall", NODE, ["stopping all guests"])))),
  http.get(`${B}/nodes/:node/updates`, authed(() =>
    json([
      { name: "qemu-base", old: "11.1.0-1", new: "11.1.1-1", affects: "qemu" },
      { name: "linux", old: "7.2.14.arch1-1", new: "7.2.15.arch1-1", affects: "kernel" },
      { name: "htop", old: "3.4.1-1", new: "3.4.2-1" },
    ].map((u) => (db.host.updatesAffect ? u : { name: u.name, old: u.old, new: u.new }))),
  )),
  http.post(`${B}/nodes/:node/updates`, authed(() => task(startTask("updatecheck", NODE, ["checkupdates", "3 updates available"])))),
  http.get(`${B}/nodes/:node/updates/changelog`, authed(({ request }) => {
    const name = new URL(request.url).searchParams.get("name") ?? "";
    return json({
      name,
      base: name,
      version: "1.0-1",
      url: "https://example.org",
      source: `https://gitlab.archlinux.org/archlinux/packaging/packages/${name}/-/commits/main`,
      commits: [{ id: "abc1234", date: "2026-11-20T10:00:00Z", author: "packager", title: "upgpkg: 1.0-1" }],
    });
  })),
  http.get(
    `${B}/nodes/:node/tasks`,
    authed(({ request }) => {
      const sp = q(request);
      let list = db.tasks;
      const vm = sp.get("vmid");
      if (vm) list = list.filter((t) => t.id === vm);
      if (sp.get("typefilter")) list = list.filter((t) => t.type?.includes(sp.get("typefilter")!));
      if (sp.get("userfilter")) list = list.filter((t) => t.user?.includes(sp.get("userfilter")!));
      if (sp.get("running") === "true") list = list.filter((t) => t.status === "running");
      const start = Number(sp.get("start") ?? 0);
      const limit = Number(sp.get("limit") ?? 50);
      return json(list.slice(start, start + limit).map(({ log: _l, ...t }) => t));
    }),
  ),
  http.delete(
    `${B}/nodes/:node/tasks/:upid`,
    authed(({ params }) => {
      const t = db.tasks.find((x) => x.upid === params.upid);
      if (t && t.status === "running") {
        t.status = "stopped";
        t.exitstatus = "interrupted by signal";
        t.endtime = new Date().toISOString();
        t.log.push("received interrupt");
      }
      return noContent();
    }),
  ),
  http.get(
    `${B}/nodes/:node/tasks/:upid/status`,
    authed(({ params }) => {
      const t = db.tasks.find((x) => x.upid === params.upid);
      if (!t) return problem(404, "not_found", "no such task");
      const { log: _l, ...rest } = t;
      return json(rest);
    }),
  ),
  http.get(
    `${B}/nodes/:node/tasks/:upid/log`,
    authed(({ params, request }) => {
      const t = db.tasks.find((x) => x.upid === params.upid);
      if (!t) return problem(404, "not_found", "no such task");
      const start = Number(q(request).get("start") ?? 0);
      const limit = Number(q(request).get("limit") ?? 500);
      const lines = t.log.slice(start, limit > 0 ? start + limit : undefined).map((l, i) => ({ n: start + i + 1, t: l }));
      return json({ total: t.log.length, lines });
    }),
  ),

  // ------------------------------------------------------------------ qemu
  http.get(`${B}/nodes/:node/qemu`, authed(() => json([...db.vms].map(([id, cfg]) => guestStatus(id, cfg, "qemu"))))),
  http.post(
    `${B}/nodes/:node/qemu`,
    authed(async ({ request }) => {
      const b = await body<VMConfig & { start?: boolean; import_from?: string }>(request);
      const id = b.vmid || nextVMID();
      if (db.vms.has(id) || db.cts.has(id)) return problem(409, "conflict", `VMID ${id} already exists`);
      // Same rules as internal/vm/create.go.
      if (b.import_from && Object.values(b.disks ?? {}).filter((d) => /^[^:]+:0$/.test(d.volume ?? "")).length !== 1)
        return problem(400, "bad_request", 'import_from needs exactly one disk with volume "<storage>:0"');
      for (const dev of b.boot?.order ?? []) {
        if (!b.disks?.[dev] && !b.nets?.[dev]) return problem(422, "validation_failed", "parameter validation failed", { "boot.order": `unknown device ${dev}` });
      }
      const { start, import_from: _i, ...cfg } = b;
      cfg.vmid = id;
      cfg.node = NODE;
      cfg.lock = "create";
      db.vms.set(id, { ...cfg, digest: digest() });
      db.state.set(id, { status: "stopped", started: 0 });
      return task(
        startTask("qmcreate", id, [`allocating disks for VM ${id}`, `defining libvirt domain vm-${id}`], () => {
          const v = db.vms.get(id)!;
          allocDisks(id, v.disks as Record<string, { volume: string; size?: number }>);
          delete (v as { lock?: string }).lock;
          if (start) db.state.set(id, { status: "running", started: Date.now() });
          emit("guest.config", `qemu/${id}`);
        }),
      );
    }),
  ),
  http.delete(
    `${B}/nodes/:node/qemu/:vmid`,
    authed(({ params }) => {
      const id = vmid(params);
      const v = db.vms.get(id);
      if (!v) return problem(404, "not_found", "no such VM");
      if (v.protection) return problem(409, "conflict", "VM is protected");
      if (db.state.get(id)?.status === "running") return problem(409, "conflict", "VM is running");
      return task(startTask("qmdestroy", id, [`destroying VM ${id}`], () => {
        db.vms.delete(id);
        db.state.delete(id);
        emit("guest.config", `qemu/${id}`);
      }));
    }),
  ),
  http.get(
    `${B}/nodes/:node/qemu/:vmid/config`,
    authed(({ params, request }) => {
      const v = db.vms.get(vmid(params));
      if (!v) return problem(404, "not_found", "no such VM");
      if (q(request).get("current") === "true") return json(v);
      let cfg = structuredClone(v);
      for (const p of db.vmPending.get(vmid(params)) ?? []) if (!p.delete) cfg = setPath(cfg, p.key ?? "", p.pending);
      return json(cfg);
    }),
  ),
  http.put(
    `${B}/nodes/:node/qemu/:vmid/config`,
    authed(async ({ request, params }) => {
      const id = vmid(params);
      const v = db.vms.get(id);
      if (!v) return problem(404, "not_found", "no such VM");
      const b = await body<VMConfig & { delete?: string[]; revert?: string[] }>(request);
      if (b.digest && v.digest && b.digest !== v.digest) return problem(409, "conflict", "config changed (digest mismatch); reload and retry");
      const pending = (db.vmPending.get(id) ?? []).filter((p) => !(b.revert ?? []).includes(p.key ?? ""));
      const running = db.state.get(id)?.status === "running";
      const keys = changedKeys(b);
      const live: string[] = [];
      const pend: string[] = [];
      let next = v;
      for (const k of keys) {
        const val = getPath(b, k);
        if (running && !LIVE_KEYS.test(k)) {
          pend.push(k);
          const old = pending.findIndex((p) => p.key === k);
          const pc: PendingChange = { key: k, value: getPath(v, k), pending: val };
          if (old >= 0) pending[old] = pc;
          else pending.push(pc);
        } else {
          live.push(k);
          next = setPath(next, k, val);
        }
      }
      for (const k of b.delete ?? []) {
        if (running && !LIVE_KEYS.test(k)) {
          pend.push(k);
          pending.push({ key: k, value: getPath(v, k), delete: true });
        } else {
          live.push(k);
          next = applyPartial(next, {}, [k]);
        }
      }
      next = { ...next, digest: digest() };
      db.vms.set(id, next);
      db.vmPending.set(id, pending);
      emit("guest.config", `qemu/${id}`);
      const newDisks = Object.values(b.disks ?? {}).some((d) => /^[a-z][a-z0-9_.-]*:\d+$/.test(d.volume));
      const upid = newDisks ? startTask("qmconfig", id, ["allocating new disks"], () => allocDisks(id, db.vms.get(id)!.disks as Record<string, { volume: string; size?: number }>)) : undefined;
      return json({ changed: keys.length + (b.delete?.length ?? 0) > 0, digest: next.digest, applied_live: live, pending: pend, upid });
    }),
  ),
  http.get(`${B}/nodes/:node/qemu/:vmid/pending`, authed(({ params }) => json(db.vmPending.get(vmid(params)) ?? []))),
  http.get(
    `${B}/nodes/:node/qemu/:vmid/status/current`,
    authed(({ params }) => {
      const v = db.vms.get(vmid(params));
      return v ? json(guestStatus(vmid(params), v, "qemu")) : problem(404, "not_found", "no such VM");
    }),
  ),
  http.post(
    `${B}/nodes/:node/qemu/:vmid/status/:action`,
    authed(({ params }) => {
      const id = vmid(params);
      const v = db.vms.get(id);
      if (!v) return problem(404, "not_found", "no such VM");
      if (v.lock && ["create", "adopt", "rollback", "migrate"].includes(v.lock)) return problem(423, "locked", `VM is locked (${v.lock})`);
      const action = String(params.action);
      return task(startTask(`qm${action}`, id, [`${action} VM ${id}`], () => {
        const st = db.state.get(id) ?? { status: "stopped", started: 0 };
        if (["start", "reboot", "reset", "resume"].includes(action)) {
          if (action === "start" || st.status !== "running") st.started = Date.now();
          st.status = "running";
          if (action === "start" || action === "reboot") db.vmPending.set(id, applyPendingVM(id));
        } else if (action === "suspend") st.status = "paused";
        else st.status = "stopped";
        db.state.set(id, st);
        emit("guest.status", `qemu/${id}`);
      }));
    }),
  ),
  http.post(
    `${B}/nodes/:node/qemu/:vmid/resize`,
    authed(async ({ request, params }) => {
      const id = vmid(params);
      const { disk, size } = await body<{ disk: string; size: string }>(request);
      return task(startTask("qmresize", id, [`resizing ${disk} to ${size}`], () => {
        const d = db.vms.get(id)?.disks?.[disk];
        if (!d) return `no disk ${disk}`;
        const m = /^(\+)?(\d+)G$/.exec(size);
        if (!m) return "bad size";
        const n = Number(m[2]) * GiB;
        const nsize = m[1] ? (d.size ?? 0) + n : n;
        if (nsize < (d.size ?? 0)) return "shrinking is refused";
        (d as { size?: number }).size = nsize;
      }));
    }),
  ),
  http.post(
    `${B}/nodes/:node/qemu/:vmid/move_disk`,
    authed(async ({ request, params }) => {
      const id = vmid(params);
      const b = await body<{ disk: string; storage: string }>(request);
      return task(startTask("qmmove", id, [`moving ${b.disk} to ${b.storage}`, "block copy 100%"], () => {
        const d = db.vms.get(id)?.disks?.[b.disk];
        if (d) d.volume = `${b.storage}:${id}/vm-${id}-disk-${b.disk}.qcow2`;
      }));
    }),
  ),
  http.post(
    `${B}/nodes/:node/qemu/:vmid/clone`,
    authed(async ({ request, params }) => {
      const id = vmid(params);
      const b = await body<CloneRequest>(request);
      const src = db.vms.get(id);
      if (!src) return problem(404, "not_found", "no such VM");
      if (db.vms.has(b.newid) || db.cts.has(b.newid)) return problem(409, "conflict", `VMID ${b.newid} already exists`);
      return task(startTask("qmclone", id, [`cloning VM ${id} to ${b.newid} (${b.full === false ? "linked" : "full"})`], () => {
        db.vms.set(b.newid, { ...structuredClone(src), vmid: b.newid, name: b.name ?? `${src.name}-clone`, template: false, libvirt: undefined, description: b.description ?? src.description, digest: digest() });
        db.state.set(b.newid, { status: "stopped", started: 0 });
        emit("guest.config", `qemu/${b.newid}`);
      }));
    }),
  ),
  http.post(
    `${B}/nodes/:node/qemu/:vmid/template`,
    authed(({ params }) => task(startTask("qmtemplate", vmid(params), ["converting to template"], () => {
      const v = db.vms.get(vmid(params));
      if (v) v.template = true;
    }))),
  ),
  ...snapshotHandlers("qemu"),
  http.post(`${B}/nodes/:node/qemu/:vmid/vncproxy`, authed(({ params }) => consoleTicket(`/api/v1/nodes/${params.node}/qemu/${params.vmid}/vncwebsocket`))),
  http.post(`${B}/nodes/:node/qemu/:vmid/termproxy`, authed(({ params }) => consoleTicket(`/api/v1/nodes/${params.node}/qemu/${params.vmid}/termproxy/ws`))),
  http.post(
    `${B}/nodes/:node/qemu/:vmid/agent/:command`,
    authed(({ params }) => {
      if (db.state.get(vmid(params))?.status !== "running") return problem(409, "conflict", "VM is not running");
      switch (params.command) {
        case "get-osinfo":
          return json({ result: { id: "ubuntu", name: "Ubuntu", "pretty-name": "Ubuntu 22.04.5 LTS", "kernel-release": "5.15.0-126-generic", machine: "x86_64" } });
        case "network-get-interfaces":
          return json({ result: [{ name: "lo", "ip-addresses": [{ "ip-address": "127.0.0.1", prefix: 8 }] }, { name: "enp1s0", "hardware-address": "52:54:00:6b:3c:21", "ip-addresses": [{ "ip-address": "192.168.122.57", prefix: 24 }] }] });
        case "get-fsinfo":
          return json({ result: [{ name: "vda1", mountpoint: "/", type: "ext4", "total-bytes": 62 * GiB, "used-bytes": 21 * GiB }] });
        default:
          return json({ result: {} });
      }
    }),
  ),
  http.put(`${B}/nodes/:node/qemu/:vmid/cloudinit`, authed(({ params }) => task(startTask("cloudinit", vmid(params), ["generating NoCloud ISO (cidata)"])))),
  http.get(
    `${B}/nodes/:node/qemu/:vmid/cloudinit/dump`,
    authed(({ params, request }) => {
      const ci = db.vms.get(vmid(params))?.cloudinit ?? {};
      const t = q(request).get("type");
      const text =
        t === "user"
          ? `#cloud-config\nuser: ${ci.user ?? "root"}\nssh_authorized_keys:\n${(ci.sshkeys ?? []).map((k) => `  - ${k}`).join("\n")}\npackage_upgrade: ${ci.upgrade ?? false}\n`
          : t === "network"
            ? `version: 2\nethernets:\n  eth0:\n    dhcp4: true\n`
            : `instance-id: ${vmid(params)}\nlocal-hostname: ${db.vms.get(vmid(params))?.name}\n`;
      return HttpResponse.text(text);
    }),
  ),
  http.post(
    `${B}/nodes/:node/qemu/:vmid/unlock`,
    authed(({ params }) => {
      const v = db.vms.get(vmid(params));
      if (v) delete (v as { lock?: string }).lock;
      return noContent();
    }),
  ),
  http.get(
    `${B}/nodes/:node/qemu/:vmid/rrddata`,
    authed(({ params, request }) => {
      const running = db.state.get(vmid(params))?.status === "running";
      const mm = (db.vms.get(vmid(params))?.memory?.size ?? 1024) * 1024 * 1024;
      return json(rrd({ cpu: running ? wave(0.1, 0.05) : () => 0, maxmem: () => mm, mem: running ? wave(mm * 0.4, mm * 0.05) : () => 0, netin: running ? wave(50_000, 40_000) : () => 0, netout: running ? wave(20_000, 15_000) : () => 0, diskread: running ? wave(300_000, 200_000) : () => 0, diskwrite: running ? wave(120_000, 90_000) : () => 0 }, q(request).get("timeframe")));
    }),
  ),

  // ------------------------------------------------------------------ lxc
  http.get(`${B}/nodes/:node/lxc`, authed(() => json([...db.cts].map(([id, cfg]) => guestStatus(id, cfg, "lxc"))))),
  http.post(
    `${B}/nodes/:node/lxc`,
    authed(async ({ request }) => {
      const b = await body<CTConfig & { ostemplate: string; start?: boolean; password?: string; ssh_public_keys?: string }>(request);
      const id = b.vmid || nextVMID();
      if (db.vms.has(id) || db.cts.has(id)) return problem(409, "conflict", `VMID ${id} already exists`);
      const { ostemplate, start, password: _p, ssh_public_keys: _k, ...cfg } = b;
      db.cts.set(id, { ...cfg, vmid: id, node: NODE, lock: "create", digest: digest() });
      db.state.set(id, { status: "stopped", started: 0 });
      return task(startTask("vzcreate", id, [`extracting ${ostemplate}`, "setting up container"], () => {
        const c = db.cts.get(id)!;
        delete (c as { lock?: string }).lock;
        const m = /^([a-z][a-z0-9_.-]*):(\d+)$/.exec(c.rootfs?.volume ?? "");
        if (m && c.rootfs) {
          c.rootfs = { ...c.rootfs, volume: `${m[1]}:subvol-${id}-disk-0`, size: Number(m[2]) * GiB };
          const list = db.volumes.get(m[1]) ?? [];
          list.push({ volid: c.rootfs.volume, content: "rootdir", format: "subvol", size: Number(m[2]) * GiB, vmid: id });
          db.volumes.set(m[1], list);
        }
        if (start) db.state.set(id, { status: "running", started: Date.now() });
        emit("guest.config", `lxc/${id}`);
      }));
    }),
  ),
  http.delete(
    `${B}/nodes/:node/lxc/:vmid`,
    authed(({ params }) => {
      const id = vmid(params);
      if (db.cts.get(id)?.protection) return problem(409, "conflict", "CT is protected");
      return task(startTask("vzdestroy", id, [`destroying CT ${id}`], () => {
        db.cts.delete(id);
        db.state.delete(id);
        emit("guest.config", `lxc/${id}`);
      }));
    }),
  ),
  http.get(`${B}/nodes/:node/lxc/:vmid/config`, authed(({ params }) => {
    const c = db.cts.get(vmid(params));
    return c ? json(c) : problem(404, "not_found", "no such CT");
  })),
  http.put(
    `${B}/nodes/:node/lxc/:vmid/config`,
    authed(async ({ request, params }) => {
      const id = vmid(params);
      const c = db.cts.get(id);
      if (!c) return problem(404, "not_found", "no such CT");
      const b = await body<CTConfig & { delete?: string[] }>(request);
      const next = applyPartial(c, b as Body, b.delete);
      db.cts.set(id, next);
      emit("guest.config", `lxc/${id}`);
      return json({ changed: true, digest: next.digest, applied_live: changedKeys(b as Body), pending: [] });
    }),
  ),
  http.get(`${B}/nodes/:node/lxc/:vmid/pending`, authed(({ params }) => json(db.ctPending.get(vmid(params)) ?? []))),
  http.get(`${B}/nodes/:node/lxc/:vmid/status/current`, authed(({ params }) => {
    const c = db.cts.get(vmid(params));
    return c ? json(guestStatus(vmid(params), c, "lxc")) : problem(404, "not_found", "no such CT");
  })),
  http.post(
    `${B}/nodes/:node/lxc/:vmid/status/:action`,
    authed(({ params }) => {
      const id = vmid(params);
      const action = String(params.action);
      return task(startTask(`vz${action}`, id, [`${action} CT ${id}`], () => {
        const st = db.state.get(id) ?? { status: "stopped", started: 0 };
        if (["start", "reboot", "resume"].includes(action)) {
          if (st.status !== "running") st.started = Date.now();
          st.status = "running";
        } else if (action === "suspend") st.status = "paused";
        else st.status = "stopped";
        db.state.set(id, st);
        emit("guest.status", `lxc/${id}`);
      }));
    }),
  ),
  http.post(
    `${B}/nodes/:node/lxc/:vmid/resize`,
    authed(async ({ request, params }) => {
      const b = await body<{ disk: string; size: string }>(request);
      return task(startTask("vzresize", vmid(params), [`resizing ${b.disk} to ${b.size}`]));
    }),
  ),
  http.post(
    `${B}/nodes/:node/lxc/:vmid/move_volume`,
    authed(async ({ request, params }) => {
      const b = await body<{ volume: string; storage: string }>(request);
      return task(startTask("vzmove", vmid(params), [`moving ${b.volume} to ${b.storage}`]));
    }),
  ),
  http.post(
    `${B}/nodes/:node/lxc/:vmid/clone`,
    authed(async ({ request, params }) => {
      const id = vmid(params);
      const b = await body<CloneRequest>(request);
      const src = db.cts.get(id);
      if (!src) return problem(404, "not_found", "no such CT");
      return task(startTask("vzclone", id, [`cloning CT ${id} to ${b.newid}`], () => {
        db.cts.set(b.newid, { ...structuredClone(src), vmid: b.newid, hostname: b.name ?? `${src.hostname}-clone`, template: false, digest: digest() });
        db.state.set(b.newid, { status: "stopped", started: 0 });
      }));
    }),
  ),
  http.post(
    `${B}/nodes/:node/lxc/:vmid/template`,
    authed(({ params }) => task(startTask("vztemplate", vmid(params), ["converting to template"], () => {
      const c = db.cts.get(vmid(params));
      if (c) c.template = true;
    }))),
  ),
  ...snapshotHandlers("lxc"),
  http.post(`${B}/nodes/:node/lxc/:vmid/termproxy`, authed(({ params }) => consoleTicket(`/api/v1/nodes/${params.node}/lxc/${params.vmid}/termproxy/ws`))),
  http.post(
    `${B}/nodes/:node/lxc/:vmid/unlock`,
    authed(({ params }) => {
      const c = db.cts.get(vmid(params));
      if (c) delete (c as { lock?: string }).lock;
      return noContent();
    }),
  ),
  http.get(
    `${B}/nodes/:node/lxc/:vmid/rrddata`,
    authed(({ params, request }) => {
      const running = db.state.get(vmid(params))?.status === "running";
      const mm = (db.cts.get(vmid(params))?.memory ?? 512) * 1024 * 1024;
      return json(rrd({ cpu: running ? wave(0.02, 0.01) : () => 0, maxmem: () => mm, mem: running ? wave(mm * 0.2, mm * 0.02) : () => 0, netin: running ? wave(5000, 3000) : () => 0, netout: running ? wave(2000, 1000) : () => 0 }, q(request).get("timeframe")));
    }),
  ),
  http.get(`${B}/nodes/:node/aplinfo`, authed(() =>
    json(
      [
        ["debian-13-default_20261117_amd64.tar.xz", "debian", "13", "trixie/amd64/default"],
        ["archlinux-current-default_20261117_amd64.tar.xz", "archlinux", "current", "current/amd64/default"],
        ["alpine-3.22-default_20261117_amd64.tar.xz", "alpine", "3.22", "3.22/amd64/default"],
        ["ubuntu-24.04-default_20261117_amd64.tar.xz", "ubuntu", "24.04", "noble/amd64/default"],
      ].map(([template, os, version, path]) => ({
        template,
        os,
        version,
        arch: "amd64",
        url: `https://images.linuxcontainers.org/images/${os}/${path}/20261117_23:08/rootfs.tar.xz`,
        source: "lxc-images",
      })),
    ),
  )),
  http.post(
    `${B}/nodes/:node/aplinfo`,
    authed(async ({ request }) => {
      const b = await body<{ storage: string; template: string }>(request);
      return task(startTask("imgdownload", b.template, [`downloading ${b.template}`, "verifying sha256"], () => {
        const list = db.volumes.get(b.storage) ?? [];
        list.push({ volid: `${b.storage}:vztmpl/${b.template}`, content: "vztmpl", format: "txz", size: 120_000_000, ctime: new Date().toISOString() });
        db.volumes.set(b.storage, list);
      }));
    }),
  ),

  // ------------------------------------------------------------------ storage
  http.get(`${B}/storage`, authed(() => json(db.storages))),
  http.post(
    `${B}/storage`,
    authed(async ({ request }) => {
      const s = await body<StorageConfig>(request);
      if (db.storages.some((x) => x.storage === s.storage)) return problem(409, "conflict", `storage ${s.storage} already exists`);
      db.storages.push({ ...s, digest: digest() });
      db.volumes.set(s.storage, []);
      return json(s);
    }),
  ),
  http.get(`${B}/storage/:storage`, authed(({ params }) => json(db.storages.find((s) => s.storage === params.storage) ?? {}))),
  http.put(
    `${B}/storage/:storage`,
    authed(async ({ request, params }) => {
      const i = db.storages.findIndex((s) => s.storage === params.storage);
      if (i < 0) return problem(404, "not_found", "no such storage");
      const b = await body<StorageConfig & { delete?: string[] }>(request);
      db.storages[i] = applyPartial(db.storages[i], b as Body, b.delete);
      return updated();
    }),
  ),
  http.delete(
    `${B}/storage/:storage`,
    authed(({ params }) => {
      db.storages = db.storages.filter((s) => s.storage !== params.storage);
      return noContent();
    }),
  ),
  http.get(
    `${B}/nodes/:node/storage`,
    authed(({ request }) => {
      const content = q(request).get("content");
      return json(db.storages.filter((s) => !content || s.content?.includes(content as never)).map(storageStatus));
    }),
  ),
  http.get(`${B}/nodes/:node/storage/:storage/status`, authed(({ params }) => {
    const s = db.storages.find((x) => x.storage === params.storage);
    return s ? json(storageStatus(s)) : problem(404, "not_found", "no such storage");
  })),
  http.get(
    `${B}/nodes/:node/storage/:storage/rrddata`,
    authed(({ request }) => json(rrd({ total: () => 930 * GiB, used: wave(200 * GiB, 5 * GiB) }, q(request).get("timeframe")))),
  ),
  http.get(
    `${B}/nodes/:node/storage/:storage/content`,
    authed(({ params, request }) => {
      const content = q(request).get("content");
      const vm = q(request).get("vmid");
      return json((db.volumes.get(String(params.storage)) ?? []).filter((v) => (!content || v.content === content) && (!vm || v.vmid === Number(vm))));
    }),
  ),
  http.post(
    `${B}/nodes/:node/storage/:storage/content`,
    authed(async ({ request, params }) => {
      const b = await body<{ vmid: number; filename?: string; size: string; format?: string }>(request);
      const st = String(params.storage);
      const list = db.volumes.get(st) ?? [];
      const volid = `${st}:${b.vmid}/${b.filename ?? `vm-${b.vmid}-disk-${list.length}.${b.format ?? "qcow2"}`}`;
      list.push({ volid, content: "images", format: b.format ?? "qcow2", size: parseInt(b.size) * GiB, vmid: b.vmid });
      db.volumes.set(st, list);
      return json({ volid });
    }),
  ),
  http.get(`${B}/nodes/:node/storage/:storage/content/:volume`, authed(({ params }) => json((db.volumes.get(String(params.storage)) ?? []).find((v) => v.volid === params.volume) ?? {}))),
  http.put(
    `${B}/nodes/:node/storage/:storage/content/:volume`,
    authed(async ({ request, params }) => {
      const v = (db.volumes.get(String(params.storage)) ?? []).find((x) => x.volid === params.volume);
      if (v) Object.assign(v, await body<Volume>(request));
      return updated();
    }),
  ),
  http.delete(
    `${B}/nodes/:node/storage/:storage/content/:volume`,
    authed(({ params }) => {
      const st = String(params.storage);
      const v = (db.volumes.get(st) ?? []).find((x) => x.volid === params.volume);
      if (v?.protected) return problem(409, "conflict", "volume is protected");
      if (v?.vmid && (db.vms.has(v.vmid) || db.cts.has(v.vmid)) && v.content !== "backup") return problem(409, "conflict", `volume is referenced by guest ${v.vmid}`);
      return task(startTask("imgdel", String(params.volume), [`removing ${params.volume}`], () => {
        db.volumes.set(st, (db.volumes.get(st) ?? []).filter((x) => x.volid !== params.volume));
      }));
    }),
  ),
  http.post(
    `${B}/nodes/:node/storage/:storage/upload`,
    authed(async ({ request, params }) => {
      const form = await request.formData();
      const content = String(form.get("content") ?? "iso");
      const file = form.get("filename") as File | null;
      if (!file) return problem(400, "validation_failed", "missing file", { filename: "required" });
      const st = String(params.storage);
      return task(startTask("upload", file.name, [`receiving ${file.name} (${file.size} bytes)`, form.get("checksum") ? "checksum verified" : "no checksum given"], () => {
        const list = db.volumes.get(st) ?? [];
        list.push({ volid: `${st}:${content}/${file.name}`, content: content as Volume["content"], size: file.size, ctime: new Date().toISOString() });
        db.volumes.set(st, list);
      }));
    }),
  ),
  http.post(
    `${B}/nodes/:node/storage/:storage/download-url`,
    authed(async ({ request, params }) => {
      const b = await body<{ url: string; filename: string; content: string }>(request);
      const st = String(params.storage);
      return task(startTask("imgdownload", b.filename, [`downloading ${b.url}`, "100%"], () => {
        const list = db.volumes.get(st) ?? [];
        list.push({ volid: `${st}:${b.content}/${b.filename}`, content: b.content as Volume["content"], size: 700_000_000, ctime: new Date().toISOString() });
        db.volumes.set(st, list);
      }));
    }),
  ),
  http.post(
    `${B}/nodes/:node/storage/:storage/prunebackups`,
    authed(async ({ request, params }) => {
      const b = await body<{ dry_run?: boolean; vmid?: number; keep_last?: number }>(request);
      const backups = (db.volumes.get(String(params.storage)) ?? []).filter((v) => v.content === "backup" && (!b.vmid || v.vmid === b.vmid));
      const keep = b.keep_last ?? 1;
      const marks = backups.map((v, i) => ({ volid: v.volid, mark: v.protected ? "protected" : i < keep ? "keep" : "remove" }));
      if (b.dry_run) return json(marks);
      return task(startTask("prune", String(params.storage), marks.map((m) => `${m.mark} ${m.volid}`)));
    }),
  ),
  http.get(`${B}/nodes/:node/disks/list`, authed(() =>
    json([
      { devpath: "/dev/nvme0n1", model: "Samsung SSD 990 PRO 1TB", serial: "S7DNNJ0X123456", size: 1_000_204_886_016, type: "nvme", used: "partitions", health: "PASSED", wearout: 98 },
      { devpath: "/dev/sda", model: "Kingston DataTraveler", serial: "KT0001", size: 64_000_000_000, type: "usb", health: "UNKNOWN" },
    ].map(({ health, wearout, ...d }) => (db.host.diskHealth ? { ...d, health, wearout } : d))),
  )),
  http.get(`${B}/nodes/:node/disks/smart`, authed(({ request }) => json({ device: { name: q(request).get("disk") }, smart_status: { passed: true }, temperature: { current: 41 }, power_on_time: { hours: 4123 } }))),
  http.post(
    `${B}/nodes/:node/disks/:operation`,
    authed(async ({ request, params }) => {
      const b = await body<{ disk: string; confirm: string }>(request);
      if (b.confirm !== b.disk) return problem(400, "validation_failed", "confirm must equal disk", { confirm: "must equal disk" });
      if (b.disk === "/dev/nvme0n1") return problem(409, "conflict", "disk is in use");
      return task(startTask(`disk${params.operation}`, b.disk, [`${params.operation} ${b.disk}`]));
    }),
  ),
  http.get(`${B}/nodes/:node/scan/nfs`, authed(({ request }) => json([{ path: `/srv/nfs/archmox`, options: `${q(request).get("server")}/24(rw,sync)` }, { path: "/srv/nfs/iso", options: "*(ro)" }]))),

  // ------------------------------------------------------------------ network
  http.get(
    `${B}/nodes/:node/network`,
    authed(({ request }) => {
      const t = q(request).get("type");
      const list = db.networkPending ?? db.networks;
      return json(list.filter((n) => !t || n.type === t));
    }),
  ),
  http.post(
    `${B}/nodes/:node/network`,
    authed(async ({ request }) => {
      const n = await body<NetworkConfig>(request);
      if ((db.networkPending ?? db.networks).some((x) => x.id === n.id)) return problem(409, "conflict", `network ${n.id} exists`);
      if (n.type === "libvirt") {
        db.networks.push({ ...n, node: NODE, active: true, digest: digest() });
        if (db.networkPending) db.networkPending.push({ ...n, node: NODE, active: true });
        return json(n);
      }
      pendingNets().push({ ...n, node: NODE, active: false, pending: true });
      emit("network.pending");
      return json({ ...n, pending: true });
    }),
  ),
  http.delete(
    `${B}/nodes/:node/network`,
    authed(() => {
      db.networkPending = null;
      emit("network.pending");
      return noContent();
    }),
  ),
  http.get(`${B}/nodes/:node/network/diff`, authed(() => HttpResponse.text(networkDiff()))),
  http.post(
    `${B}/nodes/:node/network/apply`,
    authed(async ({ request }) => {
      if (!db.networkPending) return problem(400, "bad_request", "no pending changes");
      const { timeout, apply_id: wanted } = await body<{ timeout?: number; apply_id?: string }>(request);
      const t = timeout ?? 120;
      const diff = networkDiff();
      const prev = db.networks;
      db.networks = db.networkPending.map((n) => ({ ...n, pending: false, active: true }));
      db.networkPending = null;
      const apply_id = wanted ?? `apply-${Math.random().toString(36).slice(2, 8)}`;
      const revertAt = Date.now() + t * 1000;
      db.networkApply = { apply_id, revert_at: revertAt, confirmed: false };
      if (t > 0)
        setTimeout(() => {
          if (db.networkApply?.apply_id === apply_id && !db.networkApply.confirmed) {
            db.networks = prev;
            db.networkApply = null;
            emit("network.pending");
          }
        }, t * 1000);
      const upid = startTask("netapply", NODE, ["NetworkManager checkpoint created", "applying connections", `waiting for confirm (auto-revert in ${t}s)`]);
      return json({ apply_id, revert_at: new Date(revertAt).toISOString(), upid, diff });
    }),
  ),
  http.post(
    `${B}/nodes/:node/network/confirm`,
    authed(async ({ request }) => {
      const { apply_id } = await body<{ apply_id: string }>(request);
      if (!db.networkApply || db.networkApply.apply_id !== apply_id) return problem(410, "conflict", "apply already reverted or unknown");
      db.networkApply.confirmed = true;
      return noContent();
    }),
  ),
  http.get(`${B}/nodes/:node/network/:iface`, authed(({ params }) => {
    const n = (db.networkPending ?? db.networks).find((x) => x.id === params.iface);
    return n ? json(n) : problem(404, "not_found", "no such network");
  })),
  http.put(
    `${B}/nodes/:node/network/:iface`,
    authed(async ({ request, params }) => {
      const b = await body<NetworkConfig & { delete?: string[] }>(request);
      const list = pendingNets();
      const i = list.findIndex((x) => x.id === params.iface);
      if (i < 0) return problem(404, "not_found", "no such network");
      list[i] = { ...applyPartial(list[i], b as Body, b.delete), pending: true };
      emit("network.pending");
      return updated();
    }),
  ),
  http.delete(
    `${B}/nodes/:node/network/:iface`,
    authed(({ params }) => {
      const used = [...db.vms.values()].some((v) => Object.values(v.nets ?? {}).some((n) => n.network === params.iface));
      if (used) return problem(409, "conflict", "network is used by guests");
      db.networkPending = pendingNets().filter((x) => x.id !== params.iface);
      emit("network.pending");
      return noContent();
    }),
  ),
  http.get(`${B}/nodes/:node/network/:iface/leases`, authed(({ params }) =>
    json(params.iface === "default" ? [{ mac: "52:54:00:6b:3c:21", ip: "192.168.122.57", hostname: "ubuntu2204", expires: new Date(Date.now() + 3000_000).toISOString() }] : []),
  )),

  // ------------------------------------------------------------------ firewall
  ...fwHandlers("/cluster/firewall", () => "cluster"),
  http.get(`${B}/cluster/firewall/macros`, authed(() =>
    json([
      { macro: "SSH", descr: "Secure Shell traffic" },
      { macro: "HTTP", descr: "Hypertext Transfer Protocol" },
      { macro: "HTTPS", descr: "HTTP over TLS" },
      { macro: "DNS", descr: "Domain Name System" },
      { macro: "Ping", descr: "ICMP echo request" },
    ]),
  )),
  ...fwHandlers("/nodes/:node/firewall", (p) => `node/${p.node}`),
  http.get(`${B}/nodes/:node/firewall/log`, authed(() => json(["0 5 archmox-fw: IN=tailscale0 SRC=100.88.4.17 DST=100.123.22.5 PROTO=TCP DPT=22 ACCEPT"]))),
  ...fwHandlers("/nodes/:node/:guesttype/:vmid/firewall", (p) => `guest/${p.vmid}`),

  http.get(`${B}/cluster/firewall/groups`, authed(() => json(db.fwGroups))),
  http.post(
    `${B}/cluster/firewall/groups`,
    authed(async ({ request }) => {
      const g = await body<FirewallGroup>(request);
      if (db.fwGroups.some((x) => x.group === g.group)) return problem(409, "conflict", "security group exists");
      db.fwGroups.push({ ...g, rules: g.rules ?? [] });
      return noContent();
    }),
  ),
  http.get(`${B}/cluster/firewall/groups/:group`, authed(({ params }) => {
    const g = db.fwGroups.find((x) => x.group === params.group);
    return g ? json(g.rules ?? []) : problem(404, "not_found", "no such security group");
  })),
  http.post(
    `${B}/cluster/firewall/groups/:group`,
    authed(async ({ request, params }) => {
      const g = db.fwGroups.find((x) => x.group === params.group);
      if (!g) return problem(404, "not_found", "no such security group");
      g.rules = [await body<FirewallRule>(request), ...(g.rules ?? [])];
      renumber(g.rules);
      return noContent();
    }),
  ),
  http.delete(
    `${B}/cluster/firewall/groups/:group`,
    authed(({ params }) => {
      const used = [...db.fw.values()].some((s) => s.rules.some((r) => r.type === "group" && r.action === params.group));
      if (used) return problem(409, "conflict", "a rule references this security group");
      db.fwGroups = db.fwGroups.filter((g) => g.group !== params.group);
      return noContent();
    }),
  ),
  http.put(
    `${B}/cluster/firewall/groups/:group/:pos`,
    authed(async ({ request, params }) => {
      const g = db.fwGroups.find((x) => x.group === params.group);
      const pos = Number(params.pos);
      if (!g?.rules?.[pos]) return problem(404, "not_found", "no such rule");
      const b = await body<FirewallRule & { moveto?: number }>(request);
      g.rules[pos] = { ...g.rules[pos], ...b };
      if (typeof b.moveto === "number") {
        const [r] = g.rules.splice(pos, 1);
        g.rules.splice(b.moveto, 0, r);
      }
      renumber(g.rules);
      return noContent();
    }),
  ),
  http.delete(
    `${B}/cluster/firewall/groups/:group/:pos`,
    authed(({ params }) => {
      const g = db.fwGroups.find((x) => x.group === params.group);
      g?.rules?.splice(Number(params.pos), 1);
      if (g?.rules) renumber(g.rules);
      return noContent();
    }),
  ),
  http.get(`${B}/cluster/firewall/ipset`, authed(() => json(db.fwIPSets))),
  http.post(
    `${B}/cluster/firewall/ipset`,
    authed(async ({ request }) => {
      const s = await body<FirewallIPSet>(request);
      if (db.fwIPSets.some((x) => x.name === s.name)) return problem(409, "conflict", "IP set exists");
      db.fwIPSets.push({ ...s, entries: s.entries ?? [] });
      return noContent();
    }),
  ),
  http.get(`${B}/cluster/firewall/ipset/:name`, authed(({ params }) => {
    const s = db.fwIPSets.find((x) => x.name === params.name);
    return s ? json(s.entries ?? []) : problem(404, "not_found", "no such IP set");
  })),
  http.post(
    `${B}/cluster/firewall/ipset/:name`,
    authed(async ({ request, params }) => {
      const s = db.fwIPSets.find((x) => x.name === params.name);
      if (!s) return problem(404, "not_found", "no such IP set");
      const e = await body<IPSetEntry>(request);
      if ((s.entries ?? []).some((x) => x.cidr === e.cidr)) return problem(409, "conflict", "entry exists");
      s.entries = [...(s.entries ?? []), e];
      return noContent();
    }),
  ),
  http.delete(
    `${B}/cluster/firewall/ipset/:name`,
    authed(({ params }) => {
      const used = [...db.fw.values()].some((s) => s.rules.some((r) => r.source === `+${String(params.name)}` || r.dest === `+${String(params.name)}`));
      if (used) return problem(409, "conflict", "a rule references this IP set");
      db.fwIPSets = db.fwIPSets.filter((s) => s.name !== params.name);
      return noContent();
    }),
  ),
  http.delete(
    `${B}/cluster/firewall/ipset/:name/:cidr`,
    authed(({ params }) => {
      const s = db.fwIPSets.find((x) => x.name === params.name);
      if (s) s.entries = (s.entries ?? []).filter((e) => e.cidr !== decodeURIComponent(String(params.cidr)));
      return noContent();
    }),
  ),
  http.get(`${B}/nodes/:node/firewall/ruleset`, authed(({ params }) => {
    const o = fw("cluster").options;
    // Anti-lockout (internal/firewall compile): a restrictive node input policy needs management_cidrs.
    const n = fw(`node/${String(params.node)}`).options;
    if (n.enable && (n.policy_in ?? "DROP") !== "ACCEPT" && db.managementCidrs.length === 0)
      return problem(422, "validation_failed", "parameter validation failed", {
        management_cidrs: `anti-lockout: an input policy of ${n.policy_in ?? "DROP"} needs firewall.management_cidrs (SSH 22, 8006, 8007 stay reachable from them)`,
      });
    return json({
      enabled: !!o.enable,
      loaded: !!o.enable,
      script: `# node ${String(params.node)} (generated by archmox)\ntable inet archmox {\n  chain input {\n    type filter hook input priority filter; policy ${(o.policy_in ?? "DROP").toLowerCase()};\n    iifname "lo" accept\n  }\n}\n`,
    });
  })),

  // ------------------------------------------------------------------ pools
  http.get(`${B}/pools`, authed(() => json(db.pools))),
  http.post(
    `${B}/pools`,
    authed(async ({ request }) => {
      const p = await body<Pool>(request);
      if (db.pools.some((x) => x.poolid === p.poolid)) return problem(409, "conflict", "pool exists");
      db.pools.push({ poolid: p.poolid, comment: p.comment, vms: p.vms ?? [], storage: p.storage ?? [] });
      return json(p);
    }),
  ),
  http.get(`${B}/pools/:poolid`, authed(({ params }) => {
    const p = db.pools.find((x) => x.poolid === params.poolid);
    return p ? json(p) : problem(404, "not_found", "no such pool");
  })),
  http.put(
    `${B}/pools/:poolid`,
    authed(async ({ request, params }) => {
      const p = db.pools.find((x) => x.poolid === params.poolid);
      if (!p) return problem(404, "not_found", "no such pool");
      const b = await body<{ comment?: string; vms?: number[]; storage?: string[]; delete?: boolean }>(request);
      if (b.comment !== undefined) p.comment = b.comment;
      const merge = <T,>(cur: T[] | undefined, add: T[] | undefined) =>
        b.delete ? (cur ?? []).filter((x) => !(add ?? []).includes(x)) : [...new Set([...(cur ?? []), ...(add ?? [])])];
      p.vms = merge(p.vms, b.vms);
      p.storage = merge(p.storage, b.storage);
      return updated();
    }),
  ),
  http.delete(
    `${B}/pools/:poolid`,
    authed(({ params }) => {
      const p = db.pools.find((x) => x.poolid === params.poolid);
      if (p && ((p.vms ?? []).length || (p.storage ?? []).length)) return problem(409, "conflict", "pool is not empty");
      db.pools = db.pools.filter((x) => x.poolid !== params.poolid);
      return noContent();
    }),
  ),

  // ------------------------------------------------------------------ adopt
  http.get(`${B}/nodes/:node/adopt/scan`, authed(() =>
    json({
      candidates: db.adoptCandidates,
      host_checks: [
        { id: "docker-forward", status: "ok", message: "Docker FORWARD policy DROP; libvirt-docker-forward.service active" },
        { id: "ufw", status: "ok", message: "ufw active; tailscale0 serve ports allowed" },
        { id: "network-backend", status: "ok", message: "NetworkManager active" },
        { id: "libvirt-guests", status: "warning", message: "libvirt-guests ON_SHUTDOWN=shutdown (archmox-guests will also stop guests)" },
        { id: "btrfs-nocow", status: "warning", message: "/var/lib/libvirt/images has no +C attribute (left unchanged)" },
      ],
    }),
  )),
  http.post(
    `${B}/nodes/:node/adopt`,
    authed(async ({ request }) => {
      const b = await body<AdoptRequest>(request);
      const c = db.adoptCandidates.find((x) => x.name === b.name && x.kind === b.kind);
      if (!c) return problem(404, "not_found", `no libvirt ${b.kind} named ${b.name}`);
      if (c.managed) return problem(409, "conflict", `${b.name} is already adopted`);
      const plan = { ...c, vmid: b.kind === "vm" ? (b.vmid ?? nextVMID()) : undefined };
      if (b.dry_run) return json(plan);
      return task(
        startTask("adopt", b.name, ["writing backup to /var/lib/archmox/backup/libvirt-xml/<ts>/", "SHA256SUMS written", `parsing inactive XML of ${b.name}`, "storing config and base XML", "tagging domain metadata (only libvirt write)"], () => {
          c.managed = true;
          c.vmid = plan.vmid;
          if (b.kind === "vm" && plan.vmid) {
            db.vms.set(plan.vmid, { vmid: plan.vmid, name: b.name, node: NODE, ostype: "win11", cpu: { cores: 4, sockets: 1 }, memory: { size: 8192 }, disks: Object.fromEntries((c.disks ?? []).map((d) => [d.slot ?? "sata0", { volume: d.volid ?? `path:${d.path}` }])), nets: {}, libvirt: { domain: b.name, uuid: c.uuid, adopted: true, adopted_at: new Date().toISOString() }, digest: digest() });
            db.state.set(plan.vmid, { status: c.state === "running" ? "running" : "stopped", started: Date.now() });
          } else if (b.kind === "network") {
            db.networks.push({ id: b.name, node: NODE, type: "libvirt", active: c.state === "active", libvirt: { name: b.name, adopted: true }, managed_by: "adopt" });
          }
          emit("guest.config");
        }),
      );
    }),
  ),
  http.post(
    `${B}/nodes/:node/adopt/release`,
    authed(async ({ request }) => {
      const b = await body<{ vmid?: number; network?: string }>(request);
      return task(startTask("adoptrelease", b.vmid ?? b.network ?? "", ["removing archmox metadata", "deleting config and base XML"], () => {
        if (b.vmid) {
          const name = db.vms.get(b.vmid)?.libvirt?.domain;
          db.vms.delete(b.vmid);
          const c = db.adoptCandidates.find((x) => x.name === name);
          if (c) c.managed = false;
        }
        if (b.network) {
          db.networks = db.networks.filter((n) => n.id !== b.network);
          const c = db.adoptCandidates.find((x) => x.name === b.network);
          if (c) c.managed = false;
        }
      }));
    }),
  ),
  http.get(`${B}/nodes/:node/adopt/backups`, authed(() =>
    json([{ dir: "/var/lib/archmox/backup/libvirt-xml/20261125T101500Z", time: new Date(Date.now() - 86400_000).toISOString(), files: ["domain-ubuntu2204.inactive.xml", "domain-ubuntu2204.live.xml", "net-default.inactive.xml", "net-sportradar.inactive.xml", "SHA256SUMS"] }]),
  )),

  // ------------------------------------------------------------------ backup
  http.post(
    `${B}/nodes/:node/vzdump`,
    authed(async ({ request }) => {
      const b = await body<BackupRequest>(request);
      return task(startTask("vzdump", b.vmids.join(","), b.vmids.map((id) => `backing up ${id} to ${b.storage} (${b.mode ?? "snapshot"}, ${b.compress ?? "zstd"})`), () => {
        const list = db.volumes.get(b.storage) ?? [];
        for (const id of b.vmids) {
          const kind = db.cts.has(id) ? "lxc" : "qemu";
          list.push({ volid: `${b.storage}:backup/vzdump-${kind}-${id}-${new Date().toISOString().slice(0, 19).replace(/[-:T]/g, "_")}.tar.zst`, content: "backup", format: "tar.zst", size: 1.5 * GiB, vmid: id, ctime: new Date().toISOString(), notes: b.notes, protected: b.protected });
        }
        db.volumes.set(b.storage, list);
      }));
    }),
  ),
  http.post(
    `${B}/nodes/:node/restore`,
    authed(async ({ request }) => {
      const b = await body<RestoreRequest>(request);
      if ((db.vms.has(b.vmid) || db.cts.has(b.vmid)) && !b.force) return problem(409, "conflict", `VMID ${b.vmid} exists (use force to overwrite)`);
      return task(startTask("restore", b.vmid, [`restoring ${b.archive} as ${b.vmid}`]));
    }),
  ),
  http.get(`${B}/cluster/backup`, authed(() => json(db.backupJobs))),
  http.post(
    `${B}/cluster/backup`,
    authed(async ({ request }) => {
      const j = await body<BackupJob>(request);
      if (db.backupJobs.some((x) => x.id === j.id)) return problem(409, "conflict", "job exists");
      db.backupJobs.push(j);
      return json(j);
    }),
  ),
  http.get(`${B}/cluster/backup/:id`, authed(({ params }) => json(db.backupJobs.find((j) => j.id === params.id) ?? {}))),
  http.put(
    `${B}/cluster/backup/:id`,
    authed(async ({ request, params }) => {
      const i = db.backupJobs.findIndex((j) => j.id === params.id);
      if (i >= 0) db.backupJobs[i] = { ...db.backupJobs[i], ...(await body<BackupJob>(request)) };
      return updated();
    }),
  ),
  http.delete(
    `${B}/cluster/backup/:id`,
    authed(({ params }) => {
      db.backupJobs = db.backupJobs.filter((j) => j.id !== params.id);
      return noContent();
    }),
  ),
  http.post(`${B}/cluster/backup/:id/run`, authed(({ params }) => task(startTask("vzdump", String(params.id), [`running backup job ${params.id}`])))),
  http.get(`${B}/cluster/notifications`, authed(() => json(db.notifications))),
  http.put(
    `${B}/cluster/notifications`,
    authed(async ({ request }) => {
      db.notifications = { ...db.notifications, ...(await body(request)) };
      return updated();
    }),
  ),
  http.post(`${B}/cluster/notifications/test`, authed(() => json({ sent: true, type: db.notifications.type ?? "none" }))),

  // Anything else under /api/v1 is not implemented by the mock.
  http.all(`${B}/*`, ({ request }) => problem(501, "not_supported", `mock: ${request.method} ${new URL(request.url).pathname} not implemented`)),
];

function nodeInfo() {
  return {
    node: NODE,
    id: db.members[0]?.id,
    status: "online",
    local: true,
    version: "0.1.0-mock",
    // The local node has no tailscale_ip/tailscale_dns here (only other members do).
    cpu: 0.12,
    maxcpu: 16,
    mem: 18 * GiB,
    maxmem: 64 * GiB,
    uptime: 5 * 86400 + 3600,
    kernel: "7.2.15-4-omarchy",
    libvirt_version: "11.9.0",
    qemu_version: "11.1.0",
    lxc_version: "6.0.5",
  };
}

function pendingNets(): NetworkConfig[] {
  if (!db.networkPending) db.networkPending = structuredClone(db.networks);
  return db.networkPending;
}

function networkDiff(): string {
  if (!db.networkPending) return "";
  const out: string[] = [];
  const before = new Map(db.networks.map((n) => [n.id, JSON.stringify(n, null, 1)]));
  const after = new Map(db.networkPending.map((n) => [n.id, JSON.stringify({ ...n, pending: undefined }, null, 1)]));
  for (const [id, a] of after) {
    const b = before.get(id);
    if (!b) out.push(`+++ ${id} (new)`, ...a.split("\n").map((l) => `+${l}`));
    else if (b !== JSON.stringify({ ...JSON.parse(a) }, null, 1)) {
      const bl = b.split("\n");
      const al = a.split("\n");
      out.push(`--- ${id}`, `+++ ${id}`);
      for (const l of bl) if (!al.includes(l)) out.push(`-${l}`);
      for (const l of al) if (!bl.includes(l)) out.push(`+${l}`);
    }
  }
  for (const id of before.keys()) if (!after.has(id)) out.push(`--- ${id} (removed)`);
  return out.join("\n");
}

function applyPendingVM(id: number): PendingChange[] {
  let v = db.vms.get(id)!;
  for (const p of db.vmPending.get(id) ?? []) v = p.delete ? applyPartial(v, {}, [p.key ?? ""]) : setPath(v, p.key ?? "", p.pending);
  db.vms.set(id, v);
  return [];
}

function setPath<T>(obj: T, key: string, val: unknown): T {
  const out = structuredClone(obj) as Record<string, unknown>;
  const parts = key.split(".");
  let cur = out;
  for (let i = 0; i < parts.length - 1; i++) {
    if (!cur[parts[i]] || typeof cur[parts[i]] !== "object") cur[parts[i]] = {};
    cur = cur[parts[i]] as Record<string, unknown>;
  }
  cur[parts[parts.length - 1]] = val;
  return out as T;
}

export function syncGroups() {
  for (const g of db.groups) (g as { members?: string[] }).members = db.users.filter((u) => u.groups?.includes(g.groupid)).map((u) => u.userid);
}
