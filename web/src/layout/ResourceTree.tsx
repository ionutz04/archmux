// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useMemo, useState } from "react";
import { Badge, NavLink, ScrollArea, SegmentedControl, Stack, Text, TextInput } from "@mantine/core";
import { IconBuildingFactory2, IconSearch } from "@tabler/icons-react";
import { useLocation, useNavigate } from "react-router";
import { $api } from "../api/client";
import type { Resource } from "../api/types";
import { ResourceIcon } from "../components/StatusIcon";
import { dcPath, resourceLabel, resourcePath } from "../lib/routes";

type View = "server" | "type";

const TYPE_ORDER: Record<string, number> = { qemu: 0, lxc: 1, storage: 2, network: 3 };

export function useResources() {
  return $api.useQuery("get", "/cluster/resources", {}, { refetchInterval: 15_000 });
}

/** Groups /cluster/resources rows into node → children (server view). */
export function buildServerTree(rows: Resource[]) {
  const nodes = rows.filter((r) => r.type === "node").sort((a, b) => (a.node ?? "").localeCompare(b.node ?? ""));
  const byNode = new Map<string, Resource[]>();
  for (const r of rows) {
    if (r.type === "node") continue;
    const k = r.node ?? "";
    if (!byNode.has(k)) byNode.set(k, []);
    byNode.get(k)!.push(r);
  }
  // Nodes that only appear via children (offline members) still get an entry.
  for (const k of byNode.keys()) {
    if (!nodes.some((n) => n.node === k)) nodes.push({ id: `node/${k}`, type: "node", node: k, status: "unknown" });
  }
  return nodes.map((n) => ({
    node: n,
    children: (byNode.get(n.node ?? "") ?? []).sort(
      (a, b) =>
        (TYPE_ORDER[a.type ?? ""] ?? 9) - (TYPE_ORDER[b.type ?? ""] ?? 9) ||
        (a.vmid ?? 0) - (b.vmid ?? 0) ||
        resourceLabel(a).localeCompare(resourceLabel(b)),
    ),
  }));
}

function matches(r: Resource, q: string) {
  if (!q) return true;
  const s = q.toLowerCase();
  return [resourceLabel(r), r.type, r.status, ...(r.tags ?? [])].some((x) => x?.toLowerCase().includes(s));
}

export function ResourceTree({ clusterLabel }: { clusterLabel: string }) {
  const res = useResources();
  const nav = useNavigate();
  const loc = useLocation();
  const [view, setView] = useState<View>("server");
  const [filter, setFilter] = useState("");
  const rows = useMemo(() => res.data ?? [], [res.data]);
  const tree = useMemo(() => buildServerTree(rows), [rows]);
  const isActive = (path: string) => loc.pathname === path || loc.pathname.startsWith(path.replace(/\/summary$/, "/"));

  const leaf = (r: Resource, indent = 0) => {
    const path = resourcePath(r);
    return (
      <NavLink
        key={r.id}
        label={resourceLabel(r)}
        leftSection={<ResourceIcon r={r} />}
        active={isActive(path)}
        onClick={() => nav(path)}
        pl={12 + indent * 14}
        py={3}
        styles={{ label: { fontSize: 13 } }}
        title={`${r.type} · ${r.status ?? ""}${r.lock ? ` · lock: ${r.lock}` : ""}`}
        rightSection={
          r.lock ? (
            <Text size="xs" c="orange">
              {r.lock}
            </Text>
          ) : r.managed_by === "adopt" ? (
            <Badge size="xs" variant="light" color="grape" data-testid={`adopted-${r.id}`}>
              adopted
            </Badge>
          ) : undefined
        }
      />
    );
  };

  return (
    <Stack gap={4} h="100%">
      <SegmentedControl
        size="xs"
        value={view}
        onChange={(v) => setView(v as View)}
        data={[
          { value: "server", label: "Server view" },
          { value: "type", label: "By type" },
        ]}
      />
      <TextInput
        size="xs"
        placeholder="Filter"
        leftSection={<IconSearch size={14} />}
        value={filter}
        onChange={(e) => setFilter(e.currentTarget.value)}
        aria-label="Filter resources"
      />
      <ScrollArea style={{ flex: 1 }} type="auto">
        <nav aria-label="Resource tree">
          <NavLink
            label={clusterLabel}
            leftSection={<IconBuildingFactory2 size={16} />}
            active={loc.pathname.startsWith("/datacenter")}
            onClick={() => nav(dcPath())}
            opened
            py={3}
            styles={{ label: { fontSize: 13, fontWeight: 600 } }}
            childrenOffset={0}
          >
            {view === "server" &&
              tree.map(({ node, children }) => {
                const kids = children.filter((c) => matches(c, filter));
                if (filter && kids.length === 0 && !matches(node, filter)) return null;
                return (
                  <NavLink
                    key={node.id}
                    label={node.node}
                    leftSection={<ResourceIcon r={node} />}
                    active={isActive(resourcePath(node)) && !kids.some((k) => isActive(resourcePath(k)))}
                    onClick={() => nav(resourcePath(node))}
                    opened
                    pl={12}
                    py={3}
                    styles={{ label: { fontSize: 13 } }}
                    childrenOffset={0}
                  >
                    {kids.map((c) => leaf(c, 1))}
                  </NavLink>
                );
              })}
            {view === "type" &&
              (["node", "qemu", "lxc", "storage", "network"] as const).map((t) => {
                const items = rows.filter((r) => r.type === t && matches(r, filter)).sort((a, b) => (a.vmid ?? 0) - (b.vmid ?? 0));
                if (items.length === 0) return null;
                const label = { node: "Nodes", qemu: "Virtual machines", lxc: "Containers", storage: "Storage", network: "Networks" }[t];
                return (
                  <NavLink key={t} label={label} opened pl={12} py={3} styles={{ label: { fontSize: 13 } }} childrenOffset={0}>
                    {items.map((r) => leaf(r, 1))}
                  </NavLink>
                );
              })}
          </NavLink>
          {res.isError && (
            <Text size="xs" c="red" p="xs">
              Could not load resources
            </Text>
          )}
        </nav>
      </ScrollArea>
    </Stack>
  );
}
