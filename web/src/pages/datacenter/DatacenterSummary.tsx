// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { Badge, Group, SimpleGrid, Stack, Table, Text } from "@mantine/core";
import { useNavigate } from "react-router";
import { $api } from "../../api/client";
import { EmptyRow, InfoTable, Panel, UsageBar } from "../../components/common";
import { ResourceIcon, StatusBadge } from "../../components/StatusIcon";
import { formatBytes, formatPercent, formatUptime } from "../../lib/format";
import { nodePath } from "../../lib/routes";

export function DatacenterSummary() {
  const status = $api.useQuery("get", "/cluster/status");
  const res = $api.useQuery("get", "/cluster/resources");
  const nav = useNavigate();
  const rows = res.data ?? [];
  const nodes = rows.filter((r) => r.type === "node");
  const guests = rows.filter((r) => (r.type === "qemu" || r.type === "lxc") && !r.template);
  const vms = guests.filter((g) => g.type === "qemu");
  const cts = guests.filter((g) => g.type === "lxc");
  const storages = rows.filter((r) => r.type === "storage");
  const sum = (xs: typeof rows, k: "cpu" | "maxcpu" | "mem" | "maxmem" | "disk" | "maxdisk") => xs.reduce((s, r) => s + (r[k] ?? 0), 0);
  const cpuUsed = nodes.reduce((s, n) => s + (n.cpu ?? 0) * (n.maxcpu ?? 0), 0);
  const cpuTotal = sum(nodes, "maxcpu");
  const count = (xs: typeof rows, st: string) => xs.filter((x) => x.status === st).length;
  const s = status.data;
  return (
    <Stack gap="xs">
      <SimpleGrid cols={{ base: 1, md: 2 }} spacing="xs">
        <Panel title="Health">
          <InfoTable
            rows={[
              ["Mode", s?.mode === "cluster" ? `Cluster "${s.name}"` : "Single node (cluster widgets appear once a node is discovered)"],
              ["Quorum", s ? <Badge color={s.quorate ? "teal" : "red"} variant="light">{s.quorate ? "quorate" : "no quorum: read-only"}</Badge> : "-"],
              ["Leader", s?.leader],
              ["Nodes", `${nodes.filter((n) => n.status === "online").length} online / ${nodes.length}`],
              ["Cluster ID", <Text size="xs" ff="monospace">{s?.cluster_id}</Text>],
            ]}
          />
        </Panel>
        <Panel title="Guests">
          <SimpleGrid cols={2}>
            <Stack gap={4}>
              <Text fw={600} size="sm">
                Virtual machines
              </Text>
              <Text size="sm">Running: {count(vms, "running")}</Text>
              <Text size="sm">Stopped: {count(vms, "stopped")}</Text>
              <Text size="sm">Templates: {rows.filter((r) => r.type === "qemu" && r.template).length}</Text>
            </Stack>
            <Stack gap={4}>
              <Text fw={600} size="sm">
                Containers
              </Text>
              <Text size="sm">Running: {count(cts, "running")}</Text>
              <Text size="sm">Stopped: {count(cts, "stopped")}</Text>
              <Text size="sm">Templates: {rows.filter((r) => r.type === "lxc" && r.template).length}</Text>
            </Stack>
          </SimpleGrid>
        </Panel>
      </SimpleGrid>
      <Panel title="Resources">
        <SimpleGrid cols={{ base: 1, md: 3 }}>
          <UsageBar label="CPU" used={cpuUsed} total={cpuTotal} text={`${formatPercent(cpuTotal ? cpuUsed / cpuTotal : 0)} of ${cpuTotal} CPU(s)`} />
          <UsageBar label="Memory" used={sum(nodes, "mem")} total={sum(nodes, "maxmem")} text={`${formatBytes(sum(nodes, "mem"))} of ${formatBytes(sum(nodes, "maxmem"))}`} />
          <UsageBar
            label="Storage"
            used={sum(storages, "disk")}
            total={sum(storages, "maxdisk")}
            text={`${formatBytes(sum(storages, "disk"))} of ${formatBytes(sum(storages, "maxdisk"))}`}
          />
        </SimpleGrid>
      </Panel>
      <Panel title="Nodes">
        <Table highlightOnHover fz="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Name</Table.Th>
              <Table.Th>Status</Table.Th>
              <Table.Th>Role</Table.Th>
              <Table.Th>CPU</Table.Th>
              <Table.Th>Memory</Table.Th>
              <Table.Th>Uptime</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {nodes.length === 0 && <EmptyRow cols={6} />}
            {nodes.map((n) => {
              const m = s?.nodes?.find((x) => x.node === n.node);
              return (
                <Table.Tr key={n.id} style={{ cursor: "pointer" }} onClick={() => nav(nodePath(n.node ?? ""))}>
                  <Table.Td>
                    <Group gap={6}>
                      <ResourceIcon r={n} />
                      {n.node}
                    </Group>
                  </Table.Td>
                  <Table.Td>
                    <StatusBadge status={n.status} />
                  </Table.Td>
                  <Table.Td>
                    {m?.role ?? "-"}
                    {m?.leader ? " (leader)" : ""}
                  </Table.Td>
                  <Table.Td>{formatPercent(n.cpu)}</Table.Td>
                  <Table.Td>
                    {formatBytes(n.mem)} / {formatBytes(n.maxmem)}
                  </Table.Td>
                  <Table.Td>{formatUptime(n.uptime)}</Table.Td>
                </Table.Tr>
              );
            })}
          </Table.Tbody>
        </Table>
      </Panel>
    </Stack>
  );
}
