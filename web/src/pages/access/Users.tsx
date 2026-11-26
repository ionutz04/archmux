// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useEffect, useState } from "react";
import { Badge, Button, Group, Modal, MultiSelect, PasswordInput, SimpleGrid, Stack, Switch, Table, Text, TextInput } from "@mantine/core";
import { IconPlus } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { User } from "../../api/types";
import { ConfirmButton, EmptyRow, ManagedBy, Panel, QueryState } from "../../components/common";
import { formatDate } from "../../lib/format";
import { useActionCallbacks } from "../../lib/query";
import ChangePasswordDialog from "./ChangePasswordDialog";

export default function Users() {
  const users = $api.useQuery("get", "/access/users");
  const [edit, setEdit] = useState<User | "new" | null>(null);
  const [perms, setPerms] = useState<string | null>(null);
  const [pw, setPw] = useState<string | null>(null);
  const del = $api.useMutation("delete", "/access/users/{userid}", useActionCallbacks({ invalidate: ["/access/users", "/access/groups"], success: "User deleted" }));
  return (
    <Panel
      title="Users"
      actions={
        <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setEdit("new")}>
          Add
        </Button>
      }
    >
      <QueryState q={users}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>User</Table.Th>
                <Table.Th>Realm</Table.Th>
                <Table.Th>Enabled</Table.Th>
                <Table.Th>Expire</Table.Th>
                <Table.Th>Name</Table.Th>
                <Table.Th>Groups</Table.Th>
                <Table.Th>Comment</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(users.data ?? []).length === 0 && <EmptyRow cols={8} />}
              {(users.data ?? []).map((u) => {
                const realm = u.userid.slice(u.userid.lastIndexOf("@") + 1);
                return (
                  <Table.Tr key={u.userid}>
                    <Table.Td>
                      {u.userid.slice(0, u.userid.lastIndexOf("@"))} <ManagedBy by={u.managed_by} />
                    </Table.Td>
                    <Table.Td>{realm}</Table.Td>
                    <Table.Td>
                      <Badge color={u.enable === false ? "gray" : "teal"} variant="light">
                        {u.enable === false ? "no" : "yes"}
                      </Badge>
                    </Table.Td>
                    <Table.Td>{u.expire ? formatDate(u.expire) : "never"}</Table.Td>
                    <Table.Td>{[u.firstname, u.lastname].filter(Boolean).join(" ")}</Table.Td>
                    <Table.Td>{(u.groups ?? []).join(", ")}</Table.Td>
                    <Table.Td>{u.comment}</Table.Td>
                    <Table.Td>
                      <Group gap={4} justify="flex-end" wrap="nowrap">
                        <Button size="xs" variant="default" onClick={() => setPerms(u.userid)}>
                          Permissions
                        </Button>
                        {realm === "local" && (
                          <Button size="xs" variant="default" onClick={() => setPw(u.userid)}>
                            Password
                          </Button>
                        )}
                        <Button size="xs" variant="default" onClick={() => setEdit(u)} disabled={u.userid === "root@pam"}>
                          Edit
                        </Button>
                        <ConfirmButton
                          title="Delete user"
                          message={`Delete ${u.userid}? Its ACL entries and API tokens are removed too.`}
                          disabled={u.userid === "root@pam"}
                          onConfirm={() => del.mutate({ params: { path: { userid: u.userid } } })}
                        >
                          Delete
                        </ConfirmButton>
                      </Group>
                    </Table.Td>
                  </Table.Tr>
                );
              })}
            </Table.Tbody>
          </Table>
        )}
      </QueryState>
      {edit && <UserDialog user={edit === "new" ? undefined : edit} onClose={() => setEdit(null)} />}
      {perms && <PermissionsDialog userid={perms} onClose={() => setPerms(null)} />}
      {pw && <ChangePasswordDialog userid={pw} onClose={() => setPw(null)} />}
    </Panel>
  );
}

