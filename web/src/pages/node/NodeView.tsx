// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { lazy, useState } from "react";
import {
  Alert,
  Anchor,
  Badge,
  Button,
  Code,
  Group,
  Menu,
  Modal,
  NumberInput,
  ScrollArea,
  Select,
  SimpleGrid,
  Stack,
  Switch,
  Table,
  Text,
  TextInput,
} from "@mantine/core";
import {
  IconCalendarTime,
  IconChevronDown,
  IconClipboardCheck,
  IconDatabase,
  IconFileText,
  IconFlame,
  IconList,
  IconNetwork,
  IconPackage,
  IconPlayerPlay,
  IconPlayerStop,
  IconPower,
  IconServer,
  IconSettings,
  IconTerminal2,
  IconTransfer,
  IconWorldWww,
} from "@tabler/icons-react";
import { useNavigate, useParams } from "react-router";
import { guestPath } from "../../lib/routes";
import { $api } from "../../api/client";
import type { Check } from "../../api/types";
import { ConfirmButton, EmptyRow, InfoTable, Panel, QueryState, UsageBar } from "../../components/common";
import { NodeRRD } from "../../components/charts/RRD";
import { ObjectView } from "../../components/ObjectView";
import { StatusBadge } from "../../components/StatusIcon";
import { TaskTable } from "../../components/tasks/TaskTable";
import { formatBytes, formatDate, formatPercent, formatUptime } from "../../lib/format";
import { useActionCallbacks } from "../../lib/query";
import { useAuth } from "../../auth/AuthContext";
import { useGuestOptions } from "../../lib/options";
import { CreateDialogs, type CreateKind } from "../../layout/CreateDialogs";

const XtermConsole = lazy(() => import("../../components/console/XtermConsole"));

/**
 * The host shell runs as the caller's unix account, so only PAM users get one
 * (root@pam is root). Tailscale and token principals would only get a 403;
 * say why instead of opening a terminal that cannot connect.
 */
function HostShell({ node }: { node: string }) {
  const { me } = useAuth();
  if (!/@pam$/.test(me.userid ?? "")) {
    return (
      <Alert color="gray" title="The host shell needs a PAM login" data-testid="shell-needs-pam">
        You are signed in as {me.userid}, which has no unix account on {node}. Log in with the pam realm (for example root@pam) to open a shell, or use the VM and container consoles.
      </Alert>
    );
  }
  return <XtermConsole target={{ kind: "host", node }} />;
}
const FirewallPanel = lazy(() => import("../firewall/FirewallPanel"));
const NetworkEditor = lazy(() => import("../network/NetworkEditor"));
const AdoptWizard = lazy(() => import("./AdoptWizard"));
const ic = { size: 16 };

