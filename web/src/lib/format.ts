// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Display helpers (pure functions; unit-tested in format.test.ts).

const UNITS = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];

export function formatBytes(n: number | undefined | null, digits = 1): string {
  if (n === undefined || n === null || !Number.isFinite(n)) return "-";
  let v = Math.abs(n);
  let i = 0;
  while (v >= 1024 && i < UNITS.length - 1) {
    v /= 1024;
    i++;
  }
  const s = i === 0 ? String(Math.round(v)) : v.toFixed(digits);
  return `${n < 0 ? "-" : ""}${s} ${UNITS[i]}`;
}

export function formatMiB(mib: number | undefined | null): string {
  if (mib === undefined || mib === null) return "-";
  return formatBytes(mib * 1024 * 1024, mib % 1024 === 0 ? 0 : 1);
}

export function formatUptime(sec: number | undefined | null): string {
  if (!sec || sec <= 0) return "-";
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = Math.floor(sec % 60);
  const hms = `${String(h).padStart(2, "0")}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
  return d > 0 ? `${d} day${d === 1 ? "" : "s"} ${hms}` : hms;
}

export function formatPercent(fraction: number | undefined | null, digits = 1): string {
  if (fraction === undefined || fraction === null || !Number.isFinite(fraction)) return "-";
  return `${(fraction * 100).toFixed(digits)}%`;
}

export function ratio(used?: number, total?: number): number {
  if (!used || !total) return 0;
  return Math.min(1, Math.max(0, used / total));
}

export function formatDate(iso: string | undefined | null): string {
  if (!iso) return "-";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString(undefined, { dateStyle: "short", timeStyle: "medium" });
}

export function formatDuration(startIso?: string, endIso?: string, now = Date.now()): string {
  if (!startIso) return "-";
  const start = new Date(startIso).getTime();
  const end = endIso ? new Date(endIso).getTime() : now;
  const sec = Math.max(0, Math.round((end - start) / 1000));
  if (sec < 60) return `${sec}s`;
  if (sec < 3600) return `${Math.floor(sec / 60)}m ${sec % 60}s`;
  return `${Math.floor(sec / 3600)}h ${Math.floor((sec % 3600) / 60)}m`;
}

export interface ParsedUPID {
  node: string;
  start: number;
  seq: number;
  type: string;
  id: string;
  user: string;
}

/** Parse `UPID:<node>:<start-hex>:<seq-hex>:<type>:<id>:<userid>:` (ARCHITECTURE §14). */
export function parseUPID(upid: string): ParsedUPID | null {
  const p = upid.split(":");
  if (p.length < 8 || p[0] !== "UPID") return null;
  // userid may itself contain ':'? No: userids are name@realm (no colon). Join the rest defensively.
  const user = p.slice(6, p.length - 1).join(":");
  return {
    node: p[1],
    start: parseInt(p[2], 16),
    seq: parseInt(p[3], 16),
    type: p[4],
    id: p[5],
    user,
  };
}

const TASK_LABELS: Record<string, string> = {
  qmcreate: "VM create",
  qmstart: "VM start",
  qmstop: "VM stop",
  qmshutdown: "VM shutdown",
  qmreboot: "VM reboot",
  qmreset: "VM reset",
  qmsuspend: "VM suspend",
  qmresume: "VM resume",
  qmdestroy: "VM destroy",
  qmclone: "VM clone",
  qmtemplate: "Convert to template",
  qmsnapshot: "Snapshot",
  qmdelsnapshot: "Delete snapshot",
  qmrollback: "Rollback",
  qmmove: "Move disk",
  qmresize: "Resize disk",
  qmconfig: "VM config",
  vzcreate: "CT create",
  vzstart: "CT start",
  vzstop: "CT stop",
  vzshutdown: "CT shutdown",
  vzreboot: "CT reboot",
  vzdestroy: "CT destroy",
  vzdump: "Backup",
  restore: "Restore",
  clusterjoin: "Join node",
  clusterremove: "Remove node",
  adopt: "Adopt",
  adoptrelease: "Release adoption",
  netapply: "Apply network",
  srvstart: "Service start",
  srvstop: "Service stop",
  srvrestart: "Service restart",
  srvreload: "Service reload",
  imgdownload: "Download",
  upload: "Upload",
  imgdel: "Delete volume",
  aptupdate: "Refresh updates",
  startall: "Start all guests",
  stopall: "Stop all guests",
};

export function taskLabel(type: string | undefined, id?: string): string {
  const base = (type && TASK_LABELS[type]) || type || "task";
  return id ? `${base} ${id}` : base;
}

export function compareVMID(a: { vmid?: number }, b: { vmid?: number }) {
  return (a.vmid ?? 0) - (b.vmid ?? 0);
}

/** "local:iso/debian.iso" → { storage: "local", name: "iso/debian.iso" } */
export function splitVolid(volid: string): { storage: string; name: string } {
  const i = volid.indexOf(":");
  return i < 0 ? { storage: "", name: volid } : { storage: volid.slice(0, i), name: volid.slice(i + 1) };
}

export function shortName(volid: string): string {
  const { name } = splitVolid(volid);
  const j = name.lastIndexOf("/");
  return j < 0 ? name : name.slice(j + 1);
}

/** Generate a locally-administered MAC with the cluster prefix (default 52:54:00). */
export function randomMAC(prefix = "52:54:00"): string {
  const b = Array.from({ length: 3 }, () => Math.floor(Math.random() * 256).toString(16).padStart(2, "0"));
  return `${prefix}:${b.join(":")}`.toUpperCase();
}
