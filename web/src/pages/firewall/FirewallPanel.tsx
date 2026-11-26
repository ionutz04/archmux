// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import {
  ActionIcon,
  Alert,
  Badge,
  Button,
  Code,
  Group,
  Modal,
  ScrollArea,
  Select,
  SimpleGrid,
  Stack,
  Switch,
  Table,
  Tabs,
  Text,
  TextInput,
} from "@mantine/core";
import { IconArrowDown, IconArrowUp, IconInfoCircle, IconPlus } from "@tabler/icons-react";
import { $api, ApiError } from "../../api/client";
import type { FirewallOptions, FirewallRule, GuestType } from "../../api/types";
import { ConfirmButton, EmptyRow, Panel, QueryState } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";

export type FirewallScope = { kind: "cluster" } | { kind: "node"; node: string } | { kind: "guest"; node: string; guesttype: GuestType; vmid: number };

interface Ops {
  options?: FirewallOptions;
  rules?: FirewallRule[];
  loading: boolean;
  saveOptions: (o: FirewallOptions) => void;
  addRule: (r: FirewallRule) => void;
  updateRule: (pos: number, r: FirewallRule) => void;
  deleteRule: (pos: number) => void;
}

export default function FirewallPanel({ scope }: { scope: FirewallScope }) {
  if (scope.kind === "cluster") return <ClusterFW />;
  if (scope.kind === "node") return <NodeFW node={scope.node} />;
  return <GuestFW node={scope.node} guesttype={scope.guesttype} vmid={scope.vmid} />;
}

const INV = ["/cluster/firewall", "/nodes/{node}/firewall", "/nodes/{node}/{guesttype}/{vmid}/firewall"];

function ClusterFW() {
  const options = $api.useQuery("get", "/cluster/firewall/options");
  const rules = $api.useQuery("get", "/cluster/firewall/rules");
  const cb = useActionCallbacks({ invalidate: INV });
  const setO = $api.useMutation("put", "/cluster/firewall/options", cb);
  const add = $api.useMutation("post", "/cluster/firewall/rules", cb);
  const upd = $api.useMutation("put", "/cluster/firewall/rules/{pos}", cb);
  const del = $api.useMutation("delete", "/cluster/firewall/rules/{pos}", cb);
  return (
    <FirewallView
      title="Datacenter firewall"
      ops={{
        options: options.data,
        rules: rules.data,
        loading: options.isPending || rules.isPending,
        saveOptions: (o) => setO.mutate({ body: o }),
        addRule: (r) => add.mutate({ body: r }),
        updateRule: (pos, r) => upd.mutate({ params: { path: { pos } }, body: r }),
        deleteRule: (pos) => del.mutate({ params: { path: { pos } } }),
      }}
    />
  );
}

function NodeFW({ node }: { node: string }) {
  const p = { params: { path: { node } } };
  const options = $api.useQuery("get", "/nodes/{node}/firewall/options", p);
  const rules = $api.useQuery("get", "/nodes/{node}/firewall/rules", p);
  const cb = useActionCallbacks({ invalidate: INV });
  const setO = $api.useMutation("put", "/nodes/{node}/firewall/options", cb);
  const add = $api.useMutation("post", "/nodes/{node}/firewall/rules", cb);
  const upd = $api.useMutation("put", "/nodes/{node}/firewall/rules/{pos}", cb);
  const del = $api.useMutation("delete", "/nodes/{node}/firewall/rules/{pos}", cb);
  return (
    <FirewallView
      title={`Node firewall: ${node}`}
      log={<FirewallLog node={node} />}
      ruleset={<FirewallRuleset node={node} />}
      ops={{
        options: options.data,
        rules: rules.data,
        loading: options.isPending || rules.isPending,
        saveOptions: (o) => setO.mutate({ ...p, body: o }),
        addRule: (r) => add.mutate({ ...p, body: r }),
        updateRule: (pos, r) => upd.mutate({ params: { path: { node, pos } }, body: r }),
        deleteRule: (pos) => del.mutate({ params: { path: { node, pos } } }),
      }}
    />
  );
}

