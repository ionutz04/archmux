// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Alert, Badge, Button, Checkbox, Code, Group, Menu, Stack, Switch, Table, Text, Tooltip } from "@mantine/core";
import { IconCheck, IconChevronDown, IconInfoCircle, IconRefresh, IconUserCheck, IconX } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { PendingNode } from "../../api/types";
import { ConfirmButton, EmptyRow, InfoTable, Panel, QueryState } from "../../components/common";
import { TaskTable } from "../../components/tasks/TaskTable";
import { formatDate } from "../../lib/format";
import { useActionCallbacks } from "../../lib/query";

const STATE_COLOR: Record<string, string> = {
  pending: "orange",
  joining: "blue",
  rejected: "gray",
  incompatible: "red",
  await_consent: "yellow",
};

const STATE_HELP: Record<string, string> = {
  pending: "Seen on the tailnet; waiting for an administrator.",
  joining: "Accepted; the join handshake is running.",
  rejected: "Rejected by an administrator. Un-reject to see it as pending again.",
  incompatible: "Cannot join: protocol mismatch, name clash or VMID conflict.",
  await_consent: "The candidate asks for local approval: accept the invitation on that node.",
};

export function PendingStateBadge({ p }: { p: PendingNode }) {
  return (
    <Tooltip label={p.reason || STATE_HELP[p.state ?? ""] || p.state} multiline w={260}>
      <Badge color={STATE_COLOR[p.state ?? ""] ?? "gray"} variant="light">
        {p.state?.replace("_", " ")}
      </Badge>
    </Tooltip>
  );
}

function policyText(aa?: string) {
  if (!aa || aa === "none") return "off: every new node needs a click on Accept";
  if (aa === "all") return "all: every discovered compatible node joins automatically";
  return `nodes tagged ${aa} join automatically`;
}