export default function NodeView() {
  const { node = "" } = useParams();
  const st = $api.useQuery("get", "/nodes/{node}/status", { params: { path: { node } } }, { refetchInterval: 10_000 });
  const power = $api.useMutation("post", "/nodes/{node}/status", useActionCallbacks({}));
  const [create, setCreate] = useState<CreateKind | null>(null);
  const [bulk, setBulk] = useState<"start" | "stop" | null>(null);
  return (
    <>
      <ObjectView
        base={`/node/${encodeURIComponent(node)}`}
        icon={<IconServer />}
        title={`Node ${node}`}
        badges={<StatusBadge status={st.data?.status} />}
        actions={
          <>
            <Button size="xs" variant="default" onClick={() => setCreate("vm")}>
              Create VM
            </Button>
            <Button size="xs" variant="default" onClick={() => setCreate("ct")}>
              Create CT
            </Button>
            <Menu>
              <Menu.Target>
                <Button size="xs" variant="default" rightSection={<IconChevronDown size={14} />}>
                  Bulk actions
                </Button>
              </Menu.Target>
              <Menu.Dropdown>
                <Menu.Item leftSection={<IconPlayerPlay size={14} />} onClick={() => setBulk("start")}>
                  Bulk start
                </Menu.Item>
                <Menu.Item leftSection={<IconPlayerStop size={14} />} onClick={() => setBulk("stop")}>
                  Bulk stop
                </Menu.Item>
              </Menu.Dropdown>
            </Menu>
            <ConfirmButton title="Reboot node" leftSection={<IconPower size={14} />} message={`Reboot ${node}? Guests are shut down by archmox-guests first.`} typeToConfirm={node} onConfirm={() => power.mutate({ params: { path: { node } }, body: { command: "reboot" } })}>
              Reboot
            </ConfirmButton>
            <ConfirmButton title="Shut down node" message={`Shut down ${node}?`} typeToConfirm={node} onConfirm={() => power.mutate({ params: { path: { node } }, body: { command: "shutdown" } })}>
              Shutdown
            </ConfirmButton>
          </>
        }
        tabs={[
          { value: "summary", label: "Summary", icon: <IconList {...ic} />, render: () => <NodeSummary node={node} /> },
          { value: "shell", label: "Shell", icon: <IconTerminal2 {...ic} />, render: () => <HostShell node={node} /> },
          { value: "services", label: "System", icon: <IconSettings {...ic} />, render: () => <Services node={node} />, section: "System" },
          { value: "network", label: "Network", icon: <IconNetwork {...ic} />, render: () => <NetworkEditor node={node} /> },
          { value: "dns", label: "DNS", icon: <IconWorldWww {...ic} />, render: () => <DNS node={node} /> },
          { value: "time", label: "Time", icon: <IconCalendarTime {...ic} />, render: () => <Time node={node} /> },
          { value: "journal", label: "System log", icon: <IconFileText {...ic} />, render: () => <Journal node={node} /> },
          { value: "updates", label: "Updates", icon: <IconPackage {...ic} />, render: () => <Updates node={node} /> },
          { value: "disks", label: "Disks", icon: <IconDatabase {...ic} />, render: () => <Disks node={node} /> },
          { value: "firewall", label: "Firewall", icon: <IconFlame {...ic} />, render: () => <FirewallPanel scope={{ kind: "node", node }} /> },
          { value: "adopt", label: "Adopt libvirt", icon: <IconTransfer {...ic} />, render: () => <AdoptWizard node={node} />, section: "Migration" },
          { value: "tasks", label: "Task history", icon: <IconList {...ic} />, render: () => <NodeTasks node={node} /> },
        ]}
      />
      <CreateDialogs kind={create} node={node} onClose={() => setCreate(null)} />
      {bulk && <BulkDialog node={node} kind={bulk} onClose={() => setBulk(null)} />}
    </>
  );
}

function BulkDialog({ node, kind, onClose }: { node: string; kind: "start" | "stop"; onClose: () => void }) {
  const guests = useGuestOptions();
  const [onboot, setOnboot] = useState(true);
  const [sel, setSel] = useState<string[]>([]);
  const cb = useActionCallbacks({ onDone: onClose });
  const start = $api.useMutation("post", "/nodes/{node}/startall", cb);
  const stop = $api.useMutation("post", "/nodes/{node}/stopall", cb);
  return (
    <Modal opened onClose={onClose} title={kind === "start" ? "Bulk start" : "Bulk stop"}>
      <Stack>
        {kind === "start" ? (
          <>
            <Switch label="Only guests with start-at-boot (in start order)" checked={onboot} onChange={(e) => setOnboot(e.currentTarget.checked)} />
            {!onboot && (
              <Select
                label="Add guest"
                data={guests.filter((g) => !sel.includes(g.value))}
                value={null}
                onChange={(x) => x && setSel([...sel, x])}
                searchable
                description={sel.length ? `Selected: ${sel.join(", ")}` : "All guests if none selected"}
              />
            )}
          </>
        ) : (
          <Text size="sm">Shut down all guests on {node} in reverse start order.</Text>
        )}
        <Group justify="flex-end">
          <Button
            color={kind === "stop" ? "red" : undefined}
            loading={start.isPending || stop.isPending}
            onClick={() =>
              kind === "start"
                ? start.mutate({ params: { path: { node } }, body: { onboot, vms: !onboot && sel.length ? sel.map(Number) : undefined } })
                : stop.mutate({ params: { path: { node } } })
            }
          >
            {kind === "start" ? "Start" : "Stop"}
          </Button>
        </Group>
      </Stack>
    </Modal>
  );
}

const CHECK_COLOR: Record<string, string> = { ok: "teal", warning: "yellow", missing: "orange", error: "red" };

