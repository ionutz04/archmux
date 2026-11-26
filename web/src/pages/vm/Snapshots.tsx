// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Button, Checkbox, Group, Modal, Stack, Table, Text, Textarea, TextInput } from "@mantine/core";
import { IconCamera, IconPointFilled } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { GuestType, Snapshot } from "../../api/types";
import { ConfirmButton, EmptyRow, InfoTable, Panel, QueryState } from "../../components/common";
import { formatDate } from "../../lib/format";
import { useActionCallbacks } from "../../lib/query";

/** Orders snapshots as a tree (parent → children) and returns [snapshot, depth] pairs. */
export function snapshotTree(list: Snapshot[]): [Snapshot, number][] {
  const byParent = new Map<string, Snapshot[]>();
  const names = new Set(list.map((s) => s.name));
  for (const s of list) {
    const p = s.parent && names.has(s.parent) ? s.parent : "";
    if (!byParent.has(p)) byParent.set(p, []);
    byParent.get(p)!.push(s);
  }
  const out: [Snapshot, number][] = [];
  const walk = (p: string, depth: number) => {
    const kids = (byParent.get(p) ?? []).sort((a, b) => (a.current ? 1 : 0) - (b.current ? 1 : 0) || (a.snaptime ?? "").localeCompare(b.snaptime ?? ""));
    for (const k of kids) {
      out.push([k, depth]);
      if (k.name && !k.current) walk(k.name, depth + 1);
    }
  };
  walk("", 0);
  return out;
}

