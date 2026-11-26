// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { useQueries } from "@tanstack/react-query";
import { Badge, Button, Group, Modal, NumberInput, Select, Stack, Switch, Table, Text, TextInput } from "@mantine/core";
import { IconCloudUpload } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { BackupRequest, Volume } from "../../api/types";
import { EmptyRow, Panel } from "../../components/common";
import { formatBytes, formatDate, shortName } from "../../lib/format";
import { useActionCallbacks } from "../../lib/query";
import { useStorageOptions, useStorages } from "../../lib/options";

/** Backups of one guest across the node's backup storages, plus "Backup now" and restore. */
export function BackupTab({ node, vmid }: { node: string; vmid: number }) {
  const backupStorages = useStorages("backup", node);
  const storages = backupStorages.options.map((s) => s.value);
  const lists = useQueries({
    queries: storages.map((storage) => $api.queryOptions("get", "/nodes/{node}/storage/{storage}/content", { params: { path: { node, storage }, query: { content: "backup", vmid } } })),
  });
  const loaded = backupStorages.loaded && lists.every((q) => q.isSuccess || q.isError);
  const none = loaded && storages.length > 0 && lists.every((q) => (q.data ?? []).length === 0);
  const [open, setOpen] = useState(false);
  const [restore, setRestore] = useState<string | null>(null);
  return (
    <Panel
      title="Backups"
      actions={
        <Button size="xs" leftSection={<IconCloudUpload size={14} />} onClick={() => setOpen(true)}>
          Backup now
        </Button>
      }
    >
      <Table fz="sm" highlightOnHover>
        <Table.Thead>
          <Table.Tr>
            <Table.Th>Archive</Table.Th>
            <Table.Th>Storage</Table.Th>
            <Table.Th>Date</Table.Th>
            <Table.Th>Size</Table.Th>
            <Table.Th>Notes</Table.Th>
            <Table.Th />
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {backupStorages.loaded && storages.length === 0 && <EmptyRow cols={6} text={`No storage on ${node} holds backups (enable the Backups content type on a storage).`} />}
          {none && <EmptyRow cols={6} text="No backups of this guest yet. Use “Backup now”." />}
          {storages.map((s, i) => (
            <BackupRows key={s} storage={s} volumes={lists[i]?.data ?? []} onRestore={setRestore} />
          ))}
        </Table.Tbody>
      </Table>
      {open && <BackupNowDialog node={node} vmids={[vmid]} onClose={() => setOpen(false)} />}
      {restore && <RestoreDialog node={node} archive={restore} defaultVmid={vmid} onClose={() => setRestore(null)} />}
    </Panel>
  );
}

function BackupRows({ storage, volumes, onRestore }: { storage: string; volumes: Volume[]; onRestore: (v: string) => void }) {
  return (
    <>
      {volumes.map((v) => (
        <Table.Tr key={v.volid}>
          <Table.Td>
            <Text size="sm">{shortName(v.volid ?? "")}</Text>
          </Table.Td>
          <Table.Td>{storage}</Table.Td>
          <Table.Td>{formatDate(v.ctime)}</Table.Td>
          <Table.Td>{formatBytes(v.size)}</Table.Td>
          <Table.Td>
            {v.protected && (
              <Badge size="xs" color="orange" variant="light" mr={4}>
                protected
              </Badge>
            )}
            {v.notes}
          </Table.Td>
          <Table.Td>
            <Button size="xs" variant="default" onClick={() => onRestore(v.volid ?? "")}>
              Restore
            </Button>
          </Table.Td>
        </Table.Tr>
      ))}
    </>
  );
}

export function BackupNowDialog({ node, vmids, onClose }: { node: string; vmids: number[]; onClose: () => void }) {
  const { options: storages, loaded: storagesLoaded } = useStorages("backup", node);
  const [v, setV] = useState<BackupRequest>({ vmids, storage: "", mode: "snapshot", compress: "zstd" });
  const run = $api.useMutation("post", "/nodes/{node}/vzdump", useActionCallbacks({ invalidate: ["/nodes/{node}/storage"], openTask: true, onDone: onClose }));
  return (
    <Modal opened onClose={onClose} title={`Backup ${vmids.join(", ")}`}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          run.mutate({ params: { path: { node } }, body: { ...v, storage: v.storage || storages[0]?.value || "" } });
        }}
      >
        <Stack>
          <Select
            label="Storage"
            required
            data={storages}
            value={v.storage || storages[0]?.value || null}
            onChange={(x) => setV({ ...v, storage: x ?? "" })}
            nothingFoundMessage="No storage holds backups"
            error={storagesLoaded && storages.length === 0 ? `No storage on ${node} holds backups: enable the Backups content type on a storage first.` : undefined}
          />
          <Select label="Mode" data={["snapshot", "suspend", "stop"]} value={v.mode ?? "snapshot"} onChange={(x) => setV({ ...v, mode: (x ?? "snapshot") as BackupRequest["mode"] })} />
          <Select label="Compression" data={["zstd", "gzip", "lzo", "none"]} value={v.compress ?? "zstd"} onChange={(x) => setV({ ...v, compress: (x ?? "zstd") as BackupRequest["compress"] })} />
          <TextInput label="Notes" value={v.notes ?? ""} onChange={(e) => setV({ ...v, notes: e.currentTarget.value })} />
          <Switch label="Protected" checked={!!v.protected} onChange={(e) => setV({ ...v, protected: e.currentTarget.checked })} />
          <Group justify="flex-end">
            <Button type="submit" loading={run.isPending}>
              Backup
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}

export function RestoreDialog({ node, archive, defaultVmid, onClose }: { node: string; archive: string; defaultVmid?: number; onClose: () => void }) {
  const isCT = /vzdump-lxc-/.test(archive);
  const storages = useStorageOptions(isCT ? "rootdir" : "images", node);
  const [vmid, setVmid] = useState<number | string>(defaultVmid ?? "");
  const [name, setName] = useState("");
  const [storage, setStorage] = useState<string | null>(null);
  const [unique, setUnique] = useState(false);
  const [force, setForce] = useState(false);
  const [start, setStart] = useState(false);
  const run = $api.useMutation("post", "/nodes/{node}/restore", useActionCallbacks({ invalidate: ["/cluster/resources"], openTask: true, onDone: onClose }));
  return (
    <Modal opened onClose={onClose} title="Restore">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          run.mutate({ params: { path: { node } }, body: { archive, vmid: Number(vmid), name: name || undefined, storage: storage ?? undefined, unique, force, start } });
        }}
      >
        <Stack>
          <TextInput label="Archive" readOnly value={archive} />
          <NumberInput label="Target VMID" required min={100} value={vmid} onChange={setVmid} />
          <TextInput label={isCT ? "Hostname" : "Name"} placeholder="From backup configuration" value={name} onChange={(e) => setName(e.currentTarget.value)} />
          <Select
            label="Target storage"
            placeholder="From backup configuration"
            clearable
            data={storages}
            value={storage}
            onChange={setStorage}
            nothingFoundMessage={`No storage on ${node} holds ${isCT ? "container volumes" : "VM disks"}`}
          />
          <Switch label="Unique (regenerate MAC addresses)" checked={unique} onChange={(e) => setUnique(e.currentTarget.checked)} />
          <Switch label="Overwrite existing guest with this VMID" color="red" checked={force} onChange={(e) => setForce(e.currentTarget.checked)} />
          <Switch label="Start after restore" checked={start} onChange={(e) => setStart(e.currentTarget.checked)} />
          <Group justify="flex-end">
            <Button type="submit" color={force ? "red" : undefined} loading={run.isPending}>
              Restore
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}
