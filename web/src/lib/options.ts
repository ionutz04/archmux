// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Select-box option sources shared by forms and wizards.
import { $api } from "../api/client";
import type { ContentType } from "../api/types";
import { formatBytes } from "./format";

/** The node the UI talks to (local: true), falling back to the first node. */
export function useLocalNode(): string | undefined {
  const nodes = $api.useQuery("get", "/nodes", {}, { staleTime: 60_000 });
  return nodes.data?.find((n) => n.local)?.node ?? nodes.data?.[0]?.node;
}

export function useNodeOptions() {
  const nodes = $api.useQuery("get", "/nodes", {}, { staleTime: 60_000 });
  return (nodes.data ?? []).map((n) => ({ value: n.node ?? "", label: `${n.node}${n.status && n.status !== "online" ? ` (${n.status})` : ""}` }));
}

/** Storages on a node that accept the given content type (with free space in the label). */
export function useStorageOptions(content?: ContentType, node?: string) {
  const local = useLocalNode();
  const n = node ?? local ?? "";
  const q = $api.useQuery(
    "get",
    "/nodes/{node}/storage",
    { params: { path: { node: n }, query: content ? { content, enabled: true } : { enabled: true } } },
    { enabled: !!n },
  );
  return (q.data ?? []).map((s) => ({ value: s.storage ?? "", label: `${s.storage} (${s.type}, ${formatBytes(s.avail)} free)` }));
}

/** Volumes of a content type across all storages of a node (ISO images, templates, ...). */
export function useVolumeOptions(content: ContentType, node?: string) {
  const local = useLocalNode();
  const n = node ?? local ?? "";
  const storages = useStorageOptions(content, n);
  const first = storages.map((s) => s.value);
  // One query per storage would need dynamic hooks; the list is short, so we query the first 4.
  const q0 = useContent(n, first[0], content);
  const q1 = useContent(n, first[1], content);
  const q2 = useContent(n, first[2], content);
  const q3 = useContent(n, first[3], content);
  return [q0, q1, q2, q3].flatMap((q) => (q.data ?? []).map((v) => ({ value: v.volid ?? "", label: v.volid ?? "" })));
}

function useContent(node: string, storage: string | undefined, content: ContentType) {
  return $api.useQuery(
    "get",
    "/nodes/{node}/storage/{storage}/content",
    { params: { path: { node, storage: storage ?? "" }, query: { content } } },
    { enabled: !!node && !!storage },
  );
}

export function useGuestOptions() {
  const res = $api.useQuery("get", "/cluster/resources", { params: { query: { type: "vm" } } });
  return (res.data ?? [])
    .filter((r) => r.type === "qemu" || r.type === "lxc")
    .sort((a, b) => (a.vmid ?? 0) - (b.vmid ?? 0))
    .map((r) => ({ value: String(r.vmid), label: `${r.vmid} ${r.name ?? ""} (${r.type === "qemu" ? "VM" : "CT"})` }));
}

/** Networks a guest NIC can attach to (bridges and libvirt networks). */
export function useNetworkOptions(node?: string) {
  const local = useLocalNode();
  const n = node ?? local ?? "";
  const q = $api.useQuery("get", "/nodes/{node}/network", { params: { path: { node: n } } }, { enabled: !!n });
  return (q.data ?? [])
    .filter((x) => x.type === "bridge" || x.type === "libvirt")
    .map((x) => ({ value: x.id, label: `${x.id} (${x.type === "libvirt" ? `libvirt ${x.libvirt?.forward ?? ""}`.trim() : "bridge"})` }));
}
