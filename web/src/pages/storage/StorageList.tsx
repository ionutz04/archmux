// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Badge, Button, Group, Modal, MultiSelect, Select, SimpleGrid, Stack, Switch, Table, Text, TextInput } from "@mantine/core";
import { IconPlus, IconSearch } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { ContentType, StorageConfig } from "../../api/types";
import { ConfirmButton, EmptyRow, ManagedBy, Panel, QueryState } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";
import { useLocalNode, useNodeOptions } from "../../lib/options";

/**
 * Content types: `label` names one item (content picker), `tab` is the
 * storage view tab and the name used everywhere else in the UI (keep them
 * the same wherever a content type is mentioned, e.g. "Container templates").
 */
export const CONTENT_TYPES: { value: ContentType; label: string; tab: string }[] = [
  { value: "images", label: "Disk image", tab: "VM disks" },
  { value: "rootdir", label: "Container", tab: "CT volumes" },
  { value: "iso", label: "ISO image", tab: "ISO images" },
  { value: "vztmpl", label: "Container template", tab: "Container templates" },
  { value: "backup", label: "Backup", tab: "Backups" },
  { value: "snippets", label: "Snippets", tab: "Snippets" },
  { value: "import", label: "Import", tab: "Import" },
];

/** The UI name of a content type's volumes (storage tab label). */
export function contentTabLabel(c: ContentType): string {
  return CONTENT_TYPES.find((x) => x.value === c)?.tab ?? c;
}

const TYPES = [
  { value: "dir", label: "Directory" },
  { value: "btrfs", label: "Btrfs" },
  { value: "lvmthin", label: "LVM-thin" },
  { value: "nfs", label: "NFS" },
  { value: "zfspool", label: "ZFS pool" },
];

