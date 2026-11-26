// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import type { GuestType, Resource } from "../api/types";

export const dcPath = (tab = "summary") => `/datacenter/${tab}`;
export const nodePath = (node: string, tab = "summary") => `/node/${encodeURIComponent(node)}/${tab}`;
export const guestPath = (type: GuestType, node: string, vmid: number, tab = "summary") =>
  `/node/${encodeURIComponent(node)}/${type}/${vmid}/${tab}`;
export const storagePath = (node: string, storage: string, tab = "summary") =>
  `/node/${encodeURIComponent(node)}/storage/${encodeURIComponent(storage)}/${tab}`;
export const networkPath = (node: string, id: string, tab = "summary") =>
  `/node/${encodeURIComponent(node)}/network/${encodeURIComponent(id)}/${tab}`;

/** Route for a /cluster/resources row. */
export function resourcePath(r: Resource): string {
  const node = r.node ?? "";
  switch (r.type) {
    case "node":
      return nodePath(node);
    case "qemu":
    case "lxc":
      return guestPath(r.type, node, r.vmid ?? 0);
    case "storage":
      return storagePath(node, r.storage ?? lastSegment(r.id));
    case "network":
      return networkPath(node, r.name ?? lastSegment(r.id));
    default:
      return dcPath();
  }
}

function lastSegment(id?: string): string {
  if (!id) return "";
  const i = id.lastIndexOf("/");
  return i < 0 ? id : id.slice(i + 1);
}

export function resourceLabel(r: Resource): string {
  switch (r.type) {
    case "qemu":
    case "lxc":
      return r.name ? `${r.vmid} (${r.name})` : String(r.vmid);
    case "storage":
      return `${r.storage ?? r.name ?? lastSegment(r.id)} (${r.node})`;
    case "network":
      return `${r.name ?? lastSegment(r.id)} (${r.node})`;
    default:
      return r.name ?? r.node ?? r.id ?? "?";
  }
}