export function Snapshots({ node, vmid, type, running }: { node: string; vmid: number; type: GuestType; running: boolean }) {
  const p = { params: { path: { node, vmid } } };
  const qemu = $api.useQuery("get", "/nodes/{node}/qemu/{vmid}/snapshot", p, { enabled: type === "qemu" });
  const lxc = $api.useQuery("get", "/nodes/{node}/lxc/{vmid}/snapshot", p, { enabled: type === "lxc" });
  const q = type === "qemu" ? qemu : lxc;
  const cb = useActionCallbacks({ invalidate: [`/nodes/{node}/${type}/{vmid}/snapshot`, `/nodes/{node}/${type}/{vmid}/config`] });
  const delQ = $api.useMutation("delete", "/nodes/{node}/qemu/{vmid}/snapshot/{snapname}", cb);
  const delL = $api.useMutation("delete", "/nodes/{node}/lxc/{vmid}/snapshot/{snapname}", cb);
  const rbQ = $api.useMutation("post", "/nodes/{node}/qemu/{vmid}/snapshot/{snapname}/rollback", cb);
  const rbL = $api.useMutation("post", "/nodes/{node}/lxc/{vmid}/snapshot/{snapname}/rollback", cb);
  const [take, setTake] = useState(false);
  const [view, setView] = useState<string | null>(null);
  const [startAfter, setStartAfter] = useState(false);
  const rows = snapshotTree(q.data ?? []);
  return (
    <Panel
      title="Snapshots"
      actions={
        <Button size="xs" leftSection={<IconCamera size={14} />} onClick={() => setTake(true)}>
          Take snapshot
        </Button>
      }
    >
      <QueryState q={q}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Name</Table.Th>
                <Table.Th>RAM</Table.Th>
                <Table.Th>Date</Table.Th>
                <Table.Th>Description</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {rows.length === 0 && <EmptyRow cols={5} text="No snapshots." />}
              {rows.map(([s, depth]) => (
                <Table.Tr key={s.name}>
                  <Table.Td style={{ paddingLeft: 12 + depth * 18 }}>
                    <Group gap={4}>
                      {s.current ? <IconPointFilled size={14} color="var(--mantine-color-orange-6)" /> : <IconCamera size={14} />}
                      <Text size="sm" fw={s.current ? 600 : 400}>
                        {s.current ? "NOW" : s.name}
                      </Text>
                    </Group>
                  </Table.Td>
                  <Table.Td>{s.vmstate ? "yes" : ""}</Table.Td>
                  <Table.Td>{s.current ? "" : formatDate(s.snaptime)}</Table.Td>
                  <Table.Td>{s.description}</Table.Td>
                  <Table.Td>
                    {!s.current && (
                      <Group gap={4} justify="flex-end" wrap="nowrap">
                        {type === "qemu" && (
                          <Button size="xs" variant="default" onClick={() => setView(s.name ?? "")}>
                            Details
                          </Button>
                        )}
                        <ConfirmButton
                          title="Rollback"
                          color="orange"
                          message={
                            <>
                              Roll back to <b>{s.name}</b>? The current state is lost.
                            </>
                          }
                          extra={type === "qemu" ? <Checkbox label="Start the VM after rollback" checked={startAfter} onChange={(e) => setStartAfter(e.currentTarget.checked)} /> : undefined}
                          onConfirm={() => {
                            const path = { node, vmid, snapname: s.name ?? "" };
                            if (type === "qemu") rbQ.mutate({ params: { path }, body: { start: startAfter } });
                            else rbL.mutate({ params: { path } });
                          }}
                        >
                          Rollback
                        </ConfirmButton>
                        <ConfirmButton
                          title="Delete snapshot"
                          message={`Delete snapshot ${s.name}?`}
                          onConfirm={() => {
                            const path = { node, vmid, snapname: s.name ?? "" };
                            if (type === "qemu") delQ.mutate({ params: { path } });
                            else delL.mutate({ params: { path } });
                          }}
                        >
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
      {take && <TakeSnapshot node={node} vmid={vmid} type={type} running={running} onClose={() => setTake(false)} />}
      {view && <SnapshotDetails node={node} vmid={vmid} name={view} onClose={() => setView(null)} />}
    </Panel>
  );
}

function TakeSnapshot({ node, vmid, type, running, onClose }: { node: string; vmid: number; type: GuestType; running: boolean; onClose: () => void }) {
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [vmstate, setVmstate] = useState(false);
  const cb = useActionCallbacks({ invalidate: [`/nodes/{node}/${type}/{vmid}/snapshot`], onDone: onClose });
  const q = $api.useMutation("post", "/nodes/{node}/qemu/{vmid}/snapshot", cb);
  const l = $api.useMutation("post", "/nodes/{node}/lxc/{vmid}/snapshot", cb);
  const valid = /^[A-Za-z][A-Za-z0-9_-]{0,39}$/.test(name);
  return (
    <Modal opened onClose={onClose} title="Take snapshot">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          const params = { path: { node, vmid } };
          if (type === "qemu") q.mutate({ params, body: { name, description, vmstate } });
          else l.mutate({ params, body: { name, description } });
        }}
      >
        <Stack>
          <TextInput
            label="Name"
            required
            value={name}
            onChange={(e) => setName(e.currentTarget.value)}
            error={name && !valid ? "letters, digits, _ and -; must start with a letter" : undefined}
          />
          {type === "qemu" && <Checkbox label="Include RAM" disabled={!running} checked={vmstate} onChange={(e) => setVmstate(e.currentTarget.checked)} />}
          <Textarea label="Description" value={description} onChange={(e) => setDescription(e.currentTarget.value)} />
          <Group justify="flex-end">
            <Button type="submit" disabled={!valid} loading={q.isPending || l.isPending}>
              Take snapshot
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}

function SnapshotDetails({ node, vmid, name, onClose }: { node: string; vmid: number; name: string; onClose: () => void }) {
  const s = $api.useQuery("get", "/nodes/{node}/qemu/{vmid}/snapshot/{snapname}", { params: { path: { node, vmid, snapname: name } } });
  return (
    <Modal opened onClose={onClose} title={`Snapshot ${name}`}>
      <QueryState q={s}>
        {() => (
          <InfoTable
            rows={[
              ["Name", s.data?.name],
              ["Parent", s.data?.parent],
              ["Date", formatDate(s.data?.snaptime)],
              ["RAM included", s.data?.vmstate ? "yes" : "no"],
              ["Description", s.data?.description],
            ]}
          />
        )}
      </QueryState>
    </Modal>
  );
}
