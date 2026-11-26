// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { ActionIcon, Button, Group, Modal, Stack, Table, Text, TextInput } from "@mantine/core";
import { IconPlus, IconX } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { Pool } from "../../api/types";
import { ConfirmButton, EmptyRow, ManagedBy, Panel, QueryState } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";

export default function Pools() {
  const pools = $api.useQuery("get", "/pools");
  const [edit, setEdit] = useState<string | "new" | null>(null);
  const del = $api.useMutation("delete", "/pools/{poolid}", useActionCallbacks({ invalidate: ["/pools"], success: "Pool deleted" }));
  return (
    <Panel
      title="Resource pools"
      actions={
        <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setEdit("new")}>
          Create
        </Button>
      }
    >
      <Text size="xs" c="dimmed" mb="xs">
        ACL entries on /pool/&lt;name&gt; also apply to the member guests and storages. A guest is in at most one pool.
      </Text>
      <QueryState q={pools}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Pool</Table.Th>
                <Table.Th>Comment</Table.Th>
                <Table.Th>Guests</Table.Th>
                <Table.Th>Storage</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(pools.data ?? []).length === 0 && <EmptyRow cols={5} text="No pools" />}
              {(pools.data ?? []).map((p) => (
                <Table.Tr key={p.poolid} data-testid={`pool-${p.poolid}`}>
                  <Table.Td>
                    {p.poolid} <ManagedBy by={p.managed_by} />
                  </Table.Td>
                  <Table.Td>{p.comment}</Table.Td>
                  <Table.Td>{(p.vms ?? []).join(", ")}</Table.Td>
                  <Table.Td>{(p.storage ?? []).join(", ")}</Table.Td>
                  <Table.Td>
                    <Group gap={4} justify="flex-end">
                      <Button size="xs" variant="default" onClick={() => setEdit(p.poolid)}>
                        Edit
                      </Button>
                      <ConfirmButton title="Delete pool" message={`Delete pool ${p.poolid}? It must be empty.`} onConfirm={() => del.mutate({ params: { path: { poolid: p.poolid } } })}>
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
      {edit === "new" && <CreateDialog onClose={() => setEdit(null)} />}
      {edit && edit !== "new" && <EditDialog poolid={edit} onClose={() => setEdit(null)} />}
    </Panel>
  );
}

function CreateDialog({ onClose }: { onClose: () => void }) {
  const [poolid, setPoolid] = useState("");
  const [comment, setComment] = useState("");
  const create = $api.useMutation("post", "/pools", useActionCallbacks({ invalidate: ["/pools"], success: "Pool created", onDone: onClose }));
  return (
    <Modal opened onClose={onClose} title="Create pool">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          create.mutate({ body: { poolid, comment: comment || undefined } });
        }}
      >
        <Stack>
          <TextInput label="Name" required value={poolid} onChange={(e) => setPoolid(e.currentTarget.value)} />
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

function EditDialog({ poolid, onClose }: { poolid: string; onClose: () => void }) {
  const pool = $api.useQuery("get", "/pools/{poolid}", { params: { path: { poolid } } });
  return (
    <Modal opened onClose={onClose} title={`Pool ${poolid}`} size="lg">
      <QueryState q={pool}>{() => pool.data && <PoolForm key={pool.data.digest ?? poolid} pool={pool.data} onClose={onClose} />}</QueryState>
    </Modal>
  );
}

function PoolForm({ pool, onClose }: { pool: Pool; onClose: () => void }) {
  const [comment, setComment] = useState(pool.comment ?? "");
  const [vmid, setVmid] = useState("");
  const [storage, setStorage] = useState("");
  const update = $api.useMutation("put", "/pools/{poolid}", useActionCallbacks({ invalidate: ["/pools"] }));
  const path = { params: { path: { poolid: pool.poolid } } };
  const addVM = () => {
    const n = Number(vmid);
    if (!Number.isInteger(n) || n <= 0) return;
    update.mutate({ ...path, body: { vms: [n] } });
    setVmid("");
  };
  const addStorage = () => {
    if (!storage.trim()) return;
    update.mutate({ ...path, body: { storage: [storage.trim()] } });
    setStorage("");
  };
  return (
    <Stack>
      <Group align="flex-end">
        <TextInput label="Comment" style={{ flex: 1 }} value={comment} onChange={(e) => setComment(e.currentTarget.value)} />
        <Button variant="default" onClick={() => update.mutate({ ...path, body: { comment } })}>
          Save comment
        </Button>
      </Group>
      <Members
        title="Guests"
        items={(pool.vms ?? []).map(String)}
        value={vmid}
        onChange={setVmid}
        label="VMID"
        onAdd={addVM}
        onRemove={(v) => update.mutate({ ...path, body: { vms: [Number(v)], delete: true } })}
      />
      <Members
        title="Storage"
        items={pool.storage ?? []}
        value={storage}
        onChange={setStorage}
        label="Storage ID"
        onAdd={addStorage}
        onRemove={(v) => update.mutate({ ...path, body: { storage: [v], delete: true } })}
      />
      <Group justify="flex-end">
        <Button onClick={onClose}>Close</Button>
      </Group>
    </Stack>
  );
}

function Members({
  title,
  items,
  value,
  onChange,
  label,
  onAdd,
  onRemove,
}: {
  title: string;
  items: string[];
  value: string;
  onChange: (v: string) => void;
  label: string;
  onAdd: () => void;
  onRemove: (v: string) => void;
}) {
  return (
    <Stack gap={4}>
      <Text fw={600} size="sm">
        {title}
      </Text>
      <Table fz="sm">
        <Table.Tbody>
          {items.length === 0 && <EmptyRow cols={2} text="None" />}
          {items.map((i) => (
            <Table.Tr key={i}>
              <Table.Td>{i}</Table.Td>
              <Table.Td w={40}>
                <ActionIcon variant="subtle" color="red" size="sm" aria-label={`Remove ${i}`} onClick={() => onRemove(i)}>
                  <IconX size={14} />
                </ActionIcon>
              </Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
      <Group align="flex-end" gap="xs">
        <TextInput aria-label={`Add ${label}`} placeholder={label} size="xs" value={value} onChange={(e) => onChange(e.currentTarget.value)} />
        <Button size="xs" variant="default" onClick={onAdd}>
          Add
        </Button>
      </Group>
    </Stack>
  );
}
