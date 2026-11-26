// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { Badge, Table, Text } from "@mantine/core";
import { $api } from "../../api/client";
import { Panel, QueryState } from "../../components/common";

export default function Realms() {
  const realms = $api.useQuery("get", "/access/realms");
  return (
    <Panel title="Authentication realms">
      <QueryState q={realms}>
        {() => (
          <Table fz="sm">
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Realm</Table.Th>
                <Table.Th>Type</Table.Th>
                <Table.Th>Comment</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(realms.data ?? []).map((r) => (
                <Table.Tr key={r.realm}>
                  <Table.Td>
                    {r.realm} {r.default && <Badge size="xs">default</Badge>}
                  </Table.Td>
                  <Table.Td>{r.type}</Table.Td>
                  <Table.Td>{r.comment}</Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
      </QueryState>
      <Text size="xs" c="dimmed" mt="xs">
        Realms are configured in /etc/archmox/archmox.yaml (auth.*). Tailscale users sign in automatically through tailscale serve.
      </Text>
    </Panel>
  );
}
