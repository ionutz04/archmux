// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// In-memory fake of archmoxd used by mock mode (`npm run dev:mock`) and tests.
// Shapes follow api/openapi.yaml; values mirror the first host (omarchyhq).
import type {
  ACLEntry,
  AdoptCandidate,
  APIToken,
  BackupJob,
  ClusterNode,
  ClusterOptions,
  CTConfig,
  DNSConfig,
  FirewallGroup,
  FirewallIPSet,
  FirewallOptions,
  FirewallRule,
  Group,
  Invitation,
  NetworkConfig,
  NotificationTarget,
  PendingChange,
  PendingNode,
  Pool,
  Role,
  Snapshot,
  StorageConfig,
  Task,
  User,
  VMConfig,
  Volume,
  ApiEvent,
} from "../api/types";

export const NODE = "omarchyhq";
const GiB = 1024 ** 3;

/**
 * Mock data sets:
 * - "rich": a host in use (guests, volumes, firewall config, every optional
 *   field filled in) that exercises every view;
 * - "fresh": a node right after installation, shaped like the real daemon's
 *   first start (storage SeedDefaults: only "local", no volumes; no guests;
 *   options never saved, so no digests; fields the real API omits when unset
 *   are absent).
 */
export type Scenario = "rich" | "fresh";

export const mockConfig = {
  /** How long fake tasks run before finishing (tests set this low). */
  taskMs: 1200,
  /** Logged-in identity: "tailscale" (no login screen) or "none" (PAM form). */
  auth: "tailscale" as "tailscale" | "none" | "unmapped",
  /** Data set used by seed()/resetDB(). */
  scenario: "rich" as Scenario,
};

/** Content list of the storage the daemon seeds on first start (internal/storage DefaultContent). */
export const DEFAULT_CONTENT: StorageConfig["content"] = ["images", "rootdir", "iso", "vztmpl", "backup", "snippets", "import"];

export interface GuestState {
  status: "running" | "stopped" | "paused";
  started: number;
}

export interface MockTask extends Task {
  log: string[];
}

export interface DB {
  me: { userid: string; method: "tailscale" | "ticket"; display_name: string } | null;
  csrf: string;
  vms: Map<number, VMConfig>;
  vmPending: Map<number, PendingChange[]>;
  cts: Map<number, CTConfig>;
  ctPending: Map<number, PendingChange[]>;
  state: Map<number, GuestState>;
  snapshots: Map<number, Snapshot[]>;
  storages: StorageConfig[];
  volumes: Map<string, Volume[]>;
  networks: NetworkConfig[];
  networkPending: NetworkConfig[] | null;
  networkApply: { apply_id: string; revert_at: number; confirmed: boolean } | null;
  tasks: MockTask[];
  users: User[];
  groups: Group[];
  roles: Role[];
  acl: ACLEntry[];
  tokens: Map<string, APIToken[]>;
  members: ClusterNode[];
  pending: PendingNode[];
  invitations: Invitation[];
  options: ClusterOptions;
  notifications: NotificationTarget;
  dns: DNSConfig;
  timezone: string;
  fw: Map<string, { options: FirewallOptions; rules: FirewallRule[] }>;
  fwGroups: FirewallGroup[];
  fwIPSets: FirewallIPSet[];
  pools: Pool[];
  backupJobs: BackupJob[];
  adoptCandidates: AdoptCandidate[];
  services: { name: string; desc: string; active: string; sub: string; enabled: string }[];
  /** archmox.yaml firewall.management_cidrs (anti-lockout; empty: the node ruleset does not compile). */
  managementCidrs: string[];
  /** Host details that the real API leaves out when unknown. */
  host: { diskHealth: boolean; updatesAffect: boolean };
  seq: number;
}

