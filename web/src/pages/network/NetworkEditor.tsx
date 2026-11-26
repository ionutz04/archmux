// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Host network editor: pending changes → diff → apply with a confirm-or-revert
// countdown (ARCHITECTURE §12.2, NET-05).
import { useEffect, useRef, useState } from "react";
import {
  Alert,
  Badge,
  Button,
  Group,
  Menu,
  Modal,
  MultiSelect,
  NumberInput,
  Progress,
  ScrollArea,
  Select,
  SimpleGrid,
  Stack,
  Switch,
  Table,
  Text,
  TextInput,
} from "@mantine/core";
import { IconAlertTriangle, IconCheck, IconChevronDown, IconPlus } from "@tabler/icons-react";
import { notifications } from "@mantine/notifications";
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "react-router";
import { $api, ApiError, fetchClient } from "../../api/client";
import type { NetworkApply, NetworkConfig, NetworkType } from "../../api/types";
import { ConfirmButton, EmptyRow, ManagedBy, Panel, QueryState } from "../../components/common";
import { useTasks } from "../../components/tasks/TaskContext";
import { invalidatePaths, notifyError, useActionCallbacks } from "../../lib/query";
import { networkPath } from "../../lib/routes";

const INV = ["/nodes/{node}/network"];

export default function NetworkEditor({ node }: { node: string }) {
  const list = $api.useQuery("get", "/nodes/{node}/network", { params: { path: { node } } }, { refetchInterval: 15_000 });
  const nets = list.data ?? [];
  const anyPending = nets.some((n) => n.pending);
  const diff = $api.useQuery("get", "/nodes/{node}/network/diff", { params: { path: { node } }, parseAs: "text" }, { enabled: anyPending });
  const [sel, setSel] = useState<string | null>(null);
  const [edit, setEdit] = useState<{ type: NetworkType; net?: NetworkConfig } | null>(null);
  const [applied, setApplied] = useState<NetworkApply | null>(null);
  const [timeout, setTimeoutS] = useState<number | string>(120);
  const nav = useNavigate();
  const tasks = useTasks();
  const revert = $api.useMutation("delete", "/nodes/{node}/network", useActionCallbacks({ invalidate: INV, success: "Pending changes discarded" }));
  const del = $api.useMutation("delete", "/nodes/{node}/network/{iface}", useActionCallbacks({ invalidate: INV, success: "Marked for deletion (pending)" }));
  // The apply id is chosen here, so the countdown can still confirm when the
  // response is lost (links change under the connection while applying).
  const applyReq = useRef<{ id: string; timeout: number } | null>(null);
  const apply = $api.useMutation("post", "/nodes/{node}/network/apply", {
    onSuccess: (d) => {
      if (d) {
        setApplied(d);
        if (d.upid) tasks.started(d.upid);
      }
    },
    onError: (e: unknown) => {
      const req = applyReq.current;
      if (req && !(e instanceof ApiError && e.status < 500)) {
        // No answer (or a gateway error): the apply may be live. Confirm it by id.
        setApplied({ apply_id: req.id, revert_at: new Date(Date.now() + req.timeout * 1000).toISOString() });
        return;
      }
      notifyError(e, "Apply failed");
    },
  });
  const startApply = () => {
    const t = Number(timeout);
    const id = newApplyID();
    applyReq.current = { id, timeout: t };
    apply.mutate({ params: { path: { node } }, body: { timeout: t, apply_id: id } });
  };
  const cur = nets.find((n) => n.id === sel);
  const editable = cur && cur.type !== "physical";
  return (
    <Stack gap="xs">
      <Panel
        title="Network"
        actions={
          <>
            <Menu>
              <Menu.Target>
                <Button size="xs" leftSection={<IconPlus size={14} />} rightSection={<IconChevronDown size={14} />}>
                  Create
                </Button>
              </Menu.Target>
              <Menu.Dropdown>
                <Menu.Item onClick={() => setEdit({ type: "bridge" })}>Linux bridge</Menu.Item>
                <Menu.Item onClick={() => setEdit({ type: "bond" })}>Bond</Menu.Item>
                <Menu.Item onClick={() => setEdit({ type: "vlan" })}>VLAN</Menu.Item>
                <Menu.Item onClick={() => setEdit({ type: "libvirt" })}>libvirt network (NAT/routed/isolated)</Menu.Item>
              </Menu.Dropdown>
            </Menu>
            <Button size="xs" variant="default" disabled={!editable} onClick={() => cur && setEdit({ type: cur.type, net: cur })}>
              Edit
            </Button>
            <ConfirmButton title="Remove network" disabled={!editable} message={`Remove ${cur?.id}? (pending until applied; refused while guests use it)`} onConfirm={() => cur && del.mutate({ params: { path: { node, iface: cur.id } } })}>
              Remove
            </ConfirmButton>
            <Button size="xs" variant="default" disabled={cur?.type !== "libvirt"} onClick={() => cur && nav(networkPath(node, cur.id))}>
              Details / leases
            </Button>
            <ConfirmButton title="Revert" color="orange" disabled={!anyPending} message="Discard all pending (not applied) network changes?" onConfirm={() => revert.mutate({ params: { path: { node } } })}>
              Revert
            </ConfirmButton>
          </>
        }
      >
        <QueryState q={list}>
          {() => (
            <Table fz="sm" highlightOnHover>
              <Table.Thead>
                <Table.Tr>
                  <Table.Th>Name</Table.Th>
                  <Table.Th>Type</Table.Th>
                  <Table.Th>Active</Table.Th>
                  <Table.Th>Autostart</Table.Th>
                  <Table.Th>Ports / slaves</Table.Th>
                  <Table.Th>CIDR</Table.Th>
                  <Table.Th>Gateway</Table.Th>
                  <Table.Th>Comment</Table.Th>
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {nets.length === 0 && <EmptyRow cols={8} />}
                {nets.map((n) => (
                  <Table.Tr key={n.id} onClick={() => setSel(n.id)} bg={sel === n.id ? "var(--mantine-primary-color-light)" : undefined} style={{ cursor: "pointer" }}>
                    <Table.Td>
                      {n.id} <ManagedBy by={n.managed_by} />
                      {n.pending && (
                        <Badge ml={4} size="xs" color="orange" variant="light">
                          pending
                        </Badge>
                      )}
                      {n.libvirt?.adopted && (
                        <Badge ml={4} size="xs" color="grape" variant="light">
                          adopted
                        </Badge>
                      )}
                    </Table.Td>
                    <Table.Td>{n.type === "libvirt" ? `libvirt (${n.libvirt?.forward ?? "?"})` : n.type}</Table.Td>
                    <Table.Td>{n.active ? "yes" : "no"}</Table.Td>
                    <Table.Td>{n.autostart ? "yes" : "no"}</Table.Td>
                    <Table.Td>{n.type === "libvirt" ? n.libvirt?.bridge : (n.bridge_ports ?? n.slaves ?? (n.vlan_raw_device ? [`${n.vlan_raw_device}.${n.vlan_id}`] : [])).join(" ")}</Table.Td>
                    <Table.Td>{n.type === "libvirt" ? n.libvirt?.cidr : n.cidr}</Table.Td>
                    <Table.Td>{n.gateway}</Table.Td>
                    <Table.Td>{n.comments}</Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
          )}
        </QueryState>
      </Panel>
      {anyPending && (
        <Panel
          title="Pending changes"
          actions={
            <>
              <NumberInput size="xs" w={150} min={0} value={timeout} onChange={setTimeoutS} label="Auto-revert after (s)" />
              <Button size="xs" color="orange" mt="lg" loading={apply.isPending} onClick={startApply}>
                Apply configuration
              </Button>
            </>
          }
        >
          <ScrollArea h={220}>
            <DiffView text={typeof diff.data === "string" ? diff.data : ""} />
          </ScrollArea>
        </Panel>
      )}
      {edit && <NetworkDialog node={node} type={edit.type} net={edit.net} all={nets} onClose={() => setEdit(null)} />}
      {applied && <ApplyCountdown node={node} apply={applied} onDone={() => setApplied(null)} />}
    </Stack>
  );
}

export function DiffView({ text }: { text: string }) {
  if (!text.trim()) return <Text size="sm" c="dimmed">No differences.</Text>;
  return (
    <pre className="mono" style={{ margin: 0 }} data-testid="network-diff">
      {text.split("\n").map((l, i) => (
        <div key={i} className={l.startsWith("+") ? "diff-add" : l.startsWith("-") ? "diff-del" : undefined}>
          {l || " "}
        </div>
      ))}
    </pre>
  );
}

/** 16 lowercase hex digits, the format POST /network/apply accepts. */
export function newApplyID(): string {
  const b = new Uint8Array(8);
  crypto.getRandomValues(b);
  return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

type ApplyState = "settling" | "confirming" | "confirmed" | "reverted" | "unreachable";

/**
 * After POST /network/apply the new config is live but reverts at `revert_at`
 * unless confirmed. The UI waits `settleMs` for links to come up, then confirms
 * automatically as soon as it can reach the API again; the user can also confirm
 * by hand or let it revert.
 */
export function ApplyCountdown({ node, apply, onDone, settleMs = 3000, retryMs = 2000 }: { node: string; apply: NetworkApply; onDone: () => void; settleMs?: number; retryMs?: number }) {
  const revertAt = apply.revert_at ? new Date(apply.revert_at).getTime() : Date.now() + 120_000;
  const total = Math.max(1, revertAt - Date.now());
  const [now, setNow] = useState(Date.now());
  const [state, setState] = useState<ApplyState>("settling");
  const [auto, setAuto] = useState(true);
  const qc = useQueryClient();
  const stateRef = useRef(state);
  stateRef.current = state;

  const confirm = async (): Promise<boolean> => {
    setState("confirming");
    try {
      await fetchClient.POST("/nodes/{node}/network/confirm", { params: { path: { node } }, body: { apply_id: apply.apply_id ?? "" } });
      setState("confirmed");
      void invalidatePaths(qc, INV);
      return true;
    } catch (e) {
      if (e instanceof ApiError && e.status === 410) {
        setState("reverted");
        void invalidatePaths(qc, INV);
        return true;
      }
      setState("unreachable");
      return false;
    }
  };

  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 250);
    return () => clearInterval(t);
  }, []);

  useEffect(() => {
    if (!auto) return;
    let stop = false;
    let timer: ReturnType<typeof setTimeout>;
    const attempt = async () => {
      if (stop || stateRef.current === "confirmed" || stateRef.current === "reverted") return;
      if (Date.now() >= revertAt) {
        setState("reverted");
        return;
      }
      const ok = await confirm();
      if (!ok && !stop) timer = setTimeout(attempt, retryMs);
    };
    timer = setTimeout(attempt, settleMs);
    return () => {
      stop = true;
      clearTimeout(timer);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [auto]);

  const left = Math.max(0, Math.ceil((revertAt - now) / 1000));
  const done = state === "confirmed" || state === "reverted";
  useEffect(() => {
    if (left === 0 && (stateRef.current === "settling" || stateRef.current === "unreachable")) {
      setState("reverted");
      void invalidatePaths(qc, INV);
    }
  }, [left, qc]);
  return (
    <Modal opened onClose={() => done && onDone()} title="Apply network configuration" withCloseButton={done} closeOnClickOutside={false} size="lg">
      <Stack>
        {state === "confirmed" ? (
          <Alert color="teal" icon={<IconCheck />} title="Confirmed">
            The new network configuration is kept.
          </Alert>
        ) : state === "reverted" ? (
          <Alert color="orange" icon={<IconAlertTriangle />} title="Reverted">
            The configuration was not confirmed in time and has been rolled back.
          </Alert>
        ) : (
          <>
            <Text size="sm">
              The new configuration is active. It is rolled back automatically in <b data-testid="revert-countdown">{left}</b> s unless confirmed.
              {auto ? " The UI confirms on its own as soon as it can reach the API again." : ""}
            </Text>
            <Progress value={(1 - Math.max(0, revertAt - now) / total) * 100} color="orange" aria-label="Time until revert" />
            {state === "unreachable" && <Text size="xs" c="orange">API not reachable yet, retrying…</Text>}
          </>
        )}
        {apply.diff && (
          <ScrollArea h={160}>
            <DiffView text={apply.diff} />
          </ScrollArea>
        )}
        <Group justify="flex-end">
          {!done && (
            <>
              <Switch label="Auto-confirm" checked={auto} onChange={(e) => setAuto(e.currentTarget.checked)} />
              <Button variant="default" color="orange" onClick={() => setAuto(false)}>
                Let it revert
              </Button>
              <Button color="teal" loading={state === "confirming"} onClick={() => void confirm()}>
                Confirm now
              </Button>
            </>
          )}
          {done && <Button onClick={onDone}>Close</Button>}
        </Group>
      </Stack>
    </Modal>
  );
}

function NetworkDialog({ node, type, net, all, onClose }: { node: string; type: NetworkType; net?: NetworkConfig; all: NetworkConfig[]; onClose: () => void }) {
  const [v, setV] = useState<NetworkConfig>(
    net ?? {
      id: "",
      type,
      autostart: true,
      method: type === "libvirt" ? undefined : "manual",
      libvirt: type === "libvirt" ? { forward: "nat", cidr: "192.168.150.1/24", dhcp_range: ["192.168.150.10", "192.168.150.200"] } : undefined,
      bond_mode: type === "bond" ? "active-backup" : undefined,
    },
  );
  const [takeover, setTakeover] = useState(false);
  const cb = useActionCallbacks({ invalidate: INV, success: type === "libvirt" ? "libvirt network defined" : "Saved as pending change", onDone: onClose });
  const qc = useQueryClient();
  const create = $api.useMutation("post", "/nodes/{node}/network", {
    ...cb,
    // Creating a libvirt network adds a bridge; a browser on the node itself
    // drops the in-flight request then. If the network exists, it worked.
    onError: async (e: unknown) => {
      if (!(e instanceof ApiError) && v.id) {
        const r = await fetchClient.GET("/nodes/{node}/network/{iface}", { params: { path: { node, iface: v.id } } }).catch(() => null);
        if (r?.data) {
          void invalidatePaths(qc, INV);
          notifications.show({ color: "teal", message: "Network created (the connection dropped while the bridge came up)" });
          onClose();
          return;
        }
      }
      cb.onError(e);
    },
  });
  const update = $api.useMutation("put", "/nodes/{node}/network/{iface}", cb);
  const fresh = $api.useQuery("get", "/nodes/{node}/network/{iface}", { params: { path: { node, iface: net?.id ?? "" } } }, { enabled: !!net });
  const ifaces = all.filter((n) => n.type === "physical" || n.type === "bond" || n.type === "vlan").map((n) => n.id);
  const physicalWithIP = (v.bridge_ports ?? []).filter((p) => all.find((n) => n.id === p && n.type === "physical" && (n.cidr || n.method === "dhcp")));
  const set = (k: keyof NetworkConfig) => (e: React.ChangeEvent<HTMLInputElement>) => setV({ ...v, [k]: e.currentTarget.value || undefined });
  const lv = v.libvirt ?? {};
  return (
    <Modal opened onClose={onClose} title={`${net ? "Edit" : "Create"}: ${type === "libvirt" ? "libvirt network" : type}`} size="lg">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          const { active: _a, pending: _p, managed_by: _m, ...body } = v;
          if (net) update.mutate({ params: { path: { node, iface: net.id } }, body: { ...body, digest: fresh.data?.digest ?? body.digest, takeover: takeover || undefined } });
          else create.mutate({ params: { path: { node } }, body });
        }}
      >
        <Stack>
          <SimpleGrid cols={2}>
            <TextInput label="Name" required disabled={!!net} value={v.id} onChange={(e) => setV({ ...v, id: e.currentTarget.value })} placeholder={type === "bridge" ? "vmbr1" : type === "bond" ? "bond0" : type === "vlan" ? "vmbr0.20" : "amxnat1"} />
            <Switch mt="lg" label="Autostart" checked={!!v.autostart} onChange={(e) => setV({ ...v, autostart: e.currentTarget.checked })} />
            {type === "libvirt" ? (
              <>
                <Select
                  label="Mode"
                  data={["nat", "route", "isolated", "open"]}
                  value={lv.forward ?? "nat"}
                  onChange={(x) => setV({ ...v, libvirt: { ...lv, forward: (x ?? "nat") as "nat" } })}
                  disabled={!!lv.adopted}
                />
                <TextInput label="Bridge name" placeholder="auto (virbrN)" value={lv.bridge ?? ""} onChange={(e) => setV({ ...v, libvirt: { ...lv, bridge: e.currentTarget.value || undefined } })} />
                <TextInput label="Gateway IP/CIDR" value={lv.cidr ?? ""} onChange={(e) => setV({ ...v, libvirt: { ...lv, cidr: e.currentTarget.value } })} />
                <Group grow>
                  <TextInput label="DHCP start" value={lv.dhcp_range?.[0] ?? ""} onChange={(e) => setV({ ...v, libvirt: { ...lv, dhcp_range: [e.currentTarget.value, lv.dhcp_range?.[1] ?? ""] } })} />
                  <TextInput label="DHCP end" value={lv.dhcp_range?.[1] ?? ""} onChange={(e) => setV({ ...v, libvirt: { ...lv, dhcp_range: [lv.dhcp_range?.[0] ?? "", e.currentTarget.value] } })} />
                </Group>
              </>
            ) : (
              <>
                <Select label="IPv4 method" data={["manual", "static", "dhcp"]} value={v.method ?? "manual"} onChange={(x) => setV({ ...v, method: (x ?? "manual") as "manual" })} />
                <NumberInput label="MTU" min={576} value={v.mtu ?? ""} onChange={(x) => setV({ ...v, mtu: x === "" ? undefined : Number(x) })} />
                {v.method === "static" && (
                  <>
                    <TextInput label="IPv4/CIDR" value={v.cidr ?? ""} onChange={set("cidr")} />
                    <TextInput label="Gateway" value={v.gateway ?? ""} onChange={set("gateway")} />
                    <TextInput label="IPv6/CIDR" value={v.cidr6 ?? ""} onChange={set("cidr6")} />
                    <TextInput label="Gateway6" value={v.gateway6 ?? ""} onChange={set("gateway6")} />
                  </>
                )}
              </>
            )}
            {type === "bridge" && (
              <>
                <MultiSelect label="Bridge ports" data={ifaces} value={v.bridge_ports ?? []} onChange={(x) => setV({ ...v, bridge_ports: x })} />
                <Group mt="lg">
                  <Switch label="VLAN aware" checked={!!v.vlan_aware} onChange={(e) => setV({ ...v, vlan_aware: e.currentTarget.checked })} />
                  <Switch label="STP" checked={!!v.stp} onChange={(e) => setV({ ...v, stp: e.currentTarget.checked })} />
                </Group>
              </>
            )}
            {type === "bond" && (
              <>
                <MultiSelect label="Slaves" data={ifaces.filter((i) => i !== v.id)} value={v.slaves ?? []} onChange={(x) => setV({ ...v, slaves: x })} />
                <Select label="Mode" data={["balance-rr", "active-backup", "balance-xor", "broadcast", "802.3ad", "balance-tlb", "balance-alb"]} value={v.bond_mode ?? "active-backup"} onChange={(x) => setV({ ...v, bond_mode: x ?? undefined })} />
                {(v.bond_mode === "802.3ad" || v.bond_mode === "balance-xor") && (
                  <Select label="Hash policy" data={["layer2", "layer2+3", "layer3+4"]} value={v.bond_xmit_hash_policy ?? null} onChange={(x) => setV({ ...v, bond_xmit_hash_policy: x ?? undefined })} />
                )}
              </>
            )}
            {type === "vlan" && (
              <>
                <Select label="Raw device" data={all.filter((n) => n.type !== "libvirt").map((n) => n.id)} value={v.vlan_raw_device ?? null} onChange={(x) => setV({ ...v, vlan_raw_device: x ?? undefined })} />
                <NumberInput label="VLAN tag" min={1} max={4094} value={v.vlan_id ?? ""} onChange={(x) => setV({ ...v, vlan_id: x === "" ? undefined : Number(x) })} />
              </>
            )}
          </SimpleGrid>
          <TextInput label="Comment" value={v.comments ?? ""} onChange={set("comments")} />
          {physicalWithIP.length > 0 && (
            <Alert color="red" icon={<IconAlertTriangle />} title="Uplink takeover">
              {physicalWithIP.join(", ")} carries the host's IP. Enslaving it moves the host address to the bridge and can cut you off; the apply countdown rolls it
              back if the UI cannot confirm.
              <Switch mt="xs" label="I understand: take over the existing connection" checked={takeover} onChange={(e) => setTakeover(e.currentTarget.checked)} />
            </Alert>
          )}
          {type !== "libvirt" && <Text size="xs" c="dimmed">Host interface changes stay pending until you click Apply configuration.</Text>}
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={create.isPending || update.isPending} disabled={physicalWithIP.length > 0 && !takeover && !!net}>
              OK
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}