function GuestFW({ node, guesttype, vmid }: { node: string; guesttype: GuestType; vmid: number }) {
  const p = { params: { path: { node, guesttype, vmid } } };
  const options = $api.useQuery("get", "/nodes/{node}/{guesttype}/{vmid}/firewall/options", p);
  const rules = $api.useQuery("get", "/nodes/{node}/{guesttype}/{vmid}/firewall/rules", p);
  const cb = useActionCallbacks({ invalidate: INV });
  const setO = $api.useMutation("put", "/nodes/{node}/{guesttype}/{vmid}/firewall/options", cb);
  const add = $api.useMutation("post", "/nodes/{node}/{guesttype}/{vmid}/firewall/rules", cb);
  const upd = $api.useMutation("put", "/nodes/{node}/{guesttype}/{vmid}/firewall/rules/{pos}", cb);
  const del = $api.useMutation("delete", "/nodes/{node}/{guesttype}/{vmid}/firewall/rules/{pos}", cb);
  return (
    <FirewallView
      title={`Guest firewall: ${vmid}`}
      note="Rules apply to NICs with firewall enabled (Hardware → Network device → Firewall)."
      ops={{
        options: options.data,
        rules: rules.data,
        loading: options.isPending || rules.isPending,
        saveOptions: (o) => setO.mutate({ ...p, body: o }),
        addRule: (r) => add.mutate({ ...p, body: r }),
        updateRule: (pos, r) => upd.mutate({ params: { path: { node, guesttype, vmid, pos } }, body: r }),
        deleteRule: (pos) => del.mutate({ params: { path: { node, guesttype, vmid, pos } } }),
      }}
    />
  );
}

function FirewallRuleset({ node }: { node: string }) {
  const rs = $api.useQuery("get", "/nodes/{node}/firewall/ruleset", { params: { path: { node } } });
  const err: unknown = rs.error;
  if (err instanceof ApiError && err.status === 422) {
    // The configuration does not compile (e.g. the anti-lockout check): show why, field by field.
    return (
      <Alert color="orange" title="The firewall ruleset cannot be compiled" data-testid="fw-ruleset-error">
        <Stack gap={4}>
          <Text size="sm">{err.message}</Text>
          {Object.entries(err.fields ?? {}).map(([k, v]) => (
            <Text size="sm" key={k}>
              <Code>{k}</Code>: {v}
            </Text>
          ))}
          {err.fields?.management_cidrs !== undefined && (
            <Text size="xs" c="dimmed">
              Set firewall.management_cidrs in archmox.yaml (the addresses that keep SSH and the web UI reachable), or use an ACCEPT input policy on this node.
            </Text>
          )}
        </Stack>
      </Alert>
    );
  }
  return (
    <QueryState q={rs}>
      {() => (
        <Stack gap="xs">
          <Group gap="xs">
            <Badge color={rs.data?.enabled ? "teal" : "gray"} variant="light">
              {rs.data?.enabled ? "enabled" : "disabled"}
            </Badge>
            <Badge color={rs.data?.loaded ? "teal" : "gray"} variant="light">
              {rs.data?.loaded ? "loaded in nftables" : "not loaded"}
            </Badge>
            <Text size="xs" c="dimmed">
              Compiled nftables script for this node (read-only).
            </Text>
          </Group>
          <ScrollArea h={420}>
            <pre className="mono" data-testid="fw-ruleset" style={{ margin: 0 }}>
              {rs.data?.script || "Nothing compiled: the firewall is disabled."}
            </pre>
          </ScrollArea>
        </Stack>
      )}
    </QueryState>
  );
}

function FirewallLog({ node }: { node: string }) {
  const log = $api.useQuery("get", "/nodes/{node}/firewall/log", { params: { path: { node }, query: { limit: 500 } } }, { refetchInterval: 10_000 });
  return (
    <ScrollArea h={360}>
      <pre className="mono" style={{ margin: 0 }}>
        {(log.data ?? []).join("\n") || "No log entries (prefix archmox-fw:)."}
      </pre>
    </ScrollArea>
  );
}

