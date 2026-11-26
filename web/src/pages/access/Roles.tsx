// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useEffect, useState } from "react";
import { Badge, Button, Group, Modal, MultiSelect, Stack, Table, Text, TextInput } from "@mantine/core";
import { IconPlus } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { Role } from "../../api/types";
import { ConfirmButton, EmptyRow, ManagedBy, Panel, QueryState } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";

export default function Roles() {
  const roles = $api.useQuery("get", "/access/roles");
  const [edit, setEdit] = useState<Role | "new" | null>(null);
  const del = $api.useMutation("delete", "/access/roles/{roleid}", useActionCallbacks({ invalidate: ["/access/roles"], success: "Role deleted" }));
  const allPrivs = [...new Set((roles.data ?? []).flatMap((r) => r.privs))].sort();
  return (
    <Panel
      title="Roles"
      actions={
        <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setEdit("new")}>
          Create
        </Button>
      }
    >
      <QueryState q={roles}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Role</Table.Th>
                <Table.Th>Built-in</Table.Th>
                <Table.Th>Privileges</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(roles.data ?? []).length === 0 && <EmptyRow cols={4} />}
              {(roles.data ?? []).map((r) => (
                <Table.Tr key={r.roleid}>
                  <Table.Td>
                    {r.roleid} <ManagedBy by={r.managed_by} />
                  </Table.Td>
                  <Table.Td>{r.builtin ? <Badge variant="light">built-in</Badge> : ""}</Table.Td>
                  <Table.Td>
                    <Text size="xs">{r.privs.join(" ")}</Text>
                  </Table.Td>
                  <Table.Td>
                    {!r.builtin && (
                      <Group gap={4} justify="flex-end" wrap="nowrap">
                        <Button size="xs" variant="default" onClick={() => setEdit(r)}>
                          Edit
                        </Button>
                        <ConfirmButton title="Delete role" message={`Delete role ${r.roleid}?`} onConfirm={() => del.mutate({ params: { path: { roleid: r.roleid } } })}>
                          Delete
                        </ConfirmButton>
                      </Group>
                    )}
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
      </QueryState>
      {edit && <RoleDialog role={edit === "new" ? undefined : edit} privs={allPrivs} onClose={() => setEdit(null)} />}
    </Panel>
  );
}

function RoleDialog({ role, privs, onClose }: { role?: Role; privs: string[]; onClose: () => void }) {
  const [id, setId] = useState(role?.roleid ?? "");
  const [sel, setSel] = useState<string[]>(role?.privs ?? []);
  const fresh = $api.useQuery("get", "/access/roles/{roleid}", { params: { path: { roleid: role?.roleid ?? "" } } }, { enabled: !!role });
  useEffect(() => {
    if (fresh.data?.privs) setSel(fresh.data.privs);
  }, [fresh.data]);
  const cb = useActionCallbacks({ invalidate: ["/access/roles"], success: "Role saved", onDone: onClose });
  const create = $api.useMutation("post", "/access/roles", cb);
  const update = $api.useMutation("put", "/access/roles/{roleid}", cb);
  return (
    <Modal opened onClose={onClose} title={role ? `Edit role ${role.roleid}` : "Create role"} size="lg">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (role) update.mutate({ params: { path: { roleid: role.roleid } }, body: { roleid: id, privs: sel } });
          else create.mutate({ body: { roleid: id, privs: sel } });
        }}
      >
        <Stack>
          <TextInput label="Name" required disabled={!!role} value={id} onChange={(e) => setId(e.currentTarget.value)} />
          <MultiSelect label="Privileges" data={[...new Set([...privs, ...sel])]} value={sel} onChange={setSel} searchable />
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={create.isPending || update.isPending}>
              Save
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}