export function ChecksTable({ checks }: { checks: Check[] | undefined }) {
  return (
    <Table fz="sm">
      <Table.Tbody>
        {(checks ?? []).length === 0 && <EmptyRow cols={3} />}
        {(checks ?? []).map((c) => (
          <Table.Tr key={c.id}>
            <Table.Td w={140}>
              <Badge color={CHECK_COLOR[c.status ?? ""] ?? "gray"} variant="light">
                {c.status}
              </Badge>
            </Table.Td>
            <Table.Td w={160}>{c.id}</Table.Td>
            <Table.Td>
              {c.message}
              {c.fix && (
                <Text size="xs" c="dimmed">
                  Suggested: <Code>{c.fix}</Code>
                </Text>
              )}
            </Table.Td>
          </Table.Tr>
        ))}
      </Table.Tbody>
    </Table>
  );
}

function NodeSummary({ node }: { node: string }) {
  const st = $api.useQuery("get", "/nodes/{node}/status", { params: { path: { node } } }, { refetchInterval: 10_000 });
  const pre = $api.useQuery("get", "/nodes/{node}/prereqs", { params: { path: { node } } }, { staleTime: 300_000 });
  const n = st.data;
  // The local node's status has no tailscale_ip/dns; the cluster member list does.
  const members = $api.useQuery("get", "/cluster/nodes", {}, { staleTime: 60_000, enabled: !!n && !n.tailscale_ip });
  const member = members.data?.find((m) => m.node === node);
  const tsIP = n?.tailscale_ip ?? member?.tailscale_ip;
  const tsDNS = n?.tailscale_dns ?? member?.tailscale_dns;
  return (
    <Stack gap="xs">
      <SimpleGrid cols={{ base: 1, lg: 2 }} spacing="xs">
        <Panel title="Status">
          <QueryState q={st}>
            {() => (
              <Stack gap="xs">
                <UsageBar label="CPU usage" used={n?.cpu} total={1} text={`${formatPercent(n?.cpu)} of ${n?.maxcpu} CPU(s)`} />
                <UsageBar label="Memory" used={n?.mem} total={n?.maxmem} text={`${formatBytes(n?.mem)} of ${formatBytes(n?.maxmem)}`} />
                <InfoTable
                  rows={[
                    ["Uptime", formatUptime(n?.uptime)],
                    ["Kernel", n?.kernel],
                    ["archmox", n?.version],
                    ["libvirt / QEMU", `${n?.libvirt_version ?? "-"} / ${n?.qemu_version ?? "-"}`],
                    ["LXC", n?.lxc_version],
                    ["Tailscale", `${tsIP ?? "-"}${tsDNS ? ` (${tsDNS})` : ""}`],
                    ["Node ID", <Text size="xs" ff="monospace">{n?.id || member?.id || "-"}</Text>],
                  ]}
                />
              </Stack>
            )}
          </QueryState>
        </Panel>
        <Panel title="Host prerequisites">
          <QueryState q={pre}>{() => <ChecksTable checks={pre.data} />}</QueryState>
          <Text size="xs" c="dimmed" mt="xs">
            Suggested commands are never run automatically.
          </Text>
        </Panel>
      </SimpleGrid>
      <NodeGuests node={node} />
      <NodeRRD node={node} />
    </Stack>
  );
}

