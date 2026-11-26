// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { lazy, useState } from "react";
import { Alert, Badge, Button, Group, Modal, NumberInput, SegmentedControl, Select, SimpleGrid, Stack, Switch, Table, TagsInput, Text, Textarea, TextInput } from "@mantine/core";
import { IconBox, IconCamera, IconCloudUpload, IconCpu, IconFlame, IconList, IconNetwork, IconSettings, IconTerminal2, IconWorldWww } from "@tabler/icons-react";
import { useParams } from "react-router";
import { $api } from "../../api/client";
import type { CTConfig, CTNICConfig, CTStatus, MountPoint } from "../../api/types";
import { ConfirmButton, EmptyRow, InfoTable, Panel, UsageBar } from "../../components/common";
import { GuestRRD } from "../../components/charts/RRD";
import { ObjectView } from "../../components/ObjectView";
import { StatusBadge } from "../../components/StatusIcon";
import { formatBytes, formatMiB, formatPercent, formatUptime, randomMAC } from "../../lib/format";
import { errorMessage, useActionCallbacks } from "../../lib/query";
import { useNetworkOptions, useStorageOptions } from "../../lib/options";
import { BackupTab } from "../vm/BackupTab";
import { GuestActions } from "../vm/GuestActions";
import { Snapshots } from "../vm/Snapshots";
import { GuestTasks } from "../vm/VMView";

const XtermConsole = lazy(() => import("../../components/console/XtermConsole"));
const FirewallPanel = lazy(() => import("../firewall/FirewallPanel"));
const ic = { size: 16 };

export default function CTView() {
  const { node = "", vmid: vmidStr = "" } = useParams();
  const vmid = Number(vmidStr);
  const p = { params: { path: { node, vmid } } };
  const cfg = $api.useQuery("get", "/nodes/{node}/lxc/{vmid}/config", p);
  const status = $api.useQuery("get", "/nodes/{node}/lxc/{vmid}/status/current", p, { refetchInterval: 5000 });
  const c = cfg.data;
  const s = status.data;
  const running = s?.status === "running";
  if (cfg.isError) return <Alert color="red" title={`CT ${vmid}`}>{errorMessage(cfg.error as unknown)}</Alert>;
  return (
    <ObjectView
      base={`/node/${encodeURIComponent(node)}/lxc/${vmid}`}
      icon={<IconBox />}
      title={`Container ${vmid}${c?.hostname ? ` (${c.hostname})` : ""} on node ${node}`}
      badges={
        <>
          <StatusBadge status={s?.status} />
          {c?.template && <Badge variant="outline">template</Badge>}
          {c?.unprivileged !== false ? <Badge variant="light">unprivileged</Badge> : <Badge color="orange" variant="light">privileged</Badge>}
          {s?.lock && <Badge color="orange">lock: {s.lock}</Badge>}
        </>
      }
      actions={<GuestActions type="lxc" node={node} vmid={vmid} name={c?.hostname ?? String(vmid)} status={s?.status} lock={s?.lock ?? c?.lock} template={c?.template} />}
      tabs={[
        { value: "summary", label: "Summary", icon: <IconList {...ic} />, render: () => <CTSummary node={node} vmid={vmid} cfg={c} status={s} /> },
        { value: "console", label: "Console", icon: <IconTerminal2 {...ic} />, render: () => <CTConsole node={node} vmid={vmid} running={running} /> },
        { value: "resources", label: "Resources", icon: <IconCpu {...ic} />, render: () => (c ? <CTResources node={node} vmid={vmid} cfg={c} /> : null) },
        { value: "network", label: "Network", icon: <IconNetwork {...ic} />, render: () => (c ? <CTNetwork node={node} vmid={vmid} cfg={c} /> : null) },
        { value: "dns", label: "DNS", icon: <IconWorldWww {...ic} />, render: () => (c ? <CTDNS node={node} vmid={vmid} cfg={c} /> : null) },
        { value: "options", label: "Options", icon: <IconSettings {...ic} />, render: () => (c ? <CTOptions node={node} vmid={vmid} cfg={c} /> : null) },
        { value: "snapshots", label: "Snapshots", icon: <IconCamera {...ic} />, render: () => <Snapshots node={node} vmid={vmid} type="lxc" running={running} /> },
        { value: "backup", label: "Backup", icon: <IconCloudUpload {...ic} />, render: () => <BackupTab node={node} vmid={vmid} /> },
        { value: "firewall", label: "Firewall", icon: <IconFlame {...ic} />, render: () => <FirewallPanel scope={{ kind: "guest", node, guesttype: "lxc", vmid }} /> },
        { value: "tasks", label: "Task history", icon: <IconList {...ic} />, render: () => <GuestTasks node={node} vmid={vmid} /> },
      ]}
    />
  );
}

