// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Badge, Button, Group, Modal, Stack, Switch, Table, Text, TextInput } from "@mantine/core";
import { IconPlus } from "@tabler/icons-react";
import { $api } from "../../api/client";
import { ConfirmButton, EmptyRow, Panel, QueryState } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";

const INV = ["/cluster/firewall/ipset"];

export default function IPSets() {
  const sets = $api.useQuery("get", "/cluster/firewall/ipset");
  const [selected, setSelected] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const del = $api.useMutation("delete", "/cluster/firewall/ipset/{name}", useActionCallbacks({ invalidate: INV, success: "IP set deleted" }));
  return (
    <Stack>
      <Panel
        title="IP sets"
        actions={
          <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setCreating(true)}>
            Create
          </Button>
        }
      >
        <Text size="xs" c="dimmed" mb="xs">
          Reference a set in a rule's source or destination as <code>+name</code>.
        </Text>
        <QueryState q={sets}>
          {() => (
            <Table fz="sm" highlightOnHover>
              <Table.Thead>
                <Table.Tr>
                  <Table.Th>Name</Table.Th>
                  <Table.Th>Comment</Table.Th>
                  <Table.Th>Entries</Table.Th>
                  <Table.Th />
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {(sets.data ?? []).length === 0 && <EmptyRow cols={4} text="No IP sets" />}
                {(sets.data ?? []).map((s) => (
                  <Table.Tr key={s.name} data-testid={`ipset-${s.name}`} style={{ background: selected === s.name ? "var(--mantine-color-default-hover)" : undefined }}>
                    <Table.Td>{s.name}</Table.Td>
                    <Table.Td>{s.comment}</Table.Td>
                    <Table.Td>{(s.entries ?? []).length}</Table.Td>
                    <Table.Td>
                      <Group gap={4} justify="flex-end">
                        <Button size="xs" variant="default" onClick={() => setSelected(s.name)}>
                          Entries
                        </Button>
                        <ConfirmButton
                          title="Delete IP set"
                          message={`Delete IP set ${s.name}? It is refused while a rule references +${s.name}.`}
                          onConfirm={() => {
                            if (selected === s.name) setSelected(null);
                            del.mutate({ params: { path: { name: s.name } } });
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
      {selected && <Entries key={selected} name={selected} />}
      {creating && <CreateSet onClose={() => setCreating(false)} onCreated={setSelected} />}
    </Stack>
  );
}

function CreateSet({ onClose, onCreated }: { onClose: () => void; onCreated: (n: string) => void }) {
  const [name, setName] = useState("");
  const [comment, setComment] = useState("");
  const create = $api.useMutation(
    "post",
    "/cluster/firewall/ipset",
    useActionCallbacks({
      invalidate: INV,
      success: "IP set created",
      onDone: () => {
        onCreated(name);
        onClose();
      },
    }),
  );
  return (
    <Modal opened onClose={onClose} title="Create IP set">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          create.mutate({ body: { name, comment: comment || undefined } });
        }}
      >
        <Stack>
          <TextInput label="Name" required pattern="^[a-zA-Z][a-zA-Z0-9_\-]{0,31}$" value={name} onChange={(e) => setName(e.currentTarget.value)} />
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

function Entries({ name }: { name: string }) {
  const entries = $api.useQuery("get", "/cluster/firewall/ipset/{name}", { params: { path: { name } } });
  const [cidr, setCidr] = useState("");
  const [comment, setComment] = useState("");
  const [nomatch, setNomatch] = useState(false);
  const cb = useActionCallbacks({ invalidate: INV });
  const add = $api.useMutation(
    "post",
    "/cluster/firewall/ipset/{name}",
    useActionCallbacks({
      invalidate: INV,
      onDone: () => {
        setCidr("");
        setComment("");
        setNomatch(false);
      },
    }),
  );
  const del = $api.useMutation("delete", "/cluster/firewall/ipset/{name}/{cidr}", cb);
  return (
    <Panel title={`Entries of ${name}`}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          add.mutate({ params: { path: { name } }, body: { cidr: cidr.trim(), nomatch: nomatch || undefined, comment: comment || undefined } });
        }}
      >
        <Group align="flex-end" mb="xs">
          <TextInput label="Address or CIDR" required placeholder="10.0.0.0/8" value={cidr} onChange={(e) => setCidr(e.currentTarget.value)} />
          <TextInput label="Comment" value={comment} onChange={(e) => setComment(e.currentTarget.value)} />
          <Switch label="Exclude (nomatch)" checked={nomatch} onChange={(e) => setNomatch(e.currentTarget.checked)} />
          <Button type="submit" loading={add.isPending}>
            Add
          </Button>
        </Group>
      </form>
      <QueryState q={entries}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Address</Table.Th>
                <Table.Th>Comment</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(entries.data ?? []).length === 0 && <EmptyRow cols={3} text="No entries" />}
              {(entries.data ?? []).map((e) => (
                <Table.Tr key={e.cidr}>
                  <Table.Td>
                    {e.cidr}{" "}
                    {e.nomatch && (
                      <Badge size="xs" color="orange" variant="light">
                        nomatch
                      </Badge>
                    )}
                  </Table.Td>
                  <Table.Td>{e.comment}</Table.Td>
                  <Table.Td>
                    <Group justify="flex-end">
                      <ConfirmButton title="Remove entry" message={`Remove ${e.cidr} from ${name}?`} onConfirm={() => del.mutate({ params: { path: { name, cidr: e.cidr } } })}>
                        Remove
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
  );
}