export default function ClusterPage() {
  const status = $api.useQuery("get", "/cluster/status", {}, { refetchInterval: 15_000 });
  const [showRejected, setShowRejected] = useState(false);
  const pending = $api.useQuery("get", "/cluster/pending", { params: { query: { all: showRejected } } }, { refetchInterval: 10_000 });
  const invitations = $api.useQuery("get", "/cluster/invitations", {}, { refetchInterval: 15_000 });
  const members = $api.useQuery("get", "/cluster/nodes", {}, { refetchInterval: 15_000 });
  const tasks = $api.useQuery("get", "/cluster/tasks", {}, { refetchInterval: 10_000 });
  const inv = ["/cluster/pending", "/cluster/status", "/cluster/nodes", "/cluster/invitations"];
  const accept = $api.useMutation("post", "/cluster/pending/{id}/accept", useActionCallbacks({ invalidate: inv }));
  const reject = $api.useMutation("post", "/cluster/pending/{id}/reject", useActionCallbacks({ invalidate: inv, success: "Node rejected" }));
  const unreject = $api.useMutation("delete", "/cluster/pending/{id}/reject", useActionCallbacks({ invalidate: inv, success: "Rejection removed" }));
  const scan = $api.useMutation("post", "/cluster/discovery/scan", useActionCallbacks({ invalidate: ["/cluster/pending"], success: "Discovery round finished" }));
  const remove = $api.useMutation("delete", "/cluster/nodes/{node}", useActionCallbacks({ invalidate: inv }));
  const respond = $api.useMutation("post", "/cluster/invitations/{id}/{decision}", useActionCallbacks({ invalidate: inv, success: "Invitation declined" }));
  const [force, setForce] = useState(false);

  const s = status.data;
  const policy = s?.policy;
  const joining = (pending.data ?? []).filter((p) => p.state === "joining");
  const joinTasks = (tasks.data ?? []).filter((t) => t.type === "clusterjoin" || t.type === "clusterremove");

  return (
    <Stack gap="xs">
      <Panel title="Cluster status">
        <QueryState q={status}>
          {() => (
            <>
              {s?.mode !== "cluster" && (
                <Alert icon={<IconInfoCircle />} color="blue" mb="xs">
                  This node is a working single-node cluster. Other nodes running archmox on your tailnet with a discovery tag (
                  {(policy?.discovery_tags ?? ["tag:archmox"]).join(", ")}) appear under <b>Pending nodes</b>; one click on Accept joins
                  them. No fingerprints to copy, no join commands.
                </Alert>
              )}
              <InfoTable
                rows={[
                  ["Name", s?.name],
                  ["Mode", s?.mode === "cluster" ? "cluster" : "single node"],
                  ["Cluster ID", <Code>{s?.cluster_id}</Code>],
                  ["Quorum", <Badge color={s?.quorate ? "teal" : "red"} variant="light">{s?.quorate ? "quorate" : "no quorum (writes refused)"}</Badge>],
                  ["Leader", s?.leader],
                ]}
              />
            </>
          )}
        </QueryState>
      </Panel>

      <Panel title="Join policy" actions={<Text size="xs" c="dimmed">set in /etc/archmox/archmox.yaml (cluster.*)</Text>}>
        {policy ? (
          <InfoTable
            rows={[
              ["Auto-accept (cluster.auto_accept)", <Group gap={6}><Badge variant="light" color={policy.auto_accept && policy.auto_accept !== "none" ? "orange" : "gray"}>{policy.auto_accept || "none"}</Badge><Text size="xs" c="dimmed">{policyText(policy.auto_accept)}</Text></Group>],
              ["Incoming invitations (cluster.join.accept_invitations)", <Code>{policy.accept_invitations || "fresh"}</Code>],
              ["Discovery", policy.discovery_enabled ? `on, every ${policy.discovery_interval ?? "30s"}, tags ${(policy.discovery_tags ?? []).join(", ")}` : "off"],
              ["Max voters", policy.max_voters ?? 5],
            ]}
          />
        ) : (
          <Text size="sm" c="dimmed">
            The daemon does not report its join policy (cluster.auto_accept, cluster.join.accept_invitations). Defaults: no auto-accept;
            accept invitations only while fresh.
          </Text>
        )}
      </Panel>

      <Panel
        title="Pending nodes"
        actions={
          <>
            <Switch size="xs" label="Show rejected" checked={showRejected} onChange={(e) => setShowRejected(e.currentTarget.checked)} />
            <Button size="xs" variant="default" leftSection={<IconRefresh size={14} />} loading={scan.isPending} onClick={() => scan.mutate({})}>
              Scan now
            </Button>
          </>
        }
      >
        <QueryState q={pending}>
          {() => (
            <Table fz="sm" highlightOnHover>
              <Table.Thead>
                <Table.Tr>
                  <Table.Th>Node</Table.Th>
                  <Table.Th>Tailscale</Table.Th>
                  <Table.Th>Tags</Table.Th>
                  <Table.Th>Version</Table.Th>
                  <Table.Th>Guests</Table.Th>
                  <Table.Th>State</Table.Th>
                  <Table.Th>Last seen</Table.Th>
                  <Table.Th />
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {(pending.data ?? []).length === 0 && <EmptyRow cols={8} text="No candidates discovered on the tailnet." />}
                {(pending.data ?? []).map((p) => (
                  <Table.Tr key={p.id} data-testid={`pending-${p.node}`}>
                    <Table.Td>
                      <Text size="sm" fw={600}>
                        {p.node}
                      </Text>
                      <Text size="xs" c="dimmed" ff="monospace" title={p.fingerprint}>
                        {p.id?.slice(0, 8)}
                      </Text>
                    </Table.Td>
                    <Table.Td>
                      <Text size="sm">{p.tailscale_ip}</Text>
                      <Text size="xs" c="dimmed">
                        {p.tailscale_dns}
                      </Text>
                    </Table.Td>
                    <Table.Td>
                      {(p.tags ?? []).map((t) => (
                        <Badge key={t} size="xs" variant="outline" mr={4}>
                          {t}
                        </Badge>
                      ))}
                    </Table.Td>
                    <Table.Td>{p.version}</Table.Td>
                    <Table.Td>
                      {p.guests ?? 0}
                      {p.conflicts?.length ? (
                        <Text size="xs" c="red">
                          VMID conflicts: {p.conflicts.join(", ")}
                        </Text>
                      ) : null}
                    </Table.Td>
                    <Table.Td>
                      <PendingStateBadge p={p} />
                      {p.reason && (
                        <Text size="xs" c="dimmed">
                          {p.reason}
                        </Text>
                      )}
                    </Table.Td>
                    <Table.Td>
                      <Text size="xs">{formatDate(p.last_seen)}</Text>
                    </Table.Td>
                    <Table.Td>
                      <Group gap={4} wrap="nowrap" justify="flex-end">
                        {p.state === "rejected" ? (
                          <Button size="xs" variant="default" onClick={() => unreject.mutate({ params: { path: { id: p.id ?? "" } } })}>
                            Un-reject
                          </Button>
                        ) : (
                          <>
                            <Button.Group>
                              <Button
                                size="xs"
                                color="teal"
                                leftSection={<IconCheck size={14} />}
                                disabled={p.state !== "pending"}
                                loading={accept.isPending && accept.variables?.params.path.id === p.id}
                                onClick={() => accept.mutate({ params: { path: { id: p.id ?? "" } }, body: { role: "auto" } })}
                              >
                                Accept
                              </Button>
                              <Menu position="bottom-end">
                                <Menu.Target>
                                  <Button size="xs" color="teal" px={6} disabled={p.state !== "pending"} aria-label="Accept as">
                                    <IconChevronDown size={14} />
                                  </Button>
                                </Menu.Target>
                                <Menu.Dropdown>
                                  <Menu.Item onClick={() => accept.mutate({ params: { path: { id: p.id ?? "" } }, body: { role: "voter" } })}>Accept as voter</Menu.Item>
                                  <Menu.Item onClick={() => accept.mutate({ params: { path: { id: p.id ?? "" } }, body: { role: "nonvoter" } })}>Accept as non-voter</Menu.Item>
                                </Menu.Dropdown>
                              </Menu>
                            </Button.Group>
                            <Button
                              size="xs"
                              variant="default"
                              color="red"
                              leftSection={<IconX size={14} />}
                              disabled={p.state === "joining"}
                              onClick={() => reject.mutate({ params: { path: { id: p.id ?? "" } } })}
                            >
                              Reject
                            </Button>
                          </>
                        )}
                      </Group>
                    </Table.Td>
                  </Table.Tr>
                ))}
              </Table.Tbody>
            </Table>
          )}
        </QueryState>
      </Panel>

      <Panel title="Join status">
        {joining.length > 0 ? (
          <Alert color="blue" mb="xs" icon={<IconUserCheck />}>
            Joining now: {joining.map((j) => j.node).join(", ")}. The new member catches up via a Raft snapshot; this usually takes a few seconds.
          </Alert>
        ) : (
          <Text size="sm" c="dimmed" mb="xs">
            No join in progress.
          </Text>
        )}
        <TaskTable tasks={joinTasks} compact empty="No join or remove tasks yet." />
      </Panel>

      <Panel title="Members">
        <Table fz="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Node</Table.Th>
              <Table.Th>Tailscale</Table.Th>
              <Table.Th>Role</Table.Th>
              <Table.Th>Online</Table.Th>
              <Table.Th>Version</Table.Th>
              <Table.Th>Fingerprint</Table.Th>
              <Table.Th>Joined</Table.Th>
              <Table.Th />
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {(members.data ?? s?.nodes ?? []).length === 0 && <EmptyRow cols={8} />}
            {(members.data ?? s?.nodes ?? []).map((m) => (
              <Table.Tr key={m.id}>
                <Table.Td>
                  <Group gap={4}>
                    <Text size="sm" fw={600}>
                      {m.node}
                    </Text>
                    {m.leader && <Badge size="xs">leader</Badge>}
                  </Group>
                  <Text size="xs" c="dimmed" ff="monospace">
                    {m.id}
                  </Text>
                </Table.Td>
                <Table.Td>
                  <Text size="sm">{m.tailscale_ip}</Text>
                  <Text size="xs" c="dimmed">
                    {m.tailscale_dns}
                  </Text>
                </Table.Td>
                <Table.Td>{m.role}</Table.Td>
                <Table.Td>
                  <Badge color={m.online ? "teal" : "red"} variant="light">
                    {m.online ? "online" : "offline"}
                  </Badge>
                </Table.Td>
                <Table.Td>{m.version}</Table.Td>
                <Table.Td>
                  <Text size="xs" ff="monospace">
                    {m.fingerprint}
                  </Text>
                </Table.Td>
                <Table.Td>{formatDate(m.joined_at)}</Table.Td>
                <Table.Td>
                  {!m.leader && (
                    <ConfirmButton
                      title={`Remove ${m.node}`}
                      color="red"
                      message={
                        <>
                          Remove <b>{m.node}</b> from the cluster? Its guests must be migrated or deleted first.
                        </>
                      }
                      extra={<Checkbox label="Force (guest index entries become orphaned)" checked={force} onChange={(e) => setForce(e.currentTarget.checked)} />}
                      typeToConfirm={m.node}
                      onConfirm={() => remove.mutate({ params: { path: { node: m.node ?? "" }, query: { force } } })}
                    >
                      Remove
                    </ConfirmButton>
                  )}
                </Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      </Panel>

      <Panel title="Invitations received by this node">
        <Table fz="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Cluster</Table.Th>
              <Table.Th>From</Table.Th>
              <Table.Th>Fingerprint</Table.Th>
              <Table.Th>Expires</Table.Th>
              <Table.Th />
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {(invitations.data ?? []).length === 0 && <EmptyRow cols={5} text="No invitations. They appear when another cluster offers to add this node and local consent is required." />}
            {(invitations.data ?? []).map((i) => (
              <Table.Tr key={i.id}>
                <Table.Td>
                  {i.cluster_name}{" "}
                  <Text span size="xs" c="dimmed" ff="monospace">
                    {i.cluster_id?.slice(0, 8)}
                  </Text>
                </Table.Td>
                <Table.Td>
                  {i.from_node} ({i.from_ip})
                </Table.Td>
                <Table.Td>
                  <Text size="xs" ff="monospace">
                    {i.fingerprint}
                  </Text>
                </Table.Td>
                <Table.Td>{formatDate(i.expires_at)}</Table.Td>
                <Table.Td>
                  <Group gap={4} justify="flex-end">
                    <ConfirmButton
                      color="teal"
                      variant="filled"
                      title="Join cluster"
                      confirmLabel="Join"
                      message={
                        <>
                          Join cluster <b>{i.cluster_name}</b>? This node's users, ACLs and cluster-wide storages are replaced by the cluster's;
                          its guests and networks are kept.
                        </>
                      }
                      onConfirm={() => respond.mutate({ params: { path: { id: i.id ?? "", decision: "accept" } } })}
                    >
                      Accept
                    </ConfirmButton>
                    <Button size="xs" variant="default" onClick={() => respond.mutate({ params: { path: { id: i.id ?? "", decision: "decline" } } })}>
                      Decline
                    </Button>
                  </Group>
                </Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      </Panel>
    </Stack>
  );
}
