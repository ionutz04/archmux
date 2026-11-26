// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { Badge, Button, SimpleGrid, Stack, Table } from "@mantine/core";
import { IconCloudNetwork, IconList } from "@tabler/icons-react";
import { useNavigate, useParams } from "react-router";
import { $api } from "../../api/client";
import { EmptyRow, InfoTable, Panel, QueryState } from "../../components/common";
import { ObjectView } from "../../components/ObjectView";
import { StatusBadge } from "../../components/StatusIcon";
import { formatDate } from "../../lib/format";
import { nodePath } from "../../lib/routes";
import { useActionCallbacks } from "../../lib/query";

export default function LibvirtNetworkView() {
  const { node = "", iface = "" } = useParams();
  const nav = useNavigate();
  const release = $api.useMutation("post", "/nodes/{node}/adopt/release", useActionCallbacks({ invalidate: ["/nodes/{node}/network"], onDone: () => nav(nodePath(node, "network")) }));
  const net = $api.useQuery("get", "/nodes/{node}/network/{iface}", { params: { path: { node, iface } } });
  return (
    <ObjectView
      base={`/node/${encodeURIComponent(node)}/network/${encodeURIComponent(iface)}`}
      icon={<IconCloudNetwork />}
      title={`Network ${iface} on node ${node}`}
      badges={
        <>
          <StatusBadge status={net.data?.active ? "active" : "inactive"} />
          {net.data?.libvirt?.adopted && (
            <Badge color="grape" variant="light">
              adopted
            </Badge>
          )}
        </>
      }
      actions={
        <>
          <Button size="xs" variant="default" onClick={() => nav(nodePath(node, "network"))}>
            Edit in node network
          </Button>
          {net.data?.libvirt?.adopted && (
            <Button size="xs" variant="default" onClick={() => release.mutate({ params: { path: { node } }, body: { network: iface } })}>
              Release adoption
            </Button>
          )}
        </>
      }
      tabs={[{ value: "summary", label: "Summary", icon: <IconList size={16} />, render: () => <Summary node={node} iface={iface} /> }]}
    />
  );
}

function Summary({ node, iface }: { node: string; iface: string }) {
  const net = $api.useQuery("get", "/nodes/{node}/network/{iface}", { params: { path: { node, iface } } });
  const leases = $api.useQuery("get", "/nodes/{node}/network/{iface}/leases", { params: { path: { node, iface } } }, { enabled: net.data?.type === "libvirt", refetchInterval: 30_000 });
  const res = $api.useQuery("get", "/nodes/{node}/qemu", { params: { path: { node } } });
  const n = net.data;
  return (
    <Stack gap="xs">
      <SimpleGrid cols={{ base: 1, lg: 2 }} spacing="xs">
        <Panel title="Configuration">
          <QueryState q={net}>
            {() => (
              <InfoTable
                rows={[
                  ["Type", n?.type],
                  ["Mode", n?.libvirt?.forward],
                  ["Bridge", n?.libvirt?.bridge],
                  ["Gateway / subnet", n?.libvirt?.cidr ?? n?.cidr],
                  ["DHCP range", n?.libvirt?.dhcp_range?.join(" - ")],
                  ["Autostart", n?.autostart ? "yes" : "no"],
                  ["UUID", n?.libvirt?.uuid],
                  ["Managed by", n?.managed_by || "UI/API"],
                ]}
              />
            )}
          </QueryState>
        </Panel>
        <Panel title="Guests on this node">
          <InfoTable rows={(res.data ?? []).map((g) => [`${g.vmid} ${g.name ?? ""}`, <StatusBadge status={g.status} />])} />
        </Panel>
      </SimpleGrid>
      <Panel title="DHCP leases">
        <Table fz="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>MAC</Table.Th>
              <Table.Th>IP</Table.Th>
              <Table.Th>Hostname</Table.Th>
              <Table.Th>Expires</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {(leases.data ?? []).length === 0 && <EmptyRow cols={4} text="No leases." />}
            {(leases.data ?? []).map((l) => (
              <Table.Tr key={l.mac}>
                <Table.Td>{l.mac}</Table.Td>
                <Table.Td>{l.ip}</Table.Td>
                <Table.Td>{l.hostname}</Table.Td>
                <Table.Td>{formatDate(l.expires)}</Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      </Panel>
    </Stack>
  );
}
