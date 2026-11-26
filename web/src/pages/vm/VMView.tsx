// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { lazy, useState } from "react";
import { Alert, Badge, Button, Group, List, SimpleGrid, Stack, Text, Tooltip } from "@mantine/core";
import {
  IconCamera,
  IconCloudUpload,
  IconCpu,
  IconDeviceDesktop,
  IconFlame,
  IconList,
  IconSettings,
  IconTerminal2,
  IconCloudComputing,
  IconAlertTriangle,
} from "@tabler/icons-react";
import { useParams } from "react-router";
import { $api } from "../../api/client";
import type { VMConfig, VMStatus } from "../../api/types";
import { InfoTable, Panel, QueryState, UsageBar } from "../../components/common";
import { GuestRRD } from "../../components/charts/RRD";
import { ObjectView } from "../../components/ObjectView";
import { StatusBadge } from "../../components/StatusIcon";
import { TaskTable } from "../../components/tasks/TaskTable";
import { formatBytes, formatDate, formatPercent, formatUptime } from "../../lib/format";
import { errorMessage } from "../../lib/query";
import { BackupTab } from "./BackupTab";
import { GuestActions } from "./GuestActions";
import { Hardware } from "./Hardware";
import { CloudInit, VMOptions } from "./Options";
import { Snapshots } from "./Snapshots";

const VNCConsole = lazy(() => import("../../components/console/VNCConsole"));
const XtermConsole = lazy(() => import("../../components/console/XtermConsole"));
const FirewallPanel = lazy(() => import("../firewall/FirewallPanel"));
const ic = { size: 16 };

export default function VMView() {
  const { node = "", vmid: vmidStr = "" } = useParams();
  const vmid = Number(vmidStr);
  const p = { params: { path: { node, vmid } } };
  const cfg = $api.useQuery("get", "/nodes/{node}/qemu/{vmid}/config", p);
  const status = $api.useQuery("get", "/nodes/{node}/qemu/{vmid}/status/current", p, { refetchInterval: 5000 });
  const c = cfg.data;
  const s = status.data;
  const adopted = !!c?.libvirt?.adopted;
  const base = `/node/${encodeURIComponent(node)}/qemu/${vmid}`;
  if (cfg.isError) return <Alert color="red" title={`VM ${vmid}`}>{errorMessage(cfg.error as unknown)}</Alert>;
  return (
    <ObjectView
      base={base}
      icon={<IconDeviceDesktop />}
      title={`Virtual machine ${vmid}${c?.name ? ` (${c.name})` : ""} on node ${node}`}
      badges={
        <>
          <StatusBadge status={s?.status} />
          {c?.template && <Badge variant="outline">template</Badge>}
          {adopted && (
            <Tooltip label={`Adopted from libvirt domain ${c?.libvirt?.domain} on ${formatDate(c?.libvirt?.adopted_at)}`}>
              <Badge color="grape" variant="light">
                adopted
              </Badge>
            </Tooltip>
          )}
          {s?.lock && <Badge color="orange">lock: {s.lock}</Badge>}
          {s?.needs_restart && (
            <Tooltip label="QEMU was upgraded or pending changes exist; restart the VM to apply">
              <Badge color="yellow" leftSection={<IconAlertTriangle size={12} />}>
                needs restart
              </Badge>
            </Tooltip>
          )}
          {(c?.tags ?? []).map((t) => (
            <Badge key={t} size="xs" variant="dot">
              {t}
            </Badge>
          ))}
        </>
      }
      actions={
        <GuestActions type="qemu" node={node} vmid={vmid} name={c?.name ?? String(vmid)} status={s?.status} lock={s?.lock ?? c?.lock} template={c?.template} adopted={adopted} />
      }
      tabs={[
        { value: "summary", label: "Summary", icon: <IconList {...ic} />, render: () => <VMSummary node={node} vmid={vmid} cfg={c} status={s} /> },
        { value: "console", label: "Console", icon: <IconTerminal2 {...ic} />, render: () => <VMConsoleTab node={node} vmid={vmid} cfg={c} running={s?.status === "running"} /> },
        { value: "hardware", label: "Hardware", icon: <IconCpu {...ic} />, render: () => (c ? <Hardware node={node} vmid={vmid} cfg={c} running={s?.status === "running"} /> : null) },
        { value: "cloudinit", label: "Cloud-Init", icon: <IconCloudComputing {...ic} />, render: () => (c ? <CloudInit node={node} vmid={vmid} cfg={c} /> : null) },
        { value: "options", label: "Options", icon: <IconSettings {...ic} />, render: () => (c ? <VMOptions node={node} vmid={vmid} cfg={c} /> : null) },
        { value: "snapshots", label: "Snapshots", icon: <IconCamera {...ic} />, render: () => <Snapshots node={node} vmid={vmid} type="qemu" running={s?.status === "running"} /> },
        { value: "backup", label: "Backup", icon: <IconCloudUpload {...ic} />, render: () => <BackupTab node={node} vmid={vmid} /> },
        { value: "firewall", label: "Firewall", icon: <IconFlame {...ic} />, render: () => <FirewallPanel scope={{ kind: "guest", node, guesttype: "qemu", vmid }} /> },
        { value: "tasks", label: "Task history", icon: <IconList {...ic} />, render: () => <GuestTasks node={node} vmid={vmid} /> },
      ]}
    />
  );
}