function FirewallView({ title, ops, log, ruleset, note }: { title: string; ops: Ops; log?: React.ReactNode; ruleset?: React.ReactNode; note?: string }) {
  const [edit, setEdit] = useState<FirewallRule | "new" | null>(null);
  const rules = ops.rules ?? [];
  return (
    <Panel title={title}>
      <Alert icon={<IconInfoCircle />} color="gray" mb="xs" p="xs">
        <Text size="xs">
          archmox owns only the nft tables <Code>inet archmox</Code> and <Code>bridge archmox</Code>. Its rules can add restrictions on top of ufw,
          Docker and libvirt; they cannot open what those drop. Management access (SSH, 8006, 8007 from management CIDRs) always passes.
          {note ? ` ${note}` : ""}
        </Text>
      </Alert>
      <Tabs defaultValue="rules" keepMounted={false}>
        <Tabs.List>
          <Tabs.Tab value="rules">Rules</Tabs.Tab>
          <Tabs.Tab value="options">Options</Tabs.Tab>
          {ruleset && <Tabs.Tab value="ruleset">Ruleset</Tabs.Tab>}
          {log && <Tabs.Tab value="log">Log</Tabs.Tab>}
        </Tabs.List>
        <Tabs.Panel value="rules" pt="xs">
          <Group justify="flex-end" mb="xs">
            <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setEdit("new")}>
              Add rule
            </Button>
          </Group>
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>#</Table.Th>
                <Table.Th>On</Table.Th>
                <Table.Th>Direction</Table.Th>
                <Table.Th>Action</Table.Th>
                <Table.Th>Macro</Table.Th>
                <Table.Th>Source</Table.Th>
                <Table.Th>Dest</Table.Th>
                <Table.Th>Proto</Table.Th>
                <Table.Th>Port</Table.Th>
                <Table.Th>Comment</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {rules.length === 0 && <EmptyRow cols={11} text={ops.loading ? "Loading…" : "No rules"} />}
              {rules.map((r, i) => {
                const pos = r.pos ?? i;
                return (
                  <Table.Tr key={pos} style={{ opacity: r.enable === false ? 0.5 : 1 }}>
                    <Table.Td>{pos}</Table.Td>
                    <Table.Td>
                      <Switch size="xs" checked={r.enable !== false} onChange={(e) => ops.updateRule(pos, { ...r, enable: e.currentTarget.checked })} aria-label="enable" />
                    </Table.Td>
                    <Table.Td>{r.type}</Table.Td>
                    <Table.Td>
                      <Badge color={r.action === "ACCEPT" ? "teal" : r.action === "DROP" ? "red" : "orange"} variant="light">
                        {r.action}
                      </Badge>
                    </Table.Td>
                    <Table.Td>{r.macro}</Table.Td>
                    <Table.Td>{r.source}</Table.Td>
                    <Table.Td>{r.dest}</Table.Td>
                    <Table.Td>{r.proto}</Table.Td>
                    <Table.Td>{r.dport}</Table.Td>
                    <Table.Td>{r.comment}</Table.Td>
                    <Table.Td>
                      <Group gap={2} wrap="nowrap" justify="flex-end">
                        <ActionIcon variant="subtle" size="sm" disabled={pos === 0} onClick={() => ops.updateRule(pos, { ...r, moveto: pos - 1 })} aria-label="Move up">
                          <IconArrowUp size={14} />
                        </ActionIcon>
                        <ActionIcon variant="subtle" size="sm" disabled={pos === rules.length - 1} onClick={() => ops.updateRule(pos, { ...r, moveto: pos + 1 })} aria-label="Move down">
                          <IconArrowDown size={14} />
                        </ActionIcon>
                        <Button size="xs" variant="default" onClick={() => setEdit(r)}>
                          Edit
                        </Button>
                        <ConfirmButton title="Delete rule" message={`Delete rule #${pos}?`} onConfirm={() => ops.deleteRule(pos)}>
                          Delete
                        </ConfirmButton>
                      </Group>
                    </Table.Td>
                  </Table.Tr>
                );
              })}
            </Table.Tbody>
          </Table>
        </Tabs.Panel>
        <Tabs.Panel value="options" pt="xs">
          {ops.options && <OptionsForm key={ops.options.digest} initial={ops.options} onSave={ops.saveOptions} />}
        </Tabs.Panel>
        {ruleset && (
          <Tabs.Panel value="ruleset" pt="xs">
            {ruleset}
          </Tabs.Panel>
        )}
        {log && (
          <Tabs.Panel value="log" pt="xs">
            {log}
          </Tabs.Panel>
        )}
      </Tabs>
      {edit && (
        <RuleDialog
          rule={edit === "new" ? undefined : edit}
          onClose={() => setEdit(null)}
          onSave={(r) => {
            if (edit === "new") ops.addRule(r);
            else ops.updateRule(edit.pos ?? 0, r);
            setEdit(null);
          }}
        />
      )}
    </Panel>
  );
}

