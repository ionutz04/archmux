// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useEffect, useState } from "react";
import { Button, Group, Modal, Stack, Table, TextInput } from "@mantine/core";
import { IconPlus } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { Group as GroupT } from "../../api/types";
import { ConfirmButton, EmptyRow, ManagedBy, Panel, QueryState } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";

export default function Groups() {
  const groups = $api.useQuery("get", "/access/groups");
  const [edit, setEdit] = useState<GroupT | "new" | null>(null);
  const del = $api.useMutation("delete", "/access/groups/{groupid}", useActionCallbacks({ invalidate: ["/access/groups"], success: "Group deleted" }));
  return (
    <Panel
      title="Groups"
      actions={
        <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setEdit("new")}>
          Add
        </Button>
      }
    >
      <QueryState q={groups}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Group</Table.Th>
                <Table.Th>Comment</Table.Th>
                <Table.Th>Members</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(groups.data ?? []).length === 0 && <EmptyRow cols={4} />}
              {(groups.data ?? []).map((g) => (
                <Table.Tr key={g.groupid}>
                  <Table.Td>
                    {g.groupid} <ManagedBy by={g.managed_by} />
                  </Table.Td>
                  <Table.Td>{g.comment}</Table.Td>
                  <Table.Td>{(g.members ?? []).join(", ")}</Table.Td>
                  <Table.Td>
                    <Group gap={4} justify="flex-end">
                      <Button size="xs" variant="default" onClick={() => setEdit(g)}>
                        Edit
                      </Button>
                      <ConfirmButton title="Delete group" message={`Delete group ${g.groupid}?`} onConfirm={() => del.mutate({ params: { path: { groupid: g.groupid } } })}>
                        Delete
                      </ConfirmButton>
                    </Group>
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
      </QueryState>
      {edit && <GroupDialog group={edit === "new" ? undefined : edit} onClose={() => setEdit(null)} />}
    </Panel>
  );
}

function GroupDialog({ group, onClose }: { group?: GroupT; onClose: () => void }) {
  const [id, setId] = useState(group?.groupid ?? "");
  const [comment, setComment] = useState(group?.comment ?? "");
  const fresh = $api.useQuery("get", "/access/groups/{groupid}", { params: { path: { groupid: group?.groupid ?? "" } } }, { enabled: !!group });
  useEffect(() => {
    if (fresh.data?.groupid) setComment(fresh.data.comment ?? "");
  }, [fresh.data]);
  const cb = useActionCallbacks({ invalidate: ["/access/groups"], success: "Group saved", onDone: onClose });
  const create = $api.useMutation("post", "/access/groups", cb);
  const update = $api.useMutation("put", "/access/groups/{groupid}", cb);
  return (
    <Modal opened onClose={onClose} title={group ? `Edit group ${group.groupid}` : "Add group"}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (group) update.mutate({ params: { path: { groupid: group.groupid } }, body: { groupid: id, comment } });
          else create.mutate({ body: { groupid: id, comment } });
        }}
      >
        <Stack>
          <TextInput label="Name" required disabled={!!group} value={id} onChange={(e) => setId(e.currentTarget.value)} />
          <TextInput label="Comment" value={comment} onChange={(e) => setComment(e.currentTarget.value)} />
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