export function GuestTasks({ node, vmid }: { node: string; vmid: number }) {
  const t = $api.useQuery("get", "/nodes/{node}/tasks", { params: { path: { node }, query: { vmid, limit: 100 } } }, { refetchInterval: 10_000 });
  return (
    <Panel title="Task history">
      <QueryState q={t}>{() => <TaskTable tasks={t.data} />}</QueryState>
    </Panel>
  );
}

function VMConsoleTab({ node, vmid, cfg, running }: { node: string; vmid: number; cfg?: VMConfig; running: boolean }) {
  const serialOnly = cfg?.display?.type === "serial0" || cfg?.display?.type === "none";
  const hasSerial = Object.keys(cfg?.serials ?? {}).length > 0;
  const [mode, setMode] = useState<"vnc" | "serial">(serialOnly ? "serial" : "vnc");
  if (!running) return <Alert color="gray">The VM is not running. Start it to open a console.</Alert>;
  return (
    <Stack gap={4} h="100%">
      {hasSerial && !serialOnly && (
        <Group gap={4}>
          <Button size="xs" variant={mode === "vnc" ? "filled" : "default"} onClick={() => setMode("vnc")}>
            noVNC
          </Button>
          <Button size="xs" variant={mode === "serial" ? "filled" : "default"} onClick={() => setMode("serial")}>
            Serial (xterm.js)
          </Button>
        </Group>
      )}
      {mode === "vnc" ? <VNCConsole node={node} vmid={vmid} /> : <XtermConsole target={{ kind: "qemu", node, vmid, serial: Object.keys(cfg?.serials ?? {})[0] ?? "serial0" }} />}
    </Stack>
  );
}

function VMSummary({ node, vmid, cfg, status }: { node: string; vmid: number; cfg?: VMConfig; status?: VMStatus }) {
  const s = status;
  const running = s?.status === "running";
  return (
    <Stack gap="xs">
      <SimpleGrid cols={{ base: 1, lg: 2 }} spacing="xs">
        <Panel title="Status">
          <Stack gap="xs">
            <InfoTable
              rows={[
                ["Status", <StatusBadge status={s?.status} />],
                ["Node", node],
                ["Uptime", formatUptime(s?.uptime)],
                ["CPU", `${formatPercent(s?.cpu)} of ${s?.cpus ?? "-"} CPU(s)`],
                ["IP addresses", (s?.ips ?? []).join(", ") || (cfg?.agent?.enabled ? "guest agent not running" : "enable the guest agent to see IPs")],
                ["Guest agent", s?.agent ? "running" : cfg?.agent?.enabled ? "enabled, not responding" : "disabled"],
              ]}
            />
            <UsageBar label="Memory" used={s?.mem} total={s?.maxmem} text={`${formatBytes(s?.mem)} of ${formatBytes(s?.maxmem)}`} />
            <Text size="xs" c="dimmed">
              Bootdisk size: {formatBytes(s?.maxdisk)} · Net in/out: {formatBytes(s?.netin)} / {formatBytes(s?.netout)} · Disk read/write: {formatBytes(s?.diskread)} /{" "}
              {formatBytes(s?.diskwrite)}
            </Text>
          </Stack>
        </Panel>
        <Stack gap="xs">
          {cfg?.libvirt?.adopted && <AdoptedPanel node={node} cfg={cfg} />}
          <Panel title="Notes">
            <Text size="sm" style={{ whiteSpace: "pre-wrap" }}>
              {cfg?.description || <Text span c="dimmed">No notes. Edit them under Options.</Text>}
            </Text>
          </Panel>
          {running && cfg?.agent?.enabled && <AgentPanel node={node} vmid={vmid} />}
        </Stack>
      </SimpleGrid>
      <GuestRRD node={node} vmid={vmid} type="qemu" />
    </Stack>
  );
}

