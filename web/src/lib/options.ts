// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Select-box option sources shared by forms and wizards.
import { useQueries } from "@tanstack/react-query";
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
  return useStorages(content, node).options;
}

/** useStorageOptions plus the query state (loaded: the list has been fetched). */
export function useStorages(content?: ContentType, node?: string) {
  const local = useLocalNode();
  const n = node ?? local ?? "";
  const q = $api.useQuery(
    "get",
    "/nodes/{node}/storage",
    { params: { path: { node: n }, query: content ? { content, enabled: true } : { enabled: true } } },
    { enabled: !!n },
  );
  const options = (q.data ?? []).map((s) => ({ value: s.storage ?? "", label: `${s.storage} (${s.type ?? "?"}, ${formatBytes(s.avail)} free)` }));
  return { options, loaded: q.isSuccess, error: q.error };
}

export interface VolumeOption {
  value: string;
  label: string;
}

/**
 * Volumes of a content type across all storages of a node (ISO images,
 * templates, ...), one content query per storage. `loaded` is true once the
 * storage list and every content list were fetched (so an empty `options`
 * really means "none on this node").
 */
export function useVolumes(content: ContentType, node?: string): { options: VolumeOption[]; loaded: boolean; storages: VolumeOption[] } {
  const local = useLocalNode();
  const n = node ?? local ?? "";
  const storages = useStorages(content, n);
  const results = useQueries({
    queries: storages.options.map((s) =>
      $api.queryOptions("get", "/nodes/{node}/storage/{storage}/content", { params: { path: { node: n, storage: s.value }, query: { content } } }, { enabled: !!n }),
    ),
  });
  const options = results.flatMap((q) => (q.data ?? []).map((v) => ({ value: v.volid ?? "", label: v.volid ?? "" })));
  // A storage whose content list fails (inactive mount) counts as loaded-and-empty.
  const loaded = storages.loaded && results.every((q) => q.isSuccess || q.isError);
  return { options, loaded, storages: storages.options };
}

/** Volume options only (see useVolumes). */
export function useVolumeOptions(content: ContentType, node?: string) {
  return useVolumes(content, node).options;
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