function OptionsForm({ initial, onSave }: { initial: FirewallOptions; onSave: (o: FirewallOptions) => void }) {
  const [v, setV] = useState(initial);
  const pol = ["ACCEPT", "DROP", "REJECT"];
  return (
    <Stack maw={420}>
      <Switch label="Firewall enabled" checked={!!v.enable} onChange={(e) => setV({ ...v, enable: e.currentTarget.checked })} />
      <Select label="Input policy" data={pol} value={v.policy_in ?? "DROP"} onChange={(x) => setV({ ...v, policy_in: x as FirewallOptions["policy_in"] })} />
      <Select label="Output policy" data={pol} value={v.policy_out ?? "ACCEPT"} onChange={(x) => setV({ ...v, policy_out: x as FirewallOptions["policy_out"] })} />
      <Group>
        <Button onClick={() => onSave(v)}>Save</Button>
      </Group>
    </Stack>
  );
}

export function RuleDialog({ rule, onClose, onSave, noGroups }: { rule?: FirewallRule; onClose: () => void; onSave: (r: FirewallRule) => void; noGroups?: boolean }) {
  const [v, setV] = useState<FirewallRule>(rule ?? { type: "in", action: "ACCEPT", enable: true });
  const macros = $api.useQuery("get", "/cluster/firewall/macros", {}, { staleTime: Infinity });
  const groups = $api.useQuery("get", "/cluster/firewall/groups", {}, { enabled: !noGroups });
  const set = (k: keyof FirewallRule) => (e: React.ChangeEvent<HTMLInputElement>) => setV({ ...v, [k]: e.currentTarget.value || undefined });
  return (
    <Modal opened onClose={onClose} title={rule ? `Edit rule #${rule.pos}` : "Add rule"} size="lg">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          const { pos: _p, ...body } = v;
          onSave(body);
        }}
      >
        <Stack>
          <SimpleGrid cols={2}>
            <Select
              label="Direction"
              data={noGroups ? ["in", "out"] : ["in", "out", "group"]}
              value={v.type}
              onChange={(x) => setV({ ...v, type: (x ?? "in") as FirewallRule["type"], action: x === "group" ? (groups.data?.[0]?.group ?? "") : v.type === "group" ? "ACCEPT" : v.action })}
            />
            {v.type === "group" ? (
              <Select label="Security group" required searchable data={(groups.data ?? []).map((g) => g.group)} value={v.action || null} onChange={(x) => setV({ ...v, action: x ?? "" })} />
            ) : (
              <Select label="Action" data={["ACCEPT", "DROP", "REJECT"]} value={v.action} onChange={(x) => setV({ ...v, action: x ?? "ACCEPT" })} />
            )}
            <Select
              label="Macro"
              clearable
              searchable
              data={(macros.data ?? []).map((m) => ({ value: m.macro ?? "", label: `${m.macro} (${m.descr})` }))}
              value={v.macro ?? null}
              onChange={(x) => setV({ ...v, macro: x ?? undefined })}
            />
            <Select label="Protocol" clearable data={["tcp", "udp", "icmp", "icmpv6"]} value={v.proto ?? null} onChange={(x) => setV({ ...v, proto: x ?? undefined })} disabled={!!v.macro} />
            <TextInput label="Source" value={v.source ?? ""} onChange={set("source")} placeholder="CIDR, IP or alias" />
            <TextInput label="Destination" value={v.dest ?? ""} onChange={set("dest")} />
            <TextInput label="Dest. port" value={v.dport ?? ""} onChange={set("dport")} disabled={!!v.macro} />
            <TextInput label="Source port" value={v.sport ?? ""} onChange={set("sport")} disabled={!!v.macro} />
            <TextInput label="Interface" value={v.iface ?? ""} onChange={set("iface")} placeholder="net0" />
            <Select
              label="Log level"
              data={["nolog", "emerg", "alert", "crit", "err", "warning", "notice", "info", "debug"]}
              value={v.log ?? "nolog"}
              onChange={(x) => setV({ ...v, log: (x ?? "nolog") as FirewallRule["log"] })}
            />
          </SimpleGrid>
          <TextInput label="Comment" value={v.comment ?? ""} onChange={set("comment")} />
          <Switch label="Enabled" checked={v.enable !== false} onChange={(e) => setV({ ...v, enable: e.currentTarget.checked })} />
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit">{rule ? "Save" : "Add"}</Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}