function NodeGuests({ node }: { node: string }) {
  const vms = $api.useQuery("get", "/nodes/{node}/qemu", { params: { path: { node } } }, { refetchInterval: 15_000 });
  const cts = $api.useQuery("get", "/nodes/{node}/lxc", { params: { path: { node } } }, { refetchInterval: 15_000 });
  const nav = useNavigate();
  const rows = [
    ...(vms.data ?? []).map((g) => ({ ...g, type: "qemu" as const })),
    ...(cts.data ?? []).map((g) => ({ ...g, type: "lxc" as const })),
  ].sort((a, b) => (a.vmid ?? 0) - (b.vmid ?? 0));
  return (
    <Panel title="Guests">
      <Table fz="sm" highlightOnHover>
        <Table.Thead>
          <Table.Tr>
            <Table.Th>ID</Table.Th>
            <Table.Th>Name</Table.Th>
            <Table.Th>Type</Table.Th>
            <Table.Th>Status</Table.Th>
            <Table.Th>CPU</Table.Th>
            <Table.Th>Memory</Table.Th>
            <Table.Th>Uptime</Table.Th>
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {rows.length === 0 && <EmptyRow cols={7} text="No guests on this node." />}
          {rows.map((g) => (
            <Table.Tr key={`${g.type}/${g.vmid}`} style={{ cursor: "pointer" }} onClick={() => nav(guestPath(g.type, node, g.vmid ?? 0))}>
              <Table.Td>{g.vmid}</Table.Td>
              <Table.Td>{g.name}</Table.Td>
              <Table.Td>{g.type === "qemu" ? "VM" : "CT"}</Table.Td>
              <Table.Td>
                <StatusBadge status={g.status} />
              </Table.Td>
              <Table.Td>{formatPercent(g.cpu)}</Table.Td>
              <Table.Td>
                {formatBytes(g.mem)} / {formatBytes(g.maxmem)}
              </Table.Td>
              <Table.Td>{formatUptime(g.uptime)}</Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
    </Panel>
  );
}

function Services({ node }: { node: string }) {
  const s = $api.useQuery("get", "/nodes/{node}/services", { params: { path: { node } } }, { refetchInterval: 15_000 });
  const act = $api.useMutation("post", "/nodes/{node}/services/{service}/{action}", useActionCallbacks({ invalidate: ["/nodes/{node}/services"] }));
  const run = (service: string, action: "start" | "stop" | "restart" | "reload") => act.mutate({ params: { path: { node, service, action } } });
  return (
    <Panel title="Services">
      <QueryState q={s}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Unit</Table.Th>
                <Table.Th>Description</Table.Th>
                <Table.Th>Active</Table.Th>
                <Table.Th>Sub</Table.Th>
                <Table.Th>Enabled</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(s.data ?? []).map((u) => (
                <Table.Tr key={u.name}>
                  <Table.Td>{u.name}</Table.Td>
                  <Table.Td>{u.desc}</Table.Td>
                  <Table.Td>
                    <StatusBadge status={u.active} />
                  </Table.Td>
                  <Table.Td>{u.sub}</Table.Td>
                  <Table.Td>{u.enabled}</Table.Td>
                  <Table.Td>
                    <Group gap={4} justify="flex-end" wrap="nowrap">
                      <Button size="xs" variant="default" disabled={u.active === "active"} onClick={() => run(u.name ?? "", "start")}>
                        Start
                      </Button>
                      <ConfirmButton title="Stop service" message={`Stop ${u.name}?`} disabled={u.active !== "active"} onConfirm={() => run(u.name ?? "", "stop")}>
                        Stop
                      </ConfirmButton>
                      <Button size="xs" variant="default" onClick={() => run(u.name ?? "", "restart")}>
                        Restart
                      </Button>
                      <Button size="xs" variant="default" disabled={u.active !== "active"} onClick={() => run(u.name ?? "", "reload")}>
                        Reload
                      </Button>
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

function DNS({ node }: { node: string }) {
  const q = $api.useQuery("get", "/nodes/{node}/dns", { params: { path: { node } } });
  const save = $api.useMutation("put", "/nodes/{node}/dns", useActionCallbacks({ invalidate: ["/nodes/{node}/dns"], success: "DNS saved" }));
  return (
    <Panel title="DNS">
      <QueryState q={q}>
        {() => (
          <DNSForm
            key={JSON.stringify(q.data)}
            initial={q.data ?? {}}
            busy={save.isPending}
            onSave={(v) => save.mutate({ params: { path: { node } }, body: { search: v.search, dns1: v.dns1, dns2: v.dns2, dns3: v.dns3 } })}
          />
        )}
      </QueryState>
    </Panel>
  );
}

function DNSForm({ initial, busy, onSave }: { initial: { search?: string; dns1?: string; dns2?: string; dns3?: string; backend?: string }; busy: boolean; onSave: (v: typeof initial) => void }) {
  const [v, setV] = useState(initial);
  return (
    <Stack maw={480}>
      <TextInput label="Search domain" value={v.search ?? ""} onChange={(e) => setV({ ...v, search: e.currentTarget.value })} />
      <TextInput label="DNS server 1" value={v.dns1 ?? ""} onChange={(e) => setV({ ...v, dns1: e.currentTarget.value })} />
      <TextInput label="DNS server 2" value={v.dns2 ?? ""} onChange={(e) => setV({ ...v, dns2: e.currentTarget.value })} />
      <TextInput label="DNS server 3" value={v.dns3 ?? ""} onChange={(e) => setV({ ...v, dns3: e.currentTarget.value })} />
      <Text size="xs" c="dimmed">
        Backend: {initial.backend ?? "-"}. Saving writes an archmox drop-in for that backend (NetworkManager global DNS or systemd-resolved; no connection profile
        is changed); clearing every field returns to the automatic configuration. With Tailscale MagicDNS, 100.100.100.100 should stay first.
      </Text>
      <Group>
        <Button loading={busy} onClick={() => onSave(v)}>
          Save
        </Button>
      </Group>
    </Stack>
  );
}

function Time({ node }: { node: string }) {
  const q = $api.useQuery("get", "/nodes/{node}/time", { params: { path: { node } } }, { refetchInterval: 30_000 });
  const save = $api.useMutation("put", "/nodes/{node}/time", useActionCallbacks({ invalidate: ["/nodes/{node}/time"], success: "Time zone saved" }));
  const [tz, setTz] = useState<string | null>(null);
  const zones = typeof Intl.supportedValuesOf === "function" ? Intl.supportedValuesOf("timeZone") : [];
  return (
    <Panel title="Time">
      <QueryState q={q}>
        {() => (
          <Stack maw={480}>
            <InfoTable
              rows={[
                ["Local time", formatDate(q.data?.localtime)],
                ["NTP synchronized", q.data?.ntp_synced ? "yes" : "no"],
              ]}
            />
            <Select label="Time zone" searchable data={[...new Set([...(zones as string[]), q.data?.timezone ?? "UTC"])]} value={tz ?? q.data?.timezone ?? null} onChange={setTz} />
            <Group>
              <Button disabled={!tz || tz === q.data?.timezone} loading={save.isPending} onClick={() => tz && save.mutate({ params: { path: { node } }, body: { timezone: tz } })}>
                Save
              </Button>
            </Group>
          </Stack>
        )}
      </QueryState>
    </Panel>
  );
}

function Journal({ node }: { node: string }) {
  const [unit, setUnit] = useState("");
  const [lines, setLines] = useState<number | string>(500);
  const [since, setSince] = useState("");
  const q = $api.useQuery(
    "get",
    "/nodes/{node}/journal",
    { params: { path: { node }, query: { unit: unit || undefined, lastentries: Number(lines) || 500, since: since || undefined } } },
    { refetchInterval: 10_000 },
  );
  return (
    <Panel
      title="System log"
      actions={
        <>
          <TextInput size="xs" placeholder="unit (e.g. archmoxd)" value={unit} onChange={(e) => setUnit(e.currentTarget.value)} />
          <TextInput size="xs" placeholder="since (e.g. -1h)" value={since} onChange={(e) => setSince(e.currentTarget.value)} w={130} />
          <NumberInput size="xs" w={90} value={lines} onChange={setLines} min={10} max={10000} aria-label="lines" />
        </>
      }
    >
      <ScrollArea h={520} type="auto">
        <pre className="mono" style={{ margin: 0 }}>
          {(q.data ?? []).join("\n")}
        </pre>
      </ScrollArea>
    </Panel>
  );
}

function Updates({ node }: { node: string }) {
  const q = $api.useQuery("get", "/nodes/{node}/updates", { params: { path: { node } } });
  const refresh = $api.useMutation("post", "/nodes/{node}/updates", useActionCallbacks({ invalidate: ["/nodes/{node}/updates"] }));
  const [changelog, setChangelog] = useState<string | null>(null);
  const affecting = (q.data ?? []).filter((u) => u.affects);
  return (
    <Panel
      title="Package updates"
      actions={
        <Button size="xs" loading={refresh.isPending} onClick={() => refresh.mutate({ params: { path: { node } } })}>
          Refresh
        </Button>
      }
    >
      {affecting.length > 0 && (
        <Alert color="yellow" mb="xs">
          {affecting.length} update(s) affect virtualization ({[...new Set(affecting.map((u) => u.affects))].join(", ")}). Running guests keep the old QEMU until restarted; archmox
          flags them as "needs restart". Install with pacman -Syu on the host.
        </Alert>
      )}
      <QueryState q={q}>
        {() => (
          <Table fz="sm">
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Package</Table.Th>
                <Table.Th>Installed</Table.Th>
                <Table.Th>Available</Table.Th>
                <Table.Th>Affects</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(q.data ?? []).length === 0 && <EmptyRow cols={4} text="System is up to date." />}
              {(q.data ?? []).map((u) => (
                <Table.Tr key={u.name}>
                  <Table.Td>
                    <Anchor component="button" size="sm" onClick={() => setChangelog(u.name ?? null)}>
                      {u.name}
                    </Anchor>
                  </Table.Td>
                  <Table.Td>{u.old}</Table.Td>
                  <Table.Td>{u.new}</Table.Td>
                  <Table.Td>{u.affects && <Badge color="yellow" variant="light">{u.affects}</Badge>}</Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
      </QueryState>
      {changelog && <ChangelogModal node={node} name={changelog} onClose={() => setChangelog(null)} />}
    </Panel>
  );
}

/** Packaging history (Arch GitLab) and local changelog of one package. */
function ChangelogModal({ node, name, onClose }: { node: string; name: string; onClose: () => void }) {
  const q = $api.useQuery("get", "/nodes/{node}/updates/changelog", { params: { path: { node }, query: { name } } });
  return (
    <Modal opened onClose={onClose} title={`Changelog: ${name}`} size="xl">
      <QueryState q={q}>
        {() => (
          <Stack gap="xs">
            <Text size="sm">
              {q.data?.version && <>Available: {q.data.version}. </>}
              {q.data?.url && (
                <Anchor href={q.data.url} target="_blank" rel="noreferrer" size="sm">
                  Upstream project
                </Anchor>
              )}
              {q.data?.source && (
                <>
                  {" · "}
                  <Anchor href={q.data.source} target="_blank" rel="noreferrer" size="sm">
                    Packaging history ({q.data.base})
                  </Anchor>
                </>
              )}
            </Text>
            {q.data?.error && (
              <Alert color="gray" variant="light">
                {q.data.error}
              </Alert>
            )}
            {(q.data?.commits ?? []).length > 0 && (
              <Table fz="sm">
                <Table.Tbody>
                  {(q.data?.commits ?? []).map((c) => (
                    <Table.Tr key={c.id}>
                      <Table.Td w={110}>{formatDate(c.date)}</Table.Td>
                      <Table.Td>{c.title}</Table.Td>
                      <Table.Td w={140}>
                        <Text size="xs" c="dimmed">
                          {c.author}
                        </Text>
                      </Table.Td>
                    </Table.Tr>
                  ))}
                </Table.Tbody>
              </Table>
            )}
            {q.data?.local && (
              <ScrollArea h={240} type="auto">
                <pre className="mono" style={{ margin: 0 }}>
                  {q.data.local}
                </pre>
              </ScrollArea>
            )}
          </Stack>
        )}
      </QueryState>
    </Modal>
  );
}

function Disks({ node }: { node: string }) {
  const q = $api.useQuery("get", "/nodes/{node}/disks/list", { params: { path: { node } } });
  const [smart, setSmart] = useState<string | null>(null);
  const [op, setOp] = useState<{ disk: string; operation: "wipe" | "initgpt" | "lvmthin" | "directory" } | null>(null);
  return (
    <Panel title="Disks">
      <QueryState q={q}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Device</Table.Th>
                <Table.Th>Type</Table.Th>
                <Table.Th>Usage</Table.Th>
                <Table.Th>Size</Table.Th>
                <Table.Th>Model</Table.Th>
                <Table.Th>Serial</Table.Th>
                <Table.Th>S.M.A.R.T.</Table.Th>
                <Table.Th>Wearout</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(q.data ?? []).map((d) => (
                <Table.Tr key={d.devpath}>
                  <Table.Td>{d.devpath}</Table.Td>
                  <Table.Td>{d.type}</Table.Td>
                  <Table.Td>{d.used || "unused"}</Table.Td>
                  <Table.Td>{formatBytes(d.size)}</Table.Td>
                  <Table.Td>{d.model}</Table.Td>
                  <Table.Td>{d.serial}</Table.Td>
                  <Table.Td>{d.health || "-"}</Table.Td>
                  <Table.Td>{d.wearout !== undefined ? `${d.wearout}%` : "-"}</Table.Td>
                  <Table.Td>
                    <Group gap={4} justify="flex-end" wrap="nowrap">
                      <Button size="xs" variant="default" onClick={() => setSmart(d.devpath ?? "")}>
                        S.M.A.R.T.
                      </Button>
                      <Menu>
                        <Menu.Target>
                          <Button size="xs" variant="default" disabled={!!d.used} rightSection={<IconChevronDown size={12} />}>
                            Initialize
                          </Button>
                        </Menu.Target>
                        <Menu.Dropdown>
                          <Menu.Item onClick={() => setOp({ disk: d.devpath ?? "", operation: "initgpt" })}>Initialize with GPT</Menu.Item>
                          <Menu.Item onClick={() => setOp({ disk: d.devpath ?? "", operation: "directory" })}>Create directory storage</Menu.Item>
                          <Menu.Item onClick={() => setOp({ disk: d.devpath ?? "", operation: "lvmthin" })}>Create LVM-thin storage</Menu.Item>
                          <Menu.Item color="red" onClick={() => setOp({ disk: d.devpath ?? "", operation: "wipe" })}>
                            Wipe disk
                          </Menu.Item>
                        </Menu.Dropdown>
                      </Menu>
                    </Group>
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
      </QueryState>
      {smart && <SmartDialog node={node} disk={smart} onClose={() => setSmart(null)} />}
      {op && <DiskOpDialog node={node} {...op} onClose={() => setOp(null)} />}
    </Panel>
  );
}

function SmartDialog({ node, disk, onClose }: { node: string; disk: string; onClose: () => void }) {
  const q = $api.useQuery("get", "/nodes/{node}/disks/smart", { params: { path: { node }, query: { disk } } });
  return (
    <Modal opened onClose={onClose} title={`S.M.A.R.T. ${disk}`} size="lg">
      <QueryState q={q}>
        {() => (
          <ScrollArea h={420}>
            <pre className="mono">{JSON.stringify(q.data, null, 2)}</pre>
          </ScrollArea>
        )}
      </QueryState>
    </Modal>
  );
}

function DiskOpDialog({ node, disk, operation, onClose }: { node: string; disk: string; operation: "wipe" | "initgpt" | "lvmthin" | "directory"; onClose: () => void }) {
  const [confirm, setConfirm] = useState("");
  const [name, setName] = useState("");
  const [fs, setFs] = useState<"ext4" | "xfs" | "btrfs">("ext4");
  const [addStorage, setAddStorage] = useState(true);
  const run = $api.useMutation("post", "/nodes/{node}/disks/{operation}", useActionCallbacks({ invalidate: ["/nodes/{node}/disks", "/storage"], onDone: onClose }));
  const needsName = operation === "lvmthin" || operation === "directory";
  return (
    <Modal opened onClose={onClose} title={`${operation} ${disk}`}>
      <Stack>
        <Alert color="red">This destroys all data on {disk}.</Alert>
        {needsName && <TextInput label={operation === "lvmthin" ? "Volume group / thin pool name" : "Storage name"} value={name} onChange={(e) => setName(e.currentTarget.value)} required />}
        {operation === "directory" && <Select label="Filesystem" data={["ext4", "xfs", "btrfs"]} value={fs} onChange={(x) => setFs((x ?? "ext4") as "ext4")} />}
        {needsName && <Switch label="Add as storage" checked={addStorage} onChange={(e) => setAddStorage(e.currentTarget.checked)} />}
        <TextInput label={`Type ${disk} to confirm`} value={confirm} onChange={(e) => setConfirm(e.currentTarget.value)} />
        <Group justify="flex-end">
          <Button
            color="red"
            disabled={confirm !== disk || (needsName && !name)}
            loading={run.isPending}
            onClick={() =>
              run.mutate({
                params: { path: { node, operation } },
                body: { disk, confirm, name: name || undefined, filesystem: operation === "directory" ? fs : undefined, add_storage: needsName ? addStorage : undefined },
              })
            }
          >
            Run
          </Button>
        </Group>
      </Stack>
    </Modal>
  );
}

function NodeTasks({ node }: { node: string }) {
  const [type, setType] = useState("");
  const [user, setUser] = useState("");
  const [running, setRunning] = useState(false);
  const q = $api.useQuery(
    "get",
    "/nodes/{node}/tasks",
    { params: { path: { node }, query: { typefilter: type || undefined, userfilter: user || undefined, running: running || undefined, limit: 200 } } },
    { refetchInterval: 10_000 },
  );
  return (
    <Panel
      title="Task history"
      actions={
        <>
          <TextInput size="xs" placeholder="type filter" value={type} onChange={(e) => setType(e.currentTarget.value)} />
          <TextInput size="xs" placeholder="user filter" value={user} onChange={(e) => setUser(e.currentTarget.value)} />
          <Switch size="xs" label="Running only" checked={running} onChange={(e) => setRunning(e.currentTarget.checked)} />
          <IconClipboardCheck size={16} />
        </>
      }
    >
      <QueryState q={q}>{() => <TaskTable tasks={q.data} />}</QueryState>
    </Panel>
  );
}