const BUILTIN_ROLES: Role[] = [
  { roleid: "Administrator", privs: ["Sys.Audit", "Sys.Modify", "Sys.Console", "Sys.PowerMgmt", "Sys.Syslog", "VM.Allocate", "VM.Audit", "VM.Console", "VM.PowerMgmt", "VM.Config.Disk", "VM.Config.Network", "VM.Config.Options", "VM.Snapshot", "Datastore.Allocate", "Datastore.Audit", "Network.Modify", "Network.Audit", "Cluster.Audit", "Cluster.Modify", "User.Modify", "Permissions.Modify", "Group.Allocate", "Realm.Allocate"], builtin: true },
  { roleid: "NoAccess", privs: [], builtin: true },
  { roleid: "Auditor", privs: ["Sys.Audit", "VM.Audit", "Datastore.Audit", "Network.Audit", "Cluster.Audit"], builtin: true },
  { roleid: "VMAdmin", privs: ["VM.Allocate", "VM.Audit", "VM.Console", "VM.PowerMgmt", "VM.Config.Disk", "VM.Config.Network", "VM.Config.Options", "VM.Snapshot", "VM.Backup", "VM.Clone"], builtin: true },
  { roleid: "VMPowerUser", privs: ["VM.Audit", "VM.Console", "VM.PowerMgmt", "VM.Snapshot"], builtin: true },
  { roleid: "VMUser", privs: ["VM.Audit", "VM.Console", "VM.PowerMgmt"], builtin: true },
  { roleid: "DatastoreAdmin", privs: ["Datastore.Allocate", "Datastore.AllocateSpace", "Datastore.AllocateTemplate", "Datastore.Audit"], builtin: true },
  { roleid: "DatastoreUser", privs: ["Datastore.AllocateSpace", "Datastore.Audit"], builtin: true },
  { roleid: "NetworkAdmin", privs: ["Network.Allocate", "Network.Audit", "Network.Modify", "Network.Use"], builtin: true },
  { roleid: "NetworkUser", privs: ["Network.Audit", "Network.Use"], builtin: true },
  { roleid: "NodeAdmin", privs: ["Sys.Audit", "Sys.Console", "Sys.Modify", "Sys.PowerMgmt", "Sys.Syslog"], builtin: true },
  { roleid: "ClusterAdmin", privs: ["Cluster.Audit", "Cluster.Modify"], builtin: true },
  { roleid: "UserAdmin", privs: ["User.Modify", "Group.Allocate", "Permissions.Modify"], builtin: true },
];

function iso(offsetSec = 0) {
  return new Date(Date.now() + offsetSec * 1000).toISOString();
}

