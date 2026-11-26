// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Button, Group, Modal, SegmentedControl, Select, Stack, Switch, Table, Text, TextInput } from "@mantine/core";
import { IconPlus } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { ACLEntry } from "../../api/types";
import { ConfirmButton, EmptyRow, ManagedBy, Panel, QueryState } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";

export default function ACL() {
  const acl = $api.useQuery("get", "/access/acl");
  const [add, setAdd] = useState(false);
  const del = $api.useMutation("put", "/access/acl", useActionCallbacks({ invalidate: ["/access/acl"], success: "Permission removed" }));
  const rows = [...(acl.data ?? [])].sort((a, b) => a.path.localeCompare(b.path));
  return (
    <Panel
      title="Permissions (ACL)"
      actions={
        <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setAdd(true)}>
          Add
        </Button>
      }
    >
      <QueryState q={acl}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Path</Table.Th>
                <Table.Th>Type</Table.Th>
                <Table.Th>User / group / token</Table.Th>
                <Table.Th>Role</Table.Th>
                <Table.Th>Propagate</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {rows.length === 0 && <EmptyRow cols={6} />}
              {rows.map((a) => (
                <Table.Tr key={`${a.path}|${a.type}|${a.ugid}|${a.roleid}`}>
                  <Table.Td>
                    <Text ff="monospace" size="sm">
                      {a.path}
                    </Text>
                  </Table.Td>
                  <Table.Td>{a.type}</Table.Td>
                  <Table.Td>
                    {a.ugid} <ManagedBy by={a.managed_by} />
                  </Table.Td>
                  <Table.Td>{a.roleid}</Table.Td>
                  <Table.Td>{a.propagate === false ? "no" : "yes"}</Table.Td>
                  <Table.Td>
                    <ConfirmButton
                      title="Remove permission"
                      message={`Remove ${a.roleid} for ${a.ugid} on ${a.path}?`}
                      onConfirm={() => del.mutate({ body: { path: a.path, type: a.type, ugid: a.ugid, roleid: a.roleid, delete: true } })}
                    >
                      Remove
                    </ConfirmButton>
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
      </QueryState>
      {add && <ACLDialog onClose={() => setAdd(false)} />}
    </Panel>
  );
}

const PATH_HINTS = ["/", "/vms", "/storage", "/network", "/nodes", "/cluster", "/access"];

function ACLDialog({ onClose }: { onClose: () => void }) {
  const [v, setV] = useState<ACLEntry>({ path: "/", type: "user", ugid: "", roleid: "", propagate: true });
  const users = $api.useQuery("get", "/access/users");
  const groups = $api.useQuery("get", "/access/groups");
  const roles = $api.useQuery("get", "/access/roles");
  const res = $api.useQuery("get", "/cluster/resources");
  const paths = [
    ...PATH_HINTS,
    ...(res.data ?? []).flatMap((r) =>
      r.type === "qemu" || r.type === "lxc"
        ? [`/vms/${r.vmid}`]
        : r.type === "storage"
          ? [`/storage/${r.storage}`]
          : r.type === "node"
            ? [`/nodes/${r.node}`, `/network/${r.node}`]
            : r.type === "network"
              ? [`/network/${r.node}/${r.name}`]
              : [],
    ),
  ];
  const ugids =
    v.type === "group"
      ? (groups.data ?? []).map((g) => g.groupid)
      : v.type === "user"
        ? (users.data ?? []).map((u) => u.userid)
        : [];
  const save = $api.useMutation("put", "/access/acl", useActionCallbacks({ invalidate: ["/access/acl"], success: "Permission added", onDone: onClose }));
  return (
    <Modal opened onClose={onClose} title="Add permission">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          save.mutate({ body: v });
        }}
      >
        <Stack>
          <Select label="Path" data={[...new Set(paths)]} value={v.path} onChange={(x) => setV({ ...v, path: x ?? "/" })} searchable required />
          <SegmentedControl
            value={v.type}
            onChange={(x) => setV({ ...v, type: x as ACLEntry["type"], ugid: "" })}
            data={[
              { value: "user", label: "User" },
              { value: "group", label: "Group" },
              { value: "token", label: "API token" },
            ]}
          />
          {v.type === "token" ? (
            <TextInput label="Token" placeholder="user@realm!tokenid" required value={v.ugid} onChange={(e) => setV({ ...v, ugid: e.currentTarget.value })} />
          ) : (
            <Select label={v.type === "group" ? "Group" : "User"} data={ugids} value={v.ugid || null} onChange={(x) => setV({ ...v, ugid: x ?? "" })} searchable required />
          )}
          <Select label="Role" data={(roles.data ?? []).map((r) => r.roleid)} value={v.roleid || null} onChange={(x) => setV({ ...v, roleid: x ?? "" })} searchable required />
          <Switch label="Propagate to sub-paths" checked={v.propagate !== false} onChange={(e) => setV({ ...v, propagate: e.currentTarget.checked })} />
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={save.isPending} disabled={!v.ugid || !v.roleid}>
              Add
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}
