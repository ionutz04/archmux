// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import {
  Alert,
  Badge,
  Button,
  FileInput,
  Group,
  Loader,
  Modal,
  NumberInput,
  Progress,
  ScrollArea,
  Select,
  SimpleGrid,
  Stack,
  Switch,
  Table,
  Text,
  Textarea,
  TextInput,
} from "@mantine/core";
import { IconDatabase, IconDownload, IconList, IconPlus, IconTemplate, IconUpload } from "@tabler/icons-react";
import { useParams } from "react-router";
import { $api } from "../../api/client";
import type { ContentType, Volume } from "../../api/types";
import { ConfirmButton, EmptyRow, InfoTable, Panel, QueryState, UsageBar } from "../../components/common";
import { StorageRRD } from "../../components/charts/RRD";
import { ObjectView, type TabDef } from "../../components/ObjectView";
import { StatusBadge } from "../../components/StatusIcon";
import { useTasks } from "../../components/tasks/TaskContext";
import { formatBytes, formatDate, shortName } from "../../lib/format";
import { errorMessage, invalidatePaths, notifyError, useActionCallbacks } from "../../lib/query";
import { useVolumes } from "../../lib/options";
import { storagePath } from "../../lib/routes";
import { uploadFile } from "../../lib/upload";
import { useQueryClient } from "@tanstack/react-query";
import { CONTENT_TYPES, contentTabLabel } from "./StorageList";
import { RestoreDialog } from "../vm/BackupTab";

const ic = { size: 16 };

export default function StorageView() {
  const { node = "", storage = "" } = useParams();
  const cfg = $api.useQuery("get", "/storage/{storage}", { params: { path: { storage } } });
  const content = cfg.data?.content ?? [];
  const tabs: TabDef[] = [
    { value: "summary", label: "Summary", icon: <IconList {...ic} />, render: () => <StorageSummary node={node} storage={storage} /> },
    ...CONTENT_TYPES.filter((c) => content.includes(c.value)).map((c) => ({
      value: c.value,
      label: c.tab,
      icon: <IconDatabase {...ic} />,
      render: () => <ContentTable key={c.value} node={node} storage={storage} content={c.value} />,
    })),
  ];
  return <ObjectView base={storagePath(node, storage).replace(/\/summary$/, "")} icon={<IconDatabase />} title={`Storage ${storage} on node ${node}`} tabs={tabs} loading={cfg.isLoading} />;
}

function StorageSummary({ node, storage }: { node: string; storage: string }) {
  const st = $api.useQuery("get", "/nodes/{node}/storage/{storage}/status", { params: { path: { node, storage } } }, { refetchInterval: 30_000 });
  const cfg = $api.useQuery("get", "/storage/{storage}", { params: { path: { storage } } });
  return (
    <Stack gap="xs">
      <SimpleGrid cols={{ base: 1, md: 2 }} spacing="xs">
        <Panel title="Status">
          <QueryState q={st}>
            {() => (
              <Stack>
                <InfoTable
                  rows={[
                    ["Type", st.data?.type],
                    ["Enabled", st.data?.enabled ? "yes" : "no"],
                    ["Active", <StatusBadge status={st.data?.active ? "active" : "inactive"} />],
                    ["Shared", st.data?.shared ? "yes" : "no"],
                    ["Content", (st.data?.content ?? []).join(", ")],
                  ]}
                />
                {st.data?.error && <Alert color="red">{st.data.error}</Alert>}
                <UsageBar label="Usage" used={st.data?.used} total={st.data?.total} text={`${formatBytes(st.data?.used)} of ${formatBytes(st.data?.total)} (${formatBytes(st.data?.avail)} free)`} />
              </Stack>
            )}
          </QueryState>
        </Panel>
        <Panel title="Configuration">
          <InfoTable
            rows={[
              ["Path", cfg.data?.path],
              ["Server / export", cfg.data?.server ? `${cfg.data.server}:${cfg.data.export}` : undefined],
              ["VG / thin pool", cfg.data?.vgname ? `${cfg.data.vgname}/${cfg.data.thinpool}` : undefined],
              ["Format", cfg.data?.format],
              ["nodatacow", cfg.data?.nocow ? "yes" : "no"],
              ["Managed by", cfg.data?.managed_by || "UI/API"],
            ].filter(([, v]) => v !== undefined) as [string, React.ReactNode][]}
          />
        </Panel>
      </SimpleGrid>
      <StorageRRD node={node} storage={storage} />
    </Stack>
  );
}