export function seed(scenario: Scenario = mockConfig.scenario): DB {
  if (scenario === "fresh") return seedFresh();
  const now = Date.now();
  const vms = new Map<number, VMConfig>([
    [
      100,
      {
        vmid: 100,
        name: "ubuntu2204",
        node: NODE,
        ostype: "l26",
        machine: "pc-q35-8.2",
        bios: "seabios",
        cpu: { sockets: 1, cores: 4, type: "host" },
        memory: { size: 8192, balloon: 0, shared: true },
        disks: {
          virtio0: { volume: "libvirt-images:ubuntu2204.qcow2", format: "qcow2", size: 64 * GiB, cache: "none", discard: true },
          sata0: { volume: "libvirt-images:ubuntu2204-seed.iso", media: "cdrom" },
        },
        nets: { net0: { model: "virtio", mac: "52:54:00:6B:3C:21", network: "default" } },
        display: { type: "std", vnc_listen: "127.0.0.1:5900" },
        serials: { serial0: "pty" },
        agent: { enabled: true },
        boot: { order: ["virtio0", "sata0"], onboot: true },
        libvirt: { domain: "ubuntu2204", uuid: "9a7b3d10-5f63-4c1e-9b0a-1d2e3f405162", adopted: true, adopted_at: iso(-86400) },
        managed_by: "adopt",
        digest: "a1",
      },
    ],
    [
      9000,
      {
        vmid: 9000,
        name: "amx-test-arch",
        node: NODE,
        ostype: "l26",
        machine: "pc-q35-11.1",
        bios: "ovmf",
        efidisk: { volume: "local:9000/vm-9000-efidisk.qcow2" },
        cpu: { sockets: 1, cores: 2, type: "x86-64-v3" },
        memory: { size: 2048 },
        disks: { scsi0: { volume: "local:9000/vm-9000-disk-0.qcow2", size: 16 * GiB, format: "qcow2", discard: true, ssd: true } },
        nets: { net0: { model: "virtio", mac: "52:54:00:12:34:56", network: "default", firewall: true } },
        display: { type: "virtio" },
        agent: { enabled: false },
        boot: { order: ["scsi0"], onboot: false },
        cloudinit: { user: "arch", sshkeys: ["ssh-ed25519 AAAAC3Nz... ionutz@omarchyhq"], ipconfig: { net0: { ip: "dhcp" } } },
        tags: ["test"],
        digest: "b1",
      },
    ],
  ]);
  const cts = new Map<number, CTConfig>([
    [
      9100,
      {
        vmid: 9100,
        hostname: "amx-test-ct",
        node: NODE,
        ostype: "debian",
        arch: "amd64",
        unprivileged: true,
        features: { nesting: true },
        cores: 1,
        memory: 512,
        swap: 512,
        rootfs: { volume: "local:subvol-9100-disk-0", size: 8 * GiB },
        nets: { net0: { name: "eth0", network: "default", ip: "dhcp", hwaddr: "52:54:00:AA:BB:01" } },
        onboot: false,
        digest: "c1",
      },
    ],
  ]);
  const state = new Map<number, GuestState>([
    [100, { status: "running", started: now - 3 * 86400_000 }],
    [9000, { status: "stopped", started: 0 }],
    [9100, { status: "stopped", started: 0 }],
  ]);
  return {
    me: null,
    csrf: "mock-csrf-token",
    vms,
    vmPending: new Map([[100, [{ key: "memory.size", value: 8192, pending: 12288 }]]]),
    cts,
    ctPending: new Map(),
    state,
    snapshots: new Map([
      [
        9000,
        [
          { name: "fresh", description: "after install", snaptime: iso(-7200), vmstate: false },
          { name: "configured", description: "", snaptime: iso(-3600), parent: "fresh", vmstate: false },
        ],
      ],
    ]),
    storages: [
      { storage: "local", type: "dir", path: "/var/lib/archmox/storage/local", content: DEFAULT_CONTENT, nocow: true, digest: "s1" },
      { storage: "libvirt-images", type: "dir", path: "/var/lib/libvirt/images", content: ["images", "iso"], nocow: false, managed_by: "adopt", digest: "s2" },
    ],
    volumes: new Map([
      [
        "local",
        [
          { volid: "local:iso/archlinux-2026.11.01-x86_64.iso", content: "iso", format: "iso", size: 1_300_000_000, ctime: iso(-86400 * 20) },
          { volid: "local:import/debian-12-genericcloud-amd64.qcow2", content: "import", format: "qcow2", size: 3 * GiB, used: 350_000_000, ctime: iso(-86400) },
          { volid: "local:vztmpl/debian-13-default_20261117_amd64.tar.xz", content: "vztmpl", format: "txz", size: 130_000_000, ctime: iso(-86400 * 10) },
          { volid: "local:9000/vm-9000-disk-0.qcow2", content: "images", format: "qcow2", size: 16 * GiB, used: 3 * GiB, vmid: 9000 },
          { volid: "local:9000/vm-9000-efidisk.qcow2", content: "images", format: "qcow2", size: 528 * 1024, vmid: 9000 },
          { volid: "local:subvol-9100-disk-0", content: "rootdir", format: "subvol", size: 8 * GiB, used: 600 * 1024 ** 2, vmid: 9100 },
          { volid: "local:backup/vzdump-qemu-9000-2026_11_25-02_00_00.tar.zst", content: "backup", format: "tar.zst", size: Math.round(2.1 * GiB), vmid: 9000, ctime: iso(-86400), notes: "nightly" },
          { volid: "local:snippets/user-data.yaml", content: "snippets", format: "yaml", size: 812 },
        ],
      ],
      [
        "libvirt-images",
        [
          { volid: "libvirt-images:ubuntu2204.qcow2", content: "images", format: "qcow2", size: 64 * GiB, used: 21 * GiB, vmid: 100 },
          { volid: "libvirt-images:ubuntu2204-seed.iso", content: "iso", format: "iso", size: 374_784 },
        ],
      ],
    ]),
    networks: [
      { id: "enp86s0", node: NODE, type: "physical", method: "dhcp", cidr: "192.168.88.10/24", mtu: 1500, active: true, autostart: true },
      { id: "wlo1", node: NODE, type: "physical", comments: "wireless (cannot be bridged)", mtu: 1500, active: false, autostart: false },
      {
        id: "default",
        node: NODE,
        type: "libvirt",
        active: true,
        autostart: true,
        libvirt: { name: "default", uuid: "cbd743d2-9bd7-4c44-92e9-666f121dd154", bridge: "virbr0", forward: "nat", cidr: "192.168.122.1/24", dhcp_range: ["192.168.122.2", "192.168.122.254"], adopted: true },
        managed_by: "adopt",
        digest: "n6",
      },
      {
        id: "sportradar",
        node: NODE,
        type: "libvirt",
        active: true,
        autostart: true,
        libvirt: { name: "sportradar", uuid: "da670a43-c1c3-4dca-a7a8-c1867d36b543", bridge: "virbr-sr", forward: "nat", cidr: "10.77.0.1/24", dhcp_range: ["10.77.0.10", "10.77.0.200"], adopted: true },
        managed_by: "adopt",
        digest: "n8",
      },
    ],
    networkPending: null,
    networkApply: null,
    tasks: [
      {
        upid: `UPID:${NODE}:6745F1A2:00000001:adopt:ubuntu2204:root@pam:`,
        node: NODE,
        type: "adopt",
        id: "ubuntu2204",
        user: "root@pam",
        starttime: iso(-86400),
        endtime: iso(-86390),
        status: "ok",
        exitstatus: "OK",
        progress: 1,
        log: ["backup written to /var/lib/archmox/backup/libvirt-xml/20261125T101500Z", "adopted network default", "adopted VM 100 (ubuntu2204)", "TASK OK"],
      },
    ],
    users: [
      { userid: "root@pam", enable: true, comment: "Built-in superuser", digest: "u1" },
      { userid: "ionutz.jr@gmail.com@tailscale", enable: true, firstname: "Ionut", email: "ionutz.jr@gmail.com", managed_by: "config", groups: ["admins"], digest: "u2" },
      { userid: "ionutz@pam", enable: true, groups: [], digest: "u3" },
    ],
    groups: [{ groupid: "admins", comment: "Administrators", members: ["ionutz.jr@gmail.com@tailscale"] }],
    roles: [...BUILTIN_ROLES, { roleid: "Backup", privs: ["VM.Backup", "Datastore.AllocateSpace"], builtin: false }],
    acl: [{ path: "/", type: "user", ugid: "ionutz.jr@gmail.com@tailscale", roleid: "Administrator", propagate: true, managed_by: "config" }],
    tokens: new Map([["ionutz.jr@gmail.com@tailscale", [{ tokenid: "ansible", userid: "ionutz.jr@gmail.com@tailscale", comment: "ansible runner", privsep: true, created_at: iso(-86400 * 3) }]]]),
    members: [
      {
        node: NODE,
        id: "3f1c9e2a-8b7d-4c6e-a5f4-0123456789ab",
        tailscale_ip: "100.123.22.5",
        tailscale_dns: "omarchyhq.tailf118d9.ts.net",
        role: "voter",
        leader: true,
        online: true,
        version: "0.1.0",
        fingerprint: "SHA256:7d:1f:aa:20:9c:4e:51:b2",
        joined_at: iso(-86400 * 2),
      },
    ],
    pending: [
      {
        id: "b2c4e6f8-0000-4000-8000-000000000002",
        node: "zenbook",
        tailscale_ip: "100.88.4.17",
        tailscale_dns: "zenbook.tailf118d9.ts.net",
        tags: ["tag:archmox"],
        version: "0.1.0",
        fingerprint: "SHA256:41:9e:0b:77:c2:3a:d1:6f",
        guests: 0,
        state: "pending",
        first_seen: iso(-600),
        last_seen: iso(-20),
      },
      {
        id: "c3d5e7f9-0000-4000-8000-000000000003",
        node: "labbox",
        tailscale_ip: "100.90.1.2",
        tags: ["tag:archmox"],
        version: "0.1.0",
        guests: 2,
        conflicts: [100],
        state: "incompatible",
        reason: "VMID conflict: 100",
        first_seen: iso(-3600),
        last_seen: iso(-40),
      },
    ],
    invitations: [],
    options: { keyboard: "en-us", console: "novnc", mac_prefix: "52:54:00", next_id: { lower: 100, upper: 1000000 }, digest: "o1" },
    notifications: { type: "none", on: ["backup-failed"] },
    dns: { search: "tailf118d9.ts.net", dns1: "100.100.100.100", dns2: "1.1.1.1", backend: "resolved" },
    timezone: "Europe/Bucharest",
    fw: new Map([
      ["cluster", { options: { enable: false, policy_in: "DROP", policy_out: "ACCEPT", digest: "f1" }, rules: [{ pos: 0, type: "in", action: "ACCEPT", macro: "SSH", source: "100.64.0.0/10", enable: true, comment: "tailnet ssh" }] }],
    ]),
    fwGroups: [
      { group: "webserver", comment: "HTTP and HTTPS in", rules: [{ pos: 0, type: "in", action: "ACCEPT", macro: "HTTPS", enable: true }, { pos: 1, type: "in", action: "ACCEPT", macro: "HTTP", enable: true }] },
    ],
    fwIPSets: [{ name: "management", comment: "admin workstations", entries: [{ cidr: "100.64.0.0/10", comment: "tailnet" }, { cidr: "192.168.88.20", nomatch: false }] }],
    pools: [{ poolid: "lab", comment: "lab guests", vms: [100], storage: ["local"] }],
    backupJobs: [
      { id: "nightly", enabled: true, schedule: "*-*-* 02:00", storage: "local", all: true, mode: "snapshot", compress: "zstd", retention: { keep_daily: 7, keep_weekly: 4 } },
    ],
    adoptCandidates: [
      {
        kind: "vm",
        name: "ubuntu2204",
        uuid: "9a7b3d10-5f63-4c1e-9b0a-1d2e3f405162",
        state: "running",
        managed: true,
        vmid: 100,
        autostart: true,
        nets: [{ slot: "net0", mac: "52:54:00:6b:3c:21", source: "default", network: "default" }],
        disks: [
          { target: "vda", path: "/var/lib/libvirt/images/ubuntu2204.qcow2", slot: "virtio0", volid: "libvirt-images:ubuntu2204.qcow2", storage: "libvirt-images" },
          { target: "sda", path: "/var/lib/libvirt/images/ubuntu2204-seed.iso", slot: "sata0", volid: "libvirt-images:ubuntu2204-seed.iso", storage: "libvirt-images" },
        ],
        issues: [{ severity: "info", message: "preserved unmodeled elements: filesystem (virtiofs), watchdog, rng, memoryBacking memfd" }],
      },
      {
        kind: "vm",
        name: "win11-lab",
        uuid: "0d4b7a7e-1111-4222-8333-944455556666",
        state: "shut off",
        managed: false,
        autostart: false,
        nets: [{ slot: "net0", mac: "52:54:00:0d:4b:7a", source: "default", network: "default" }],
        disks: [{ target: "sda", path: "/var/lib/libvirt/images/win11.qcow2", slot: "sata0", volid: "libvirt-images:win11.qcow2", storage: "libvirt-images" }],
        issues: [
          { severity: "warning", message: "TPM state lives in libvirt's default swtpm directory" },
          { severity: "info", message: "preserved unmodeled elements: hyperv enlightenments, usb tablet" },
        ],
      },
      { kind: "network", name: "default", state: "active", managed: true, issues: [] },
      { kind: "network", name: "sportradar", state: "active", managed: true, issues: [{ severity: "info", message: "no DOCKER-USER forward rule for virbr-sr (reported, not fixed)" }] },
      { kind: "network", name: "isolated-lab", state: "inactive", managed: false, issues: [] },
    ],
    services: [
      { name: "archmoxd", desc: "archmox daemon", active: "active", sub: "running", enabled: "enabled" },
      { name: "archmox-proxy", desc: "archmox proxy", active: "active", sub: "running", enabled: "enabled" },
      { name: "libvirtd", desc: "libvirt legacy monolithic daemon", active: "active", sub: "running", enabled: "enabled" },
      { name: "virtlogd", desc: "libvirt logging daemon", active: "active", sub: "running", enabled: "static" },
      { name: "tailscaled", desc: "Tailscale node agent", active: "active", sub: "running", enabled: "enabled" },
      { name: "lxcfs", desc: "FUSE filesystem for LXC", active: "inactive", sub: "dead", enabled: "disabled" },
      { name: "NetworkManager", desc: "Network Manager", active: "active", sub: "running", enabled: "enabled" },
      { name: "docker", desc: "Docker Application Container Engine", active: "active", sub: "running", enabled: "enabled" },
      { name: "ufw", desc: "CLI Netfilter Manager", active: "active", sub: "exited", enabled: "enabled" },
    ],
    managementCidrs: ["100.64.0.0/10", "192.168.88.0/24"],
    host: { diskHealth: true, updatesAffect: true },
    seq: 2,
  };
}