function CTConsole({ node, vmid, running }: { node: string; vmid: number; running: boolean }) {
  const [mode, setMode] = useState<"console" | "shell">("console");
  if (!running) return <Alert color="gray">The container is not running.</Alert>;
  return (
    <Stack gap={4} h="100%">
      <SegmentedControl
        size="xs"
        w={260}
        value={mode}
        onChange={(x) => setMode(x as "console")}
        data={[
          { value: "console", label: "Console (lxc-console)" },
          { value: "shell", label: "Shell (attach)" },
        ]}
      />
      <XtermConsole key={mode} target={{ kind: "lxc", node, vmid, mode }} />
    </Stack>
  );
}

function CTSummary({ node, vmid, cfg, status }: { node: string; vmid: number; cfg?: CTConfig; status?: CTStatus }) {
  const s = status;
  return (
    <Stack gap="xs">
      <SimpleGrid cols={{ base: 1, lg: 2 }} spacing="xs">
        <Panel title="Status">
          <Stack gap="xs">
            <InfoTable
              rows={[
                ["Status", <StatusBadge status={s?.status} />],
                ["Uptime", formatUptime(s?.uptime)],
                ["CPU", `${formatPercent(s?.cpu)} of ${s?.cpus ?? cfg?.cores ?? "-"} CPU(s)`],
                ["IP addresses", (s?.ips ?? []).join(", ") || "-"],
                ["OS type", `${cfg?.ostype ?? "-"} (${cfg?.arch ?? "amd64"})`],
              ]}
            />
            <UsageBar label="Memory" used={s?.mem} total={s?.maxmem} text={`${formatBytes(s?.mem)} of ${formatBytes(s?.maxmem)}`} />
            <UsageBar label="Swap" used={s?.swap} total={s?.maxswap} text={`${formatBytes(s?.swap)} of ${formatBytes(s?.maxswap)}`} />
            <UsageBar label="Root disk" used={s?.disk} total={s?.maxdisk} text={`${formatBytes(s?.disk)} of ${formatBytes(s?.maxdisk)}`} />
          </Stack>
        </Panel>
        <Panel title="Notes">
          <Text size="sm" style={{ whiteSpace: "pre-wrap" }}>
            {cfg?.description || <Text span c="dimmed">No notes. Edit them under Options.</Text>}
          </Text>
        </Panel>
      </SimpleGrid>
      <GuestRRD node={node} vmid={vmid} type="lxc" />
    </Stack>
  );
}

function useCTUpdate(_node: string, _vmid: number, onDone?: () => void) {
  return $api.useMutation(
    "put",
    "/nodes/{node}/lxc/{vmid}/config",
    useActionCallbacks({ invalidate: ["/nodes/{node}/lxc/{vmid}"], success: "Saved", onDone: () => onDone?.() }),
  );
}

