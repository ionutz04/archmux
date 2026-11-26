// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { ActionIcon, Badge, Button, Group, Modal, Stack, Table, Text, TextInput } from "@mantine/core";
import { IconArrowDown, IconArrowUp, IconPlus } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { FirewallRule } from "../../api/types";
import { ConfirmButton, EmptyRow, Panel, QueryState } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";
import { RuleDialog } from "./FirewallPanel";

const INV = ["/cluster/firewall/groups"];

export default function SecurityGroups() {
  const groups = $api.useQuery("get", "/cluster/firewall/groups");
  const [selected, setSelected] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const del = $api.useMutation("delete", "/cluster/firewall/groups/{group}", useActionCallbacks({ invalidate: INV, success: "Security group deleted" }));
  return (
    <Stack>
      <Panel
        title="Security groups"
        actions={
          <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setCreating(true)}>
            Create
          </Button>
        }
      >
        <Text size="xs" c="dimmed" mb="xs">
          A group is a named rule list; add a rule of direction "group" to a datacenter, node or guest firewall to apply it. Groups cannot nest.
        </Text>
        <QueryState q={groups}>
          {() => (
            <Table fz="sm" highlightOnHover>
              <Table.Thead>
                <Table.Tr>
                  <Table.Th>Group</Table.Th>
                  <Table.Th>Comment</Table.Th>
                  <Table.Th>Rules</Table.Th>
                  <Table.Th />
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {(groups.data ?? []).length === 0 && <EmptyRow cols={4} text="No security groups" />}
                {(groups.data ?? []).map((g) => (
                  <Table.Tr key={g.group} data-testid={`fwgroup-${g.group}`} style={{ background: selected === g.group ? "var(--mantine-color-default-hover)" : undefined }}>
                    <Table.Td>{g.group}</Table.Td>
                    <Table.Td>{g.comment}</Table.Td>
                    <Table.Td>{(g.rules ?? []).length}</Table.Td>
                    <Table.Td>
                      <Group gap={4} justify="flex-end">
                        <Button size="xs" variant="default" onClick={() => setSelected(g.group)}>
                          Rules
                        </Button>
                        <ConfirmButton
                          title="Delete security group"
                          message={`Delete security group ${g.group}? It is refused while a rule references it.`}
                          onConfirm={() => {
                            if (selected === g.group) setSelected(null);
                            del.mutate({ params: { path: { group: g.group } } });
                          }}
                        >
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
      </Panel>
      {selected && <GroupRules key={selected} group={selected} />}
      {creating && <CreateGroup onClose={() => setCreating(false)} onCreated={setSelected} />}
    </Stack>
  );
}

function CreateGroup({ onClose, onCreated }: { onClose: () => void; onCreated: (g: string) => void }) {
  const [group, setGroup] = useState("");
  const [comment, setComment] = useState("");
  const create = $api.useMutation(
    "post",
    "/cluster/firewall/groups",
    useActionCallbacks({
      invalidate: INV,
      success: "Security group created",
      onDone: () => {
        onCreated(group);
        onClose();
      },
    }),
  );
  return (
    <Modal opened onClose={onClose} title="Create security group">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          create.mutate({ body: { group, comment: comment || undefined } });
        }}
      >
        <Stack>
          <TextInput label="Name" required pattern="^[a-zA-Z][a-zA-Z0-9_\-]{0,31}$" value={group} onChange={(e) => setGroup(e.currentTarget.value)} />
          <TextInput label="Comment" value={comment} onChange={(e) => setComment(e.currentTarget.value)} />
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={create.isPending}>
              Create
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}

function GroupRules({ group }: { group: string }) {
  const p = { params: { path: { group } } };
  const rules = $api.useQuery("get", "/cluster/firewall/groups/{group}", p);
  const cb = useActionCallbacks({ invalidate: INV });
  const add = $api.useMutation("post", "/cluster/firewall/groups/{group}", cb);
  const upd = $api.useMutation("put", "/cluster/firewall/groups/{group}/{pos}", cb);
  const del = $api.useMutation("delete", "/cluster/firewall/groups/{group}/{pos}", cb);
  const [edit, setEdit] = useState<FirewallRule | "new" | null>(null);
  const list = rules.data ?? [];
  const at = (pos: number) => ({ params: { path: { group, pos } } });
  return (
    <Panel
      title={`Rules of ${group}`}
      actions={
        <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setEdit("new")}>
          Add rule
        </Button>
      }
    >
      <QueryState q={rules}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>#</Table.Th>
                <Table.Th>On</Table.Th>
                <Table.Th>Direction</Table.Th>
                <Table.Th>Action</Table.Th>
                <Table.Th>Macro</Table.Th>
                <Table.Th>Source</Table.Th>
                <Table.Th>Dest</Table.Th>
                <Table.Th>Proto</Table.Th>
                <Table.Th>Port</Table.Th>
                <Table.Th>Comment</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {list.length === 0 && <EmptyRow cols={11} text="No rules" />}
              {list.map((r, i) => {
                const pos = r.pos ?? i;
                return (
                  <Table.Tr key={pos} style={{ opacity: r.enable === false ? 0.5 : 1 }}>
                    <Table.Td>{pos}</Table.Td>
                    <Table.Td>{r.enable === false ? "no" : "yes"}</Table.Td>
                    <Table.Td>{r.type}</Table.Td>
                    <Table.Td>
                      <Badge color={r.action === "ACCEPT" ? "teal" : r.action === "DROP" ? "red" : "orange"} variant="light">
                        {r.action}
                      </Badge>
                    </Table.Td>
                    <Table.Td>{r.macro}</Table.Td>
                    <Table.Td>{r.source}</Table.Td>
                    <Table.Td>{r.dest}</Table.Td>
                    <Table.Td>{r.proto}</Table.Td>
                    <Table.Td>{r.dport}</Table.Td>
                    <Table.Td>{r.comment}</Table.Td>
                    <Table.Td>
                      <Group gap={2} wrap="nowrap" justify="flex-end">
                        <ActionIcon variant="subtle" size="sm" disabled={pos === 0} onClick={() => upd.mutate({ ...at(pos), body: { ...r, moveto: pos - 1 } })} aria-label="Move up">
                          <IconArrowUp size={14} />
                        </ActionIcon>
                        <ActionIcon variant="subtle" size="sm" disabled={pos === list.length - 1} onClick={() => upd.mutate({ ...at(pos), body: { ...r, moveto: pos + 1 } })} aria-label="Move down">
                          <IconArrowDown size={14} />
                        </ActionIcon>
                        <Button size="xs" variant="default" onClick={() => setEdit(r)}>
                          Edit
                        </Button>
                        <ConfirmButton title="Delete rule" message={`Delete rule #${pos} of ${group}?`} onConfirm={() => del.mutate(at(pos))}>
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
      {edit && (
        <RuleDialog
          rule={edit === "new" ? undefined : edit}
          noGroups
          onClose={() => setEdit(null)}
          onSave={(r) => {
            if (edit === "new") add.mutate({ ...p, body: r });
            else upd.mutate({ ...at(edit.pos ?? 0), body: r });
            setEdit(null);
          }}
        />
      )}
    </Panel>
  );
}