/** A node right after `pacman -S archmox` and the first daemon start (see Scenario). */
function seedFresh(): DB {
  const user = "ionutz.jr@gmail.com@tailscale";
  return {
    me: null,
    csrf: "mock-csrf-token",
    vms: new Map(),
    vmPending: new Map(),
    cts: new Map(),
    ctPending: new Map(),
    state: new Map(),
    snapshots: new Map(),
    // internal/storage SeedDefaults: one dir storage, nothing in it.
    storages: [{ storage: "local", type: "dir", path: "/var/lib/archmox/storage/local", content: DEFAULT_CONTENT, digest: "1" }],
    volumes: new Map([["local", []]]),
    networks: [
      { id: "enp86s0", node: NODE, type: "physical", autostart: true, cidr: "192.168.88.55/24", mtu: 1500, active: true },
      { id: "wlo1", node: NODE, type: "physical", autostart: true, comments: "wireless (cannot be bridged)", mtu: 1500, active: false },
      {
        id: "default",
        node: NODE,
        type: "libvirt",
        autostart: true,
        libvirt: { name: "default", uuid: "cbd743d2-9bd7-4c44-92e9-666f121dd154", bridge: "virbr0", forward: "nat", cidr: "192.168.122.1/24", dhcp_range: ["192.168.122.2", "192.168.122.254"] },
        active: true,
        digest: "6",
      },
    ],
    networkPending: null,
    networkApply: null,
    tasks: [],
    users: [{ userid: user, enable: true, comment: "from auth.tailscale.users", managed_by: "tailscale", digest: "2" }],
    groups: [],
    roles: [...BUILTIN_ROLES],
    acl: [{ path: "/", type: "user", ugid: user, roleid: "Administrator", propagate: true, managed_by: "tailscale" }],
    tokens: new Map(),
    members: [
      {
        node: NODE,
        id: "c22022af-2a2a-4b6e-a506-52b4aec2ff7e",
        tailscale_ip: "100.123.22.5",
        tailscale_dns: "omarchyhq.tailf118d9.ts.net",
        role: "voter",
        leader: true,
        online: true,
        version: "0.1.0",
        fingerprint: "sha256:a1f258e9a474e3e92ac224f95fabfe61009a4240ae21057314ae9891e2015fc3",
        joined_at: iso(-600),
      },
    ],
    pending: [],
    invitations: [],
    // Never saved: GET /cluster/options is {} (no digest until the first PUT).
    options: {},
    notifications: { type: "none" },
    dns: { dns1: "192.168.88.1", backend: "networkmanager" },
    timezone: "Europe/Bucharest",
    // No firewall document yet: defaults, no digest.
    fw: new Map([["cluster", { options: { enable: false, policy_in: "DROP", policy_out: "ACCEPT" }, rules: [] }]]),
    fwGroups: [],
    fwIPSets: [],
    pools: [],
    backupJobs: [],
    adoptCandidates: [],
    services: [
      { name: "archmoxd", desc: "archmox daemon", active: "active", sub: "running", enabled: "enabled" },
      { name: "archmox-proxy", desc: "archmox proxy", active: "active", sub: "running", enabled: "enabled" },
      { name: "libvirtd", desc: "libvirt legacy monolithic daemon", active: "active", sub: "running", enabled: "enabled" },
      { name: "tailscaled", desc: "Tailscale node agent", active: "active", sub: "running", enabled: "enabled" },
    ],
    managementCidrs: [],
    host: { diskHealth: false, updatesAffect: false },
    seq: 0,
  };
}