/** "Adopted" details: libvirt identity and the preserved, unmodeled XML elements reported by the adoption scan. */
function AdoptedPanel({ node, cfg }: { node: string; cfg: VMConfig }) {
  const scan = $api.useQuery("get", "/nodes/{node}/adopt/scan", { params: { path: { node } } }, { staleTime: 300_000, retry: false });
  const cand = scan.data?.candidates?.find((c) => c.kind === "vm" && (c.name === cfg.libvirt?.domain || c.uuid === cfg.libvirt?.uuid));
  const preserved = (cand?.issues ?? []).filter((i) => i.severity === "info");
  return (
    <Panel title="Adopted libvirt domain">
      <InfoTable
        rows={[
          ["Domain", cfg.libvirt?.domain],
          ["UUID", <Text size="xs" ff="monospace">{cfg.libvirt?.uuid}</Text>],
          ["Adopted", formatDate(cfg.libvirt?.adopted_at)],
        ]}
      />
      <Text size="sm" fw={600} mt="xs">
        Preserved elements (not modeled, kept verbatim)
      </Text>
      {preserved.length ? (
        <List size="sm">
          {preserved.map((i, n) => (
            <List.Item key={n}>{i.message}</List.Item>
          ))}
        </List>
      ) : (
        <Text size="xs" c="dimmed">
          {scan.isPending ? "Loading…" : "None reported."}
        </Text>
      )}
    </Panel>
  );
}

function AgentPanel({ node, vmid }: { node: string; vmid: number }) {
  const os = $api.useMutation("post", "/nodes/{node}/qemu/{vmid}/agent/{command}");
  const net = $api.useMutation("post", "/nodes/{node}/qemu/{vmid}/agent/{command}");
  const fs = $api.useMutation("post", "/nodes/{node}/qemu/{vmid}/agent/{command}");
  const run = () => {
    os.mutate({ params: { path: { node, vmid, command: "get-osinfo" } } });
    net.mutate({ params: { path: { node, vmid, command: "network-get-interfaces" } } });
    fs.mutate({ params: { path: { node, vmid, command: "get-fsinfo" } } });
  };
  type R = { result?: Record<string, unknown> | Record<string, unknown>[] };
  const osr = (os.data as R | undefined)?.result as Record<string, string> | undefined;
  const nets = ((net.data as R | undefined)?.result ?? []) as { name?: string; "ip-addresses"?: { "ip-address": string; prefix: number }[] }[];
  const fss = ((fs.data as R | undefined)?.result ?? []) as { mountpoint?: string; type?: string; "total-bytes"?: number; "used-bytes"?: number }[];
  return (
    <Panel
      title="Guest agent"
      actions={
        <Button size="xs" variant="default" onClick={run} loading={os.isPending}>
          {os.data ? "Refresh" : "Query agent"}
        </Button>
      }
    >
      {os.isError && <Text size="sm" c="red">{errorMessage(os.error as unknown)}</Text>}
      {osr && (
        <InfoTable
          rows={[
            ["OS", osr["pretty-name"] ?? osr.name],
            ["Kernel", osr["kernel-release"]],
            ...nets.map((n) => [n.name, (n["ip-addresses"] ?? []).map((a) => `${a["ip-address"]}/${a.prefix}`).join(", ")] as [string, string]),
            ...fss.map((f) => [`${f.mountpoint} (${f.type})`, `${formatBytes(f["used-bytes"])} / ${formatBytes(f["total-bytes"])}`] as [string, string]),
          ]}
        />
      )}
    </Panel>
  );
}