function CTResources({ node, vmid, cfg }: { node: string; vmid: number; cfg: CTConfig }) {
  const [v, setV] = useState({ memory: cfg.memory ?? 512, swap: cfg.swap ?? 512, cores: cfg.cores ?? 1, cpulimit: cfg.cpulimit ?? 0, cpuunits: cfg.cpuunits ?? 100 });
  const put = useCTUpdate(node, vmid);
  const [mpDialog, setMpDialog] = useState<{ key?: string } | null>(null);
  const [resize, setResize] = useState<string | null>(null);
  const [move, setMove] = useState<string | null>(null);
  const mps: [string, MountPoint][] = [...(cfg.rootfs ? [["rootfs", cfg.rootfs] as [string, MountPoint]] : []), ...Object.entries(cfg.mountpoints ?? {})];
  const pending = $api.useQuery("get", "/nodes/{node}/lxc/{vmid}/pending", { params: { path: { node, vmid } } });
  const pend = pending.data ?? [];
  return (
    <Stack gap="xs">
      {pend.length > 0 && (
        <Alert color="orange" title="Pending changes (applied on next container restart)">
          <Stack gap={4}>
            {pend.map((p) => (
              <Text key={p.key} size="sm" ff="monospace" className="pending-value">
                {p.key}: {p.delete ? "(delete)" : JSON.stringify(p.pending)} (current: {JSON.stringify(p.value) ?? "-"})
              </Text>
            ))}
            <Group>
              <Button size="xs" variant="default" onClick={() => put.mutate({ params: { path: { node, vmid } }, body: { revert: pend.map((p) => p.key ?? "") } })}>
                Revert all
              </Button>
            </Group>
          </Stack>
        </Alert>
      )}
      <Panel title="CPU and memory">
        <form
          onSubmit={(e) => {
            e.preventDefault();
            put.mutate({ params: { path: { node, vmid } }, body: { ...v, cpulimit: v.cpulimit || undefined, digest: cfg.digest } });
          }}
        >
          <SimpleGrid cols={{ base: 2, md: 5 }}>
            <NumberInput label="Memory (MiB)" min={16} step={256} value={v.memory} onChange={(x) => setV({ ...v, memory: Number(x) })} />
            <NumberInput label="Swap (MiB)" min={0} step={256} value={v.swap} onChange={(x) => setV({ ...v, swap: Number(x) })} />
            <NumberInput label="Cores" min={1} value={v.cores} onChange={(x) => setV({ ...v, cores: Number(x) })} />
            <NumberInput label="CPU limit" min={0} decimalScale={2} value={v.cpulimit} onChange={(x) => setV({ ...v, cpulimit: Number(x) })} />
            <NumberInput label="CPU units" min={1} value={v.cpuunits} onChange={(x) => setV({ ...v, cpuunits: Number(x) })} />
          </SimpleGrid>
          <Group justify="flex-end" mt="xs">
            <Button type="submit" loading={put.isPending}>
              Save
            </Button>
          </Group>
        </form>
      </Panel>
      <Panel
        title="Root disk and mount points"
        actions={
          <Button size="xs" onClick={() => setMpDialog({})}>
            Add mount point
          </Button>
        }
      >
        <Table fz="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Key</Table.Th>
              <Table.Th>Volume</Table.Th>
              <Table.Th>Path</Table.Th>
              <Table.Th>Size</Table.Th>
              <Table.Th>Options</Table.Th>
              <Table.Th />
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {mps.map(([k, m]) => (
              <Table.Tr key={k}>
                <Table.Td>{k}</Table.Td>
                <Table.Td>
                  <Text size="xs" ff="monospace">
                    {m.volume}
                  </Text>
                </Table.Td>
                <Table.Td>{k === "rootfs" ? "/" : m.mp}</Table.Td>
                <Table.Td>{formatBytes(m.size)}</Table.Td>
                <Table.Td>
                  <Text size="xs">{[m.ro && "ro", m.backup === false && "no backup", m.acl && "acl", m.quota && "quota"].filter(Boolean).join(", ")}</Text>
                </Table.Td>
                <Table.Td>
                  <Group gap={4} justify="flex-end" wrap="nowrap">
                    <Button size="xs" variant="default" onClick={() => setResize(k)}>
                      Resize
                    </Button>
                    <Button size="xs" variant="default" onClick={() => setMove(k)}>
                      Move volume
                    </Button>
                    {k !== "rootfs" && (
                      <>
                        <Button size="xs" variant="default" onClick={() => setMpDialog({ key: k })}>
                          Edit
                        </Button>
                        <ConfirmButton title="Remove mount point" message={`Detach ${k}? The volume becomes unused.`} onConfirm={() => put.mutate({ params: { path: { node, vmid } }, body: { delete: [`mountpoints.${k}`] } })}>
                          Remove
                        </ConfirmButton>
                      </>
                    )}
                  </Group>
                </Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      </Panel>
      {mpDialog && <MountPointDialog node={node} vmid={vmid} cfg={cfg} mpKey={mpDialog.key} onClose={() => setMpDialog(null)} />}
      {resize && <CTResizeDialog node={node} vmid={vmid} disk={resize} onClose={() => setResize(null)} />}
      {move && <CTMoveDialog node={node} vmid={vmid} volume={move} onClose={() => setMove(null)} />}
    </Stack>
  );
}

function MountPointDialog({ node, vmid, cfg, mpKey, onClose }: { node: string; vmid: number; cfg: CTConfig; mpKey?: string; onClose: () => void }) {
  const existing = mpKey ? cfg.mountpoints?.[mpKey] : undefined;
  const key = mpKey ?? `mp${[...Array(256).keys()].find((i) => !cfg.mountpoints?.[`mp${i}`]) ?? 0}`;
  const storages = useStorageOptions("rootdir", node);
  const [storage, setStorage] = useState<string | null>(null);
  const [size, setSize] = useState<number | string>(8);
  const [m, setM] = useState<MountPoint>(existing ?? { volume: "", mp: "", backup: true });
  const put = useCTUpdate(node, vmid, onClose);
  return (
    <Modal opened onClose={onClose} title={existing ? `Edit ${key}` : `Add mount point ${key}`}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          const volume = existing ? m.volume : `${storage ?? storages[0]?.value}:${size}`;
          put.mutate({ params: { path: { node, vmid } }, body: { mountpoints: { [key]: { ...m, volume, size: undefined } }, digest: cfg.digest } });
        }}
      >
        <Stack>
          {!existing && (
            <Group grow>
              <Select label="Storage" data={storages} value={storage ?? storages[0]?.value ?? null} onChange={setStorage} />
              <NumberInput label="Size (GiB)" min={1} value={size} onChange={setSize} />
            </Group>
          )}
          <TextInput label="Path in container" required value={m.mp ?? ""} onChange={(e) => setM({ ...m, mp: e.currentTarget.value })} placeholder="/srv/data" />
          <Group>
            <Switch label="Read-only" checked={!!m.ro} onChange={(e) => setM({ ...m, ro: e.currentTarget.checked })} />
            <Switch label="Backup" checked={m.backup !== false} onChange={(e) => setM({ ...m, backup: e.currentTarget.checked })} />
            <Switch label="ACLs" checked={!!m.acl} onChange={(e) => setM({ ...m, acl: e.currentTarget.checked })} />
            <Switch label="Quota" checked={!!m.quota} onChange={(e) => setM({ ...m, quota: e.currentTarget.checked })} />
          </Group>
          <Group justify="flex-end">
            <Button type="submit" loading={put.isPending}>
              OK
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}

function CTResizeDialog({ node, vmid, disk, onClose }: { node: string; vmid: number; disk: string; onClose: () => void }) {
  const [inc, setInc] = useState<number | string>(4);
  const r = $api.useMutation("post", "/nodes/{node}/lxc/{vmid}/resize", useActionCallbacks({ invalidate: ["/nodes/{node}/lxc/{vmid}"], onDone: onClose }));
  return (
    <Modal opened onClose={onClose} title={`Resize ${disk}`}>
      <NumberInput label="Size increment (GiB)" min={1} value={inc} onChange={setInc} />
      <Group justify="flex-end" mt="md">
        <Button loading={r.isPending} onClick={() => r.mutate({ params: { path: { node, vmid } }, body: { disk, size: `+${inc}G` } })}>
          Resize
        </Button>
      </Group>
    </Modal>
  );
}

function CTMoveDialog({ node, vmid, volume, onClose }: { node: string; vmid: number; volume: string; onClose: () => void }) {
  const storages = useStorageOptions("rootdir", node);
  const [storage, setStorage] = useState<string | null>(null);
  const [del, setDel] = useState(true);
  const m = $api.useMutation("post", "/nodes/{node}/lxc/{vmid}/move_volume", useActionCallbacks({ invalidate: ["/nodes/{node}/lxc/{vmid}"], onDone: onClose }));
  return (
    <Modal opened onClose={onClose} title={`Move ${volume}`}>
      <Stack>
        <Select label="Target storage" data={storages} value={storage} onChange={setStorage} />
        <Switch label="Delete source" checked={del} onChange={(e) => setDel(e.currentTarget.checked)} />
        <Group justify="flex-end">
          <Button disabled={!storage} loading={m.isPending} onClick={() => storage && m.mutate({ params: { path: { node, vmid } }, body: { volume, storage, delete: del } })}>
            Move
          </Button>
        </Group>
      </Stack>
    </Modal>
  );
}

function CTNetwork({ node, vmid, cfg }: { node: string; vmid: number; cfg: CTConfig }) {
  const [edit, setEdit] = useState<{ key?: string } | null>(null);
  const put = useCTUpdate(node, vmid);
  const nets = Object.entries(cfg.nets ?? {}).sort(([a], [b]) => a.localeCompare(b));
  return (
    <Panel
      title="Network"
      actions={
        <Button size="xs" onClick={() => setEdit({})}>
          Add
        </Button>
      }
    >
      <Table fz="sm">
        <Table.Thead>
          <Table.Tr>
            <Table.Th>ID</Table.Th>
            <Table.Th>Name</Table.Th>
            <Table.Th>Network</Table.Th>
            <Table.Th>MAC</Table.Th>
            <Table.Th>IPv4</Table.Th>
            <Table.Th>IPv6</Table.Th>
            <Table.Th>Firewall</Table.Th>
            <Table.Th />
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {nets.length === 0 && <EmptyRow cols={8} />}
          {nets.map(([k, n]) => (
            <Table.Tr key={k}>
              <Table.Td>{k}</Table.Td>
              <Table.Td>{n.name}</Table.Td>
              <Table.Td>
                {n.network}
                {n.tag ? ` (vlan ${n.tag})` : ""}
              </Table.Td>
              <Table.Td>{n.hwaddr}</Table.Td>
              <Table.Td>
                {n.ip} {n.gw && <Text span size="xs" c="dimmed">gw {n.gw}</Text>}
              </Table.Td>
              <Table.Td>{n.ip6}</Table.Td>
              <Table.Td>{n.firewall ? "yes" : "no"}</Table.Td>
              <Table.Td>
                <Group gap={4} justify="flex-end" wrap="nowrap">
                  <Button size="xs" variant="default" onClick={() => setEdit({ key: k })}>
                    Edit
                  </Button>
                  <ConfirmButton title="Remove network device" message={`Remove ${k}?`} onConfirm={() => put.mutate({ params: { path: { node, vmid } }, body: { delete: [`nets.${k}`] } })}>
                    Remove
                  </ConfirmButton>
                </Group>
              </Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
      {edit && <CTNICDialog node={node} vmid={vmid} cfg={cfg} netKey={edit.key} onClose={() => setEdit(null)} />}
    </Panel>
  );
}

export function CTNICFields({ n, setN, node }: { n: CTNICConfig; setN: (n: CTNICConfig) => void; node: string }) {
  const networks = useNetworkOptions(node);
  return (
    <SimpleGrid cols={2}>
      <TextInput label="Name (in container)" required value={n.name} onChange={(e) => setN({ ...n, name: e.currentTarget.value })} />
      <Select label="Network" required data={networks} value={n.network || networks[0]?.value || null} onChange={(x) => setN({ ...n, network: x ?? "" })} />
      <TextInput label="IPv4/CIDR" placeholder="dhcp or 10.0.0.10/24" value={n.ip ?? ""} onChange={(e) => setN({ ...n, ip: e.currentTarget.value || undefined })} />
      <TextInput label="Gateway (IPv4)" value={n.gw ?? ""} onChange={(e) => setN({ ...n, gw: e.currentTarget.value || undefined })} />
      <TextInput label="IPv6/CIDR" placeholder="auto, dhcp or CIDR" value={n.ip6 ?? ""} onChange={(e) => setN({ ...n, ip6: e.currentTarget.value || undefined })} />
      <TextInput label="Gateway (IPv6)" value={n.gw6 ?? ""} onChange={(e) => setN({ ...n, gw6: e.currentTarget.value || undefined })} />
      <TextInput label="MAC address" placeholder="auto" value={n.hwaddr ?? ""} onChange={(e) => setN({ ...n, hwaddr: e.currentTarget.value || undefined })} />
      <NumberInput label="VLAN tag" min={1} max={4094} value={n.tag ?? ""} onChange={(x) => setN({ ...n, tag: x === "" ? undefined : Number(x) })} />
      <NumberInput label="MTU" value={n.mtu ?? ""} onChange={(x) => setN({ ...n, mtu: x === "" ? undefined : Number(x) })} />
      <NumberInput label="Rate (MB/s)" value={n.rate ?? ""} onChange={(x) => setN({ ...n, rate: x === "" ? undefined : Number(x) })} />
      <Switch label="Firewall" checked={!!n.firewall} onChange={(e) => setN({ ...n, firewall: e.currentTarget.checked })} />
    </SimpleGrid>
  );
}

function CTNICDialog({ node, vmid, cfg, netKey, onClose }: { node: string; vmid: number; cfg: CTConfig; netKey?: string; onClose: () => void }) {
  const key = netKey ?? `net${[...Array(32).keys()].find((i) => !cfg.nets?.[`net${i}`]) ?? 0}`;
  const [n, setN] = useState<CTNICConfig>((netKey && cfg.nets?.[netKey]) || { name: `eth${key.slice(3)}`, network: "", ip: "dhcp" });
  const networks = useNetworkOptions(node);
  const put = useCTUpdate(node, vmid, onClose);
  return (
    <Modal opened onClose={onClose} title={netKey ? `Edit ${key}` : `Add ${key}`} size="lg">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          put.mutate({ params: { path: { node, vmid } }, body: { nets: { [key]: { ...n, network: n.network || networks[0]?.value || "", hwaddr: n.hwaddr || randomMAC() } }, digest: cfg.digest } });
        }}
      >
        <CTNICFields n={n} setN={setN} node={node} />
        <Group justify="flex-end" mt="md">
          <Button type="submit" loading={put.isPending}>
            OK
          </Button>
        </Group>
      </form>
    </Modal>
  );
}

function CTDNS({ node, vmid, cfg }: { node: string; vmid: number; cfg: CTConfig }) {
  const [ns, setNs] = useState(cfg.nameserver ?? "");
  const [sd, setSd] = useState(cfg.searchdomain ?? "");
  const put = useCTUpdate(node, vmid);
  return (
    <Panel title="DNS">
      <Stack maw={480}>
        <TextInput label="DNS domain" placeholder="use host settings" value={sd} onChange={(e) => setSd(e.currentTarget.value)} />
        <TextInput label="DNS servers" placeholder="use host settings" value={ns} onChange={(e) => setNs(e.currentTarget.value)} />
        <Group>
          <Button loading={put.isPending} onClick={() => put.mutate({ params: { path: { node, vmid } }, body: { nameserver: ns, searchdomain: sd, digest: cfg.digest } })}>
            Save
          </Button>
        </Group>
      </Stack>
    </Panel>
  );
}

function CTOptions({ node, vmid, cfg }: { node: string; vmid: number; cfg: CTConfig }) {
  const [v, setV] = useState({
    hostname: cfg.hostname ?? "",
    description: cfg.description ?? "",
    tags: cfg.tags ?? [],
    ostype: cfg.ostype ?? "",
    onboot: !!cfg.onboot,
    startup: cfg.startup ?? {},
    protection: !!cfg.protection,
    features: cfg.features ?? {},
  });
  const put = useCTUpdate(node, vmid);
  return (
    <Panel title="Options">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          put.mutate({ params: { path: { node, vmid } }, body: { ...v, digest: cfg.digest } });
        }}
      >
        <Stack>
          <SimpleGrid cols={{ base: 1, md: 2 }}>
            <TextInput label="Hostname" value={v.hostname} onChange={(e) => setV({ ...v, hostname: e.currentTarget.value })} />
            <Select label="OS type" data={["debian", "ubuntu", "archlinux", "alpine", "fedora", "centos", "unmanaged"]} value={v.ostype || null} onChange={(x) => setV({ ...v, ostype: x ?? "" })} />
            <TagsInput label="Tags" value={v.tags} onChange={(x) => setV({ ...v, tags: x })} />
            <TextInput label="Architecture" readOnly value={cfg.arch ?? "amd64"} />
          </SimpleGrid>
          <SimpleGrid cols={3}>
            <NumberInput label="Start order" value={v.startup.order ?? ""} onChange={(x) => setV({ ...v, startup: { ...v.startup, order: x === "" ? undefined : Number(x) } })} />
            <NumberInput label="Startup delay (s)" value={v.startup.up ?? ""} onChange={(x) => setV({ ...v, startup: { ...v.startup, up: x === "" ? undefined : Number(x) } })} />
            <NumberInput label="Shutdown timeout (s)" value={v.startup.down ?? ""} onChange={(x) => setV({ ...v, startup: { ...v.startup, down: x === "" ? undefined : Number(x) } })} />
          </SimpleGrid>
          <Text size="sm" fw={600}>
            Features
          </Text>
          <Group>
            {(["nesting", "keyctl", "fuse", "mknod"] as const).map((f) => (
              <Switch key={f} label={f} checked={!!v.features[f]} onChange={(e) => setV({ ...v, features: { ...v.features, [f]: e.currentTarget.checked } })} />
            ))}
            <TextInput size="xs" label="mount" placeholder="nfs;cifs" value={v.features.mount ?? ""} onChange={(e) => setV({ ...v, features: { ...v.features, mount: e.currentTarget.value || undefined } })} />
          </Group>
          <Group>
            <Switch label="Start at boot" checked={v.onboot} onChange={(e) => setV({ ...v, onboot: e.currentTarget.checked })} />
            <Switch label="Protection" checked={v.protection} onChange={(e) => setV({ ...v, protection: e.currentTarget.checked })} />
          </Group>
          <Text size="xs" c="dimmed">
            Unprivileged: {cfg.unprivileged === false ? "no" : "yes"} (fixed at creation). Memory: {formatMiB(cfg.memory)}.
          </Text>
          <Textarea label="Notes" autosize minRows={3} value={v.description} onChange={(e) => setV({ ...v, description: e.currentTarget.value })} />
          <Group justify="flex-end">
            <Button type="submit" loading={put.isPending}>
              Save
            </Button>
          </Group>
        </Stack>
      </form>
    </Panel>
  );
}