export let db: DB = seed();

/** Re-seeds the mock (optionally switching the scenario for later resets too). */
export function resetDB(scenario?: Scenario) {
  if (scenario) mockConfig.scenario = scenario;
  db = seed();
  listeners.clear();
}

// ---------------------------------------------------------------- events

type Listener = (e: ApiEvent) => void;
const listeners = new Set<Listener>();
export function subscribe(fn: Listener) {
  listeners.add(fn);
  return () => listeners.delete(fn);
}
export function emit(type: string, id = "", data?: unknown) {
  const e: ApiEvent = { type, node: NODE, id, time: new Date().toISOString(), data };
  listeners.forEach((fn) => fn(e));
}

// ---------------------------------------------------------------- tasks

export function startTask(
  type: string,
  id: string | number,
  lines: string[],
  effect?: () => string | void,
  opts: { user?: string; ms?: number } = {},
): string {
  const seq = ++db.seq;
  const user = opts.user ?? db.me?.userid ?? "root@pam";
  const upid = `UPID:${NODE}:${Math.floor(Date.now() / 1000).toString(16).toUpperCase()}:${seq.toString(16).padStart(8, "0").toUpperCase()}:${type}:${id}:${user}:`;
  const t: MockTask = { upid, node: NODE, type, id: String(id), user, starttime: new Date().toISOString(), status: "running", log: [] };
  db.tasks.unshift(t);
  emit("task.start", upid, t);
  const ms = opts.ms ?? mockConfig.taskMs;
  const step = lines.length ? ms / (lines.length + 1) : ms;
  lines.forEach((l, i) => setTimeout(() => t.log.push(l), step * i));
  setTimeout(() => {
    let err: string | void = undefined;
    try {
      err = effect?.();
    } catch (e) {
      err = String(e);
    }
    t.endtime = new Date().toISOString();
    if (err) {
      t.status = "error";
      t.exitstatus = err;
      t.log.push(`TASK ERROR: ${err}`);
    } else {
      t.status = "ok";
      t.exitstatus = "OK";
      t.log.push("TASK OK");
    }
    emit("task.end", upid, t);
  }, ms);
  return upid;
}

export function nextVMID(): number {
  let id = db.options.next_id?.lower ?? 100;
  while (db.vms.has(id) || db.cts.has(id)) id++;
  return id;
}

export function digest() {
  return Math.random().toString(16).slice(2, 10);
}