function ContentTable({ node, storage, content }: { node: string; storage: string; content: ContentType }) {
  const list = $api.useQuery("get", "/nodes/{node}/storage/{storage}/content", { params: { path: { node, storage }, query: { content } } }, { refetchInterval: 30_000 });
  const [dialog, setDialog] = useState<"upload" | "download" | "templates" | "alloc" | "prune" | null>(null);
  const [edit, setEdit] = useState<Volume | null>(null);
  const [restore, setRestore] = useState<Volume | null>(null);
  const del = $api.useMutation("delete", "/nodes/{node}/storage/{storage}/content/{volume}", useActionCallbacks({ invalidate: ["/nodes/{node}/storage"] }));
  const canUpload = ["iso", "vztmpl", "snippets", "import"].includes(content);
  const canDownload = ["iso", "vztmpl", "import"].includes(content);
  return (
    <Panel
      title={contentTabLabel(content)}
      actions={
        <>
          {content === "vztmpl" && (
            <Button size="xs" leftSection={<IconTemplate size={14} />} onClick={() => setDialog("templates")}>
              Download template
            </Button>
          )}
          {canUpload && (
            <Button size="xs" variant={content === "vztmpl" ? "default" : "filled"} leftSection={<IconUpload size={14} />} onClick={() => setDialog("upload")}>
              Upload
            </Button>
          )}
          {canDownload && (
            <Button size="xs" variant="default" leftSection={<IconDownload size={14} />} onClick={() => setDialog("download")} title="Download from a URL">
              From URL…
            </Button>
          )}
          {content === "images" && (
            <Button size="xs" variant="default" leftSection={<IconPlus size={14} />} onClick={() => setDialog("alloc")}>
              Allocate disk
            </Button>
          )}
          {content === "backup" && (
            <Button size="xs" variant="default" onClick={() => setDialog("prune")}>
              Prune backups
            </Button>
          )}
        </>
      }
    >
      <QueryState q={list}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Name</Table.Th>
                <Table.Th>Format</Table.Th>
                <Table.Th>Size</Table.Th>
                {(content === "images" || content === "rootdir" || content === "backup") && <Table.Th>Guest</Table.Th>}
                <Table.Th>Date</Table.Th>
                <Table.Th>Notes</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(list.data ?? []).length === 0 && <EmptyRow cols={7} text={content === "vztmpl" ? "No container templates yet. Use “Download template” to get one from the catalogue." : "Empty."} />}
              {(list.data ?? []).map((v) => (
                <Table.Tr key={v.volid}>
                  <Table.Td>
                    <Text size="sm" title={v.volid}>
                      {shortName(v.volid ?? "")}
                    </Text>
                    {v.protected && (
                      <Badge size="xs" color="orange" variant="light">
                        protected
                      </Badge>
                    )}
                  </Table.Td>
                  <Table.Td>{v.format}</Table.Td>
                  <Table.Td>
                    {formatBytes(v.size)}
                    {v.used !== undefined && (
                      <Text size="xs" c="dimmed">
                        used {formatBytes(v.used)}
                      </Text>
                    )}
                  </Table.Td>
                  {(content === "images" || content === "rootdir" || content === "backup") && <Table.Td>{v.vmid}</Table.Td>}
                  <Table.Td>{formatDate(v.ctime)}</Table.Td>
                  <Table.Td>
                    <Text size="xs">{v.notes}</Text>
                  </Table.Td>
                  <Table.Td>
                    <Group gap={4} justify="flex-end" wrap="nowrap">
                      {content === "backup" && (
                        <Button size="xs" variant="default" onClick={() => setRestore(v)}>
                          Restore
                        </Button>
                      )}
                      <Button size="xs" variant="default" onClick={() => setEdit(v)}>
                        Edit
                      </Button>
                      <ConfirmButton
                        title="Delete volume"
                        message={
                          <>
                            Permanently delete <b>{v.volid}</b>?
                          </>
                        }
                        disabled={v.protected}
                        typeToConfirm={content === "images" || content === "rootdir" ? shortName(v.volid ?? "") : undefined}
                        onConfirm={() => del.mutate({ params: { path: { node, storage, volume: v.volid ?? "" } } })}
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
      {dialog === "upload" && <UploadDialog node={node} storage={storage} content={content as "iso"} onClose={() => setDialog(null)} />}
      {dialog === "download" && <DownloadDialog node={node} storage={storage} content={content as "iso"} onClose={() => setDialog(null)} />}
      {dialog === "templates" && <TemplateCatalogDialog node={node} storage={storage} onClose={() => setDialog(null)} />}
      {dialog === "alloc" && <AllocDialog node={node} storage={storage} onClose={() => setDialog(null)} />}
      {dialog === "prune" && <PruneDialog node={node} storage={storage} onClose={() => setDialog(null)} />}
      {edit && <VolumeDialog node={node} storage={storage} volume={edit} onClose={() => setEdit(null)} />}
      {restore && <RestoreDialog node={node} archive={restore.volid ?? ""} defaultVmid={restore.vmid} onClose={() => setRestore(null)} />}
    </Panel>
  );
}

function UploadDialog({ node, storage, content, onClose }: { node: string; storage: string; content: "iso" | "vztmpl" | "snippets" | "import"; onClose: () => void }) {
  const [file, setFile] = useState<File | null>(null);
  const [checksum, setChecksum] = useState("");
  const [algo, setAlgo] = useState<"sha256" | "sha512">("sha256");
  const [progress, setProgress] = useState<number | null>(null);
  const [error, setError] = useState<string | null>(null);
  const tasks = useTasks();
  const qc = useQueryClient();
  const accept = content === "iso" ? ".iso,.img" : content === "vztmpl" ? ".tar.gz,.tar.xz,.tar.zst" : undefined;
  const start = async () => {
    if (!file) return;
    setError(null);
    setProgress(0);
    try {
      const ref = await uploadFile({ node, storage, content, file, checksum: checksum || undefined, checksumAlgorithm: algo }, setProgress);
      if (ref.upid) tasks.started(ref.upid);
      void invalidatePaths(qc, ["/nodes/{node}/storage"]);
      onClose();
    } catch (e) {
      setError(errorMessage(e));
      setProgress(null);
    }
  };
  return (
    <Modal opened onClose={onClose} title={`Upload to ${storage}`}>
      <Stack>
        <FileInput label="File" placeholder="Select file" value={file} onChange={setFile} accept={accept} clearable />
        <Group grow>
          <Select label="Hash algorithm" data={["sha256", "sha512"]} value={algo} onChange={(x) => setAlgo((x ?? "sha256") as "sha256")} />
          <TextInput label="Checksum (optional)" value={checksum} onChange={(e) => setChecksum(e.currentTarget.value.trim())} />
        </Group>
        {progress !== null && <Progress value={progress * 100} animated aria-label="Upload progress" />}
        {error && <Alert color="red">{error}</Alert>}
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>
            Cancel
          </Button>
          <Button onClick={start} disabled={!file} loading={progress !== null}>
            Upload
          </Button>
        </Group>
      </Stack>
    </Modal>
  );
}

function DownloadDialog({ node, storage, content, onClose }: { node: string; storage: string; content: "iso" | "vztmpl" | "import"; onClose: () => void }) {
  const [url, setUrl] = useState("");
  const [filename, setFilename] = useState("");
  const [checksum, setChecksum] = useState("");
  const [algo, setAlgo] = useState<"sha256" | "sha512">("sha256");
  const dl = $api.useMutation("post", "/nodes/{node}/storage/{storage}/download-url", useActionCallbacks({ invalidate: ["/nodes/{node}/storage"], onDone: onClose }));
  return (
    <Modal opened onClose={onClose} title={`Download to ${storage}`}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          dl.mutate({
            params: { path: { node, storage } },
            body: { url, filename, content, checksum: checksum || undefined, checksum_algorithm: checksum ? algo : undefined },
          });
        }}
      >
        <Stack>
          <TextInput
            label="URL"
            required
            type="url"
            value={url}
            onChange={(e) => {
              const u = e.currentTarget.value;
              setUrl(u);
              if (!filename || url.endsWith(filename)) setFilename(u.split("/").pop()?.split("?")[0] ?? "");
            }}
          />
          <TextInput label="File name" required value={filename} onChange={(e) => setFilename(e.currentTarget.value)} />
          <Group grow>
            <Select label="Hash algorithm" data={["sha256", "sha512"]} value={algo} onChange={(x) => setAlgo((x ?? "sha256") as "sha256")} />
            <TextInput label="Checksum (optional)" value={checksum} onChange={(e) => setChecksum(e.currentTarget.value.trim())} />
          </Group>
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={dl.isPending}>
              Download
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}

export interface TemplateCatalogProps {
  node: string;
  /** Target storage; without it the catalogue offers a storage picker (vztmpl storages of the node). */
  storage?: string;
  /** Open the task viewer when a download starts (default true). */
  openTask?: boolean;
  /** A download task was started for `volid` (`<storage>:vztmpl/<template>`). */
  onStarted?: (d: { upid: string; volid: string }) => void;
  /** The download task ended (after the end-of-task refresh). */
  onDownloaded?: (d: { volid: string; ok: boolean; error?: string }) => void;
}

/** Template catalogue (aplinfo) with a download action per entry; marks templates the node already has. */
export function TemplateCatalog({ node, storage: fixed, openTask = true, onStarted, onDownloaded }: TemplateCatalogProps) {
  const list = $api.useQuery("get", "/nodes/{node}/aplinfo", { params: { path: { node } } }, { enabled: !!node, staleTime: 300_000 });
  const have = useVolumes("vztmpl", node);
  const [picked, setPicked] = useState<string | null>(null);
  const storage = fixed ?? picked ?? have.storages[0]?.value ?? "";
  const [filter, setFilter] = useState("");
  const [busy, setBusy] = useState<string | null>(null);
  const tasks = useTasks();
  const dl = $api.useMutation("post", "/nodes/{node}/aplinfo", { onError: (e) => notifyError(e, "Download failed") });
  // Templates present on any vztmpl storage of the node, by file name -> storages.
  const present = new Map<string, string[]>();
  for (const o of have.options) {
    const [st, rest = ""] = o.value.split(":", 2);
    const name = rest.replace(/^vztmpl\//, "");
    present.set(name, [...(present.get(name) ?? []), st]);
  }
  const start = (template: string) => {
    const volid = `${storage}:vztmpl/${template}`;
    setBusy(template);
    dl.mutate(
      { params: { path: { node } }, body: { storage, template } },
      {
        onSuccess: (d) => {
          const upid = (d as { upid?: string } | undefined)?.upid;
          if (!upid) return;
          tasks.started(upid, {
            open: openTask,
            onEnd: (e) => {
              setBusy((b) => (b === template ? null : b));
              onDownloaded?.({ volid, ok: e.status === "ok", error: e.status === "ok" ? undefined : (e.exitstatus ?? e.status) });
            },
          });
          onStarted?.({ upid, volid });
        },
        onError: () => setBusy(null),
      },
    );
  };
  const loadError: unknown = list.error;
  const f = filter.trim().toLowerCase();
  const rows = (list.data ?? []).filter((t) => !f || t.template?.toLowerCase().includes(f) || t.os?.toLowerCase().includes(f));
  return (
    <Stack gap="xs">
      <Group grow align="flex-end">
        {fixed === undefined && (
          <Select
            label="Target storage"
            data={have.storages}
            value={storage || null}
            onChange={setPicked}
            nothingFoundMessage="No storage on this node holds container templates"
            placeholder={have.storages.length ? undefined : "No container template storage"}
          />
        )}
        <TextInput label="Search" placeholder="debian, alpine, ubuntu…" value={filter} onChange={(e) => setFilter(e.currentTarget.value)} />
      </Group>
      {list.isPending ? (
        <Group gap="xs" p="md" data-testid="catalog-loading">
          <Loader size="sm" />
          <Text size="sm" c="dimmed">
            Loading template catalogue…
          </Text>
        </Group>
      ) : loadError ? (
        <Alert color="red" title="Failed to load the template catalogue">
          {errorMessage(loadError)}
        </Alert>
      ) : (
        <ScrollArea.Autosize mah={420}>
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>OS</Table.Th>
                <Table.Th>Version</Table.Th>
                <Table.Th>Arch</Table.Th>
                <Table.Th>Template</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {rows.length === 0 && <EmptyRow cols={5} text={f ? "No template matches." : "The catalogue is empty."} />}
              {rows.map((t) => {
                const on = present.get(t.template ?? "") ?? [];
                const here = on.includes(storage);
                return (
                  <Table.Tr key={t.template}>
                    <Table.Td>{t.os}</Table.Td>
                    <Table.Td>{t.version}</Table.Td>
                    <Table.Td>{t.arch}</Table.Td>
                    <Table.Td>
                      <Text size="xs" ff="monospace">
                        {t.template}
                      </Text>
                      {on.length > 0 && (
                        <Badge size="xs" color="teal" variant="light">
                          downloaded ({on.join(", ")})
                        </Badge>
                      )}
                    </Table.Td>
                    <Table.Td>
                      <Button
                        size="xs"
                        variant={here ? "default" : "filled"}
                        disabled={!storage || here || (busy !== null && busy !== t.template)}
                        loading={busy === t.template}
                        onClick={() => start(t.template ?? "")}
                        aria-label={`Download ${t.template}`}
                      >
                        {here ? "Downloaded" : "Download"}
                      </Button>
                    </Table.Td>
                  </Table.Tr>
                );
              })}
            </Table.Tbody>
          </Table>
        </ScrollArea.Autosize>
      )}
    </Stack>
  );
}

/** The template catalogue as a dialog (storage view, primary action of the template tab). */
export function TemplateCatalogDialog({ node, storage, onClose }: { node: string; storage?: string; onClose: () => void }) {
  return (
    <Modal opened onClose={onClose} title={storage ? `Download a container template to ${storage}` : "Download a container template"} size="xl">
      <TemplateCatalog node={node} storage={storage} onStarted={onClose} />
    </Modal>
  );
}

function AllocDialog({ node, storage, onClose }: { node: string; storage: string; onClose: () => void }) {
  const [vmid, setVmid] = useState<number | string>("");
  const [size, setSize] = useState<number | string>(32);
  const [format, setFormat] = useState("qcow2");
  const [filename, setFilename] = useState("");
  const alloc = $api.useMutation("post", "/nodes/{node}/storage/{storage}/content", useActionCallbacks({ invalidate: ["/nodes/{node}/storage"], success: "Disk allocated", onDone: onClose }));
  return (
    <Modal opened onClose={onClose} title={`Allocate disk on ${storage}`}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          alloc.mutate({ params: { path: { node, storage } }, body: { vmid: Number(vmid), size: `${size}G`, format, filename: filename || undefined } });
        }}
      >
        <Stack>
          <NumberInput label="Owner VMID" required min={100} value={vmid} onChange={setVmid} />
          <NumberInput label="Size (GiB)" required min={1} value={size} onChange={setSize} />
          <Select label="Format" data={["qcow2", "raw", "vmdk"]} value={format} onChange={(x) => setFormat(x ?? "qcow2")} />
          <TextInput label="File name (optional)" value={filename} onChange={(e) => setFilename(e.currentTarget.value)} />
          <Group justify="flex-end">
            <Button type="submit" loading={alloc.isPending}>
              Allocate
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}

function VolumeDialog({ node, storage, volume, onClose }: { node: string; storage: string; volume: Volume; onClose: () => void }) {
  const fresh = $api.useQuery("get", "/nodes/{node}/storage/{storage}/content/{volume}", { params: { path: { node, storage, volume: volume.volid ?? "" } } });
  const v = fresh.data ?? volume;
  const [notes, setNotes] = useState(volume.notes ?? "");
  const [prot, setProt] = useState(!!volume.protected);
  const save = $api.useMutation("put", "/nodes/{node}/storage/{storage}/content/{volume}", useActionCallbacks({ invalidate: ["/nodes/{node}/storage"], success: "Saved", onDone: onClose }));
  return (
    <Modal opened onClose={onClose} title={shortName(volume.volid ?? "")}>
      <Stack>
        <InfoTable
          rows={[
            ["Volume ID", <Text size="xs" ff="monospace">{v.volid}</Text>],
            ["Format", v.format],
            ["Size", formatBytes(v.size)],
            ["Parent", v.parent],
            ["Created", formatDate(v.ctime)],
          ]}
        />
        <Textarea label="Notes" value={notes} onChange={(e) => setNotes(e.currentTarget.value)} autosize minRows={2} />
        <Switch label="Protected (cannot be deleted or pruned)" checked={prot} onChange={(e) => setProt(e.currentTarget.checked)} />
        <Group justify="flex-end">
          <Button loading={save.isPending} onClick={() => save.mutate({ params: { path: { node, storage, volume: volume.volid ?? "" } }, body: { notes, protected: prot } })}>
            Save
          </Button>
        </Group>
      </Stack>
    </Modal>
  );
}

function PruneDialog({ node, storage, onClose }: { node: string; storage: string; onClose: () => void }) {
  const [keep, setKeep] = useState({ keep_last: 3, keep_daily: 7, keep_weekly: 4, keep_monthly: 0 });
  const [vmid, setVmid] = useState<number | string>("");
  const [plan, setPlan] = useState<{ volid?: string; mark?: string }[] | null>(null);
  const cb = useActionCallbacks({ invalidate: ["/nodes/{node}/storage"] });
  const prune = $api.useMutation("post", "/nodes/{node}/storage/{storage}/prunebackups", { onError: cb.onError });
  const body = (dry: boolean) => ({ ...keep, dry_run: dry, vmid: vmid ? Number(vmid) : undefined });
  return (
    <Modal opened onClose={onClose} title={`Prune backups on ${storage}`} size="lg">
      <Stack>
        <SimpleGrid cols={4}>
          {(Object.keys(keep) as (keyof typeof keep)[]).map((k) => (
            <NumberInput key={k} label={k.replace("keep_", "Keep ")} min={0} value={keep[k]} onChange={(x) => setKeep({ ...keep, [k]: Number(x) })} />
          ))}
        </SimpleGrid>
        <NumberInput label="Only guest (optional)" value={vmid} onChange={setVmid} />
        <Group>
          <Button variant="default" onClick={() => prune.mutate({ params: { path: { node, storage } }, body: body(true) }, { onSuccess: (d) => setPlan((d as typeof plan) ?? []) })}>
            Dry run
          </Button>
          <Button
            color="red"
            disabled={!plan}
            onClick={() =>
              prune.mutate(
                { params: { path: { node, storage } }, body: body(false) },
                {
                  onSuccess: (d) => {
                    cb.onSuccess(d);
                    onClose();
                  },
                },
              )
            }
          >
            Prune
          </Button>
        </Group>
        {plan && (
          <Table fz="sm">
            <Table.Tbody>
              {plan.length === 0 && <EmptyRow cols={2} text="No backups." />}
              {plan.map((p) => (
                <Table.Tr key={p.volid}>
                  <Table.Td>{shortName(p.volid ?? "")}</Table.Td>
                  <Table.Td>
                    <Badge color={p.mark === "remove" ? "red" : p.mark === "protected" ? "orange" : "teal"} variant="light">
                      {p.mark}
                    </Badge>
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
      </Stack>
    </Modal>
  );
}