export default function StorageList() {
  const list = $api.useQuery("get", "/storage");
  const [edit, setEdit] = useState<StorageConfig | "new" | null>(null);
  const del = $api.useMutation("delete", "/storage/{storage}", useActionCallbacks({ invalidate: ["/storage", "/nodes/{node}/storage"], success: "Storage removed" }));
  return (
    <Panel
      title="Storage"
      actions={
        <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setEdit("new")}>
          Add
        </Button>
      }
    >
      <QueryState q={list}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>ID</Table.Th>
                <Table.Th>Type</Table.Th>
                <Table.Th>Content</Table.Th>
                <Table.Th>Path / target</Table.Th>
                <Table.Th>Shared</Table.Th>
                <Table.Th>Enabled</Table.Th>
                <Table.Th>Nodes</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(list.data ?? []).length === 0 && <EmptyRow cols={8} />}
              {(list.data ?? []).map((s) => (
                <Table.Tr key={s.storage}>
                  <Table.Td>
                    {s.storage} <ManagedBy by={s.managed_by} />
                  </Table.Td>
                  <Table.Td>{s.type}</Table.Td>
                  <Table.Td>
                    <Text size="xs">{(s.content ?? []).join(", ")}</Text>
                  </Table.Td>
                  <Table.Td>
                    <Text size="xs" ff="monospace">
                      {s.type === "nfs" ? `${s.server}:${s.export}` : s.type === "lvmthin" ? `${s.vgname}/${s.thinpool}` : s.type === "zfspool" ? s.pool : s.path}
                    </Text>
                    {s.nocow && (
                      <Badge size="xs" variant="outline">
                        nocow
                      </Badge>
                    )}
                  </Table.Td>
                  <Table.Td>{s.shared ? "yes" : "no"}</Table.Td>
                  <Table.Td>{s.disabled ? "no" : "yes"}</Table.Td>
                  <Table.Td>{(s.nodes ?? []).join(", ") || "all"}</Table.Td>
                  <Table.Td>
                    <Group gap={4} justify="flex-end" wrap="nowrap">
                      <Button size="xs" variant="default" onClick={() => setEdit(s)}>
                        Edit
                      </Button>
                      <ConfirmButton
                        title="Remove storage"
                        message={
                          <>
                            Remove the definition of <b>{s.storage}</b>? Data on it is never deleted.
                          </>
                        }
                        onConfirm={() => del.mutate({ params: { path: { storage: s.storage } } })}
                      >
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
      {edit && <StorageDialog storage={edit === "new" ? undefined : edit} onClose={() => setEdit(null)} />}
    </Panel>
  );
}

function StorageDialog({ storage, onClose }: { storage?: StorageConfig; onClose: () => void }) {
  const fresh = $api.useQuery("get", "/storage/{storage}", { params: { path: { storage: storage?.storage ?? "" } } }, { enabled: !!storage });
  const [v, setV] = useState<StorageConfig>(storage ?? { storage: "", type: "dir", content: ["images", "rootdir"] });
  const [nfsServer, setNfsServer] = useState<string | null>(null);
  const node = useLocalNode() ?? "";
  const nodes = useNodeOptions();
  const exports = $api.useQuery("get", "/nodes/{node}/scan/nfs", { params: { path: { node }, query: { server: nfsServer ?? "" } } }, { enabled: !!nfsServer && !!node });
  const cb = useActionCallbacks({ invalidate: ["/storage", "/nodes/{node}/storage"], success: "Storage saved", onDone: onClose });
  const create = $api.useMutation("post", "/storage", cb);
  const update = $api.useMutation("put", "/storage/{storage}", cb);
  const set = (k: keyof StorageConfig) => (e: React.ChangeEvent<HTMLInputElement>) => setV({ ...v, [k]: e.currentTarget.value || undefined });
  return (
    <Modal opened onClose={onClose} title={storage ? `Edit storage ${storage.storage}` : "Add storage"} size="lg">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          const { managed_by: _m, ...body } = v;
          if (storage) update.mutate({ params: { path: { storage: storage.storage } }, body: { ...body, digest: fresh.data?.digest ?? body.digest } });
          else create.mutate({ body });
        }}
      >
        <Stack>
          <SimpleGrid cols={2}>
            <TextInput label="ID" required disabled={!!storage} value={v.storage} onChange={(e) => setV({ ...v, storage: e.currentTarget.value })} />
            <Select label="Type" data={TYPES} value={v.type} disabled={!!storage} onChange={(x) => setV({ ...v, type: (x ?? "dir") as StorageConfig["type"] })} />
            {(v.type === "dir" || v.type === "btrfs") && <TextInput label="Directory" required value={v.path ?? ""} onChange={set("path")} placeholder="/var/lib/archmox" />}
            {v.type === "dir" && <Switch mt="lg" label="nodatacow (btrfs +C for images)" checked={!!v.nocow} onChange={(e) => setV({ ...v, nocow: e.currentTarget.checked })} />}
            {v.type === "lvmthin" && (
              <>
                <TextInput label="Volume group" required value={v.vgname ?? ""} onChange={set("vgname")} />
                <TextInput label="Thin pool" required value={v.thinpool ?? ""} onChange={set("thinpool")} />
              </>
            )}
            {v.type === "nfs" && (
              <>
                <TextInput
                  label="Server"
                  required
                  value={v.server ?? ""}
                  onChange={set("server")}
                  rightSection={
                    <IconSearch size={14} style={{ cursor: "pointer" }} onClick={() => setNfsServer(v.server ?? null)} aria-label="Scan exports" />
                  }
                />
                <Select
                  label="Export"
                  required
                  searchable
                  data={[...new Set([...(exports.data ?? []).map((x) => x.path ?? ""), ...(v.export ? [v.export] : [])])]}
                  value={v.export ?? null}
                  onChange={(x) => setV({ ...v, export: x ?? undefined })}
                  description="Click the magnifier to scan the server"
                />
                <TextInput label="Mount options" value={v.options ?? ""} onChange={set("options")} placeholder="vers=4.2" />
                <TextInput label="Mount point" value={v.path ?? ""} onChange={set("path")} placeholder={`/mnt/archmox/${v.storage || "<id>"}`} />
              </>
            )}
            {v.type === "zfspool" && <TextInput label="Pool" required value={v.pool ?? ""} onChange={set("pool")} />}
            {(v.type === "dir" || v.type === "nfs" || v.type === "btrfs") && (
              <Select label="Default image format" data={["qcow2", "raw", "vmdk"]} clearable value={v.format ?? null} onChange={(x) => setV({ ...v, format: (x ?? undefined) as StorageConfig["format"] })} />
            )}
          </SimpleGrid>
          <MultiSelect label="Content" data={CONTENT_TYPES.map(({ value, label }) => ({ value, label }))} value={v.content ?? []} onChange={(x) => setV({ ...v, content: x as ContentType[] })} />
          <MultiSelect label="Nodes" placeholder="All nodes" data={nodes} value={v.nodes ?? []} onChange={(x) => setV({ ...v, nodes: x })} />
          <Group>
            <Switch label="Shared" checked={!!v.shared} onChange={(e) => setV({ ...v, shared: e.currentTarget.checked })} />
            <Switch label="Enabled" checked={!v.disabled} onChange={(e) => setV({ ...v, disabled: !e.currentTarget.checked })} />
          </Group>
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={create.isPending || update.isPending}>
              {storage ? "Save" : "Add"}
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}