function UserDialog({ user, onClose }: { user?: User; onClose: () => void }) {
  const [v, setV] = useState<User>(user ?? { userid: "", enable: true, groups: [] });
  // Start from the stored copy (and its digest) rather than the list row.
  const fresh = $api.useQuery("get", "/access/users/{userid}", { params: { path: { userid: user?.userid ?? "" } } }, { enabled: !!user });
  useEffect(() => {
    if (fresh.data?.userid) setV(fresh.data);
  }, [fresh.data]);
  const groups = $api.useQuery("get", "/access/groups");
  const cb = useActionCallbacks({ invalidate: ["/access/users", "/access/groups"], success: "User saved", onDone: onClose });
  const create = $api.useMutation("post", "/access/users", cb);
  const update = $api.useMutation("put", "/access/users/{userid}", cb);
  const isLocal = v.userid.endsWith("@local");
  return (
    <Modal opened onClose={onClose} title={user ? `Edit ${user.userid}` : "Add user"} size="lg">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          const { managed_by: _m, ...body } = v;
          if (user) update.mutate({ params: { path: { userid: user.userid } }, body });
          else create.mutate({ body });
        }}
      >
        <Stack>
          <TextInput
            label="User ID"
            description="name@realm: pam (Linux account), local (archmox password), tailscale (login@tailscale)"
            required
            disabled={!!user}
            value={v.userid}
            onChange={(e) => setV({ ...v, userid: e.currentTarget.value })}
            placeholder="alice@pam"
          />
          {!user && isLocal && <PasswordInput label="Password" required value={v.password ?? ""} onChange={(e) => setV({ ...v, password: e.currentTarget.value })} />}
          <SimpleGrid cols={2}>
            <TextInput label="First name" value={v.firstname ?? ""} onChange={(e) => setV({ ...v, firstname: e.currentTarget.value })} />
            <TextInput label="Last name" value={v.lastname ?? ""} onChange={(e) => setV({ ...v, lastname: e.currentTarget.value })} />
            <TextInput label="E-mail" value={v.email ?? ""} onChange={(e) => setV({ ...v, email: e.currentTarget.value })} />
            <TextInput
              label="Expire"
              type="date"
              value={v.expire ? v.expire.slice(0, 10) : ""}
              onChange={(e) => setV({ ...v, expire: e.currentTarget.value ? new Date(e.currentTarget.value).toISOString() : undefined })}
            />
          </SimpleGrid>
          <MultiSelect label="Groups" data={(groups.data ?? []).map((g) => g.groupid)} value={v.groups ?? []} onChange={(x) => setV({ ...v, groups: x })} />
          <TextInput label="Comment" value={v.comment ?? ""} onChange={(e) => setV({ ...v, comment: e.currentTarget.value })} />
          <Switch label="Enabled" checked={v.enable !== false} onChange={(e) => setV({ ...v, enable: e.currentTarget.checked })} />
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={create.isPending || update.isPending}>
              {user ? "Save" : "Add"}
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}

export function PermissionsDialog({ userid, onClose }: { userid: string; onClose: () => void }) {
  const perms = $api.useQuery("get", "/access/permissions", { params: { query: { userid } } });
  const rows = Object.entries(perms.data ?? {}).sort(([a], [b]) => a.localeCompare(b));
  return (
    <Modal opened onClose={onClose} title={`Effective permissions: ${userid}`} size="lg">
      <QueryState q={perms}>
        {() => (
          <Table fz="sm">
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Path</Table.Th>
                <Table.Th>Privileges</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {rows.length === 0 && <EmptyRow cols={2} text="No privileges." />}
              {rows.map(([path, privs]) => (
                <Table.Tr key={path}>
                  <Table.Td>
                    <Text ff="monospace" size="sm">
                      {path}
                    </Text>
                  </Table.Td>
                  <Table.Td>
                    <Group gap={4}>
                      {privs.map((p) => (
                        <Badge key={p} size="xs" variant="light">
                          {p}
                        </Badge>
                      ))}
                    </Group>
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
      </QueryState>
    </Modal>
  );
}
