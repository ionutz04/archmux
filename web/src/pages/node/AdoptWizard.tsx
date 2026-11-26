// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Adopt existing libvirt VMs and networks in place (ARCHITECTURE §15):
// scan (read-only) → plan (dry run) → adopt (task; backup first).
import { useState } from "react";
import { Alert, Badge, Button, Code, Group, List, Modal, NumberInput, Stack, Stepper, Switch, Table, Text } from "@mantine/core";
import { IconRefresh, IconTransfer } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { AdoptCandidate, AdoptRequest } from "../../api/types";
import { EmptyRow, Panel, QueryState } from "../../components/common";
import { formatDate } from "../../lib/format";
import { errorMessage, notifyError, useActionCallbacks } from "../../lib/query";
import { ChecksTable } from "./NodeView";

const SEV: Record<string, string> = { info: "blue", warning: "yellow", blocker: "red" };

export function IssueList({ issues }: { issues: AdoptCandidate["issues"] }) {
  if (!issues?.length) return <Text size="xs" c="dimmed">no issues</Text>;
  return (
    <Stack gap={2}>
      {issues.map((i, n) => (
        <Group key={n} gap={4} wrap="nowrap" align="flex-start">
          <Badge size="xs" color={SEV[i.severity ?? "info"]} variant="light">
            {i.severity}
          </Badge>
          <Text size="xs">{i.message}</Text>
        </Group>
      ))}
    </Stack>
  );
}

export default function AdoptWizard({ node }: { node: string }) {
  const scan = $api.useQuery("get", "/nodes/{node}/adopt/scan", { params: { path: { node } } });
  const backups = $api.useQuery("get", "/nodes/{node}/adopt/backups", { params: { path: { node } } });
  const [sel, setSel] = useState<AdoptCandidate | null>(null);
  const release = $api.useMutation("post", "/nodes/{node}/adopt/release", useActionCallbacks({ invalidate: ["/nodes/{node}/adopt", "/nodes/{node}/network", "/nodes/{node}/qemu"] }));
  const cands = scan.data?.candidates ?? [];
  return (
    <Stack gap="xs">
      <Alert color="blue" icon={<IconTransfer />} title="Adopt existing libvirt guests and networks">
        Adoption takes over a libvirt domain or network <b>in place</b>: no disk copy, no restart, no device change. A backup of every XML definition is written first; the
        only libvirt write is an archmox metadata element. Release undoes it and leaves the domain untouched.
      </Alert>
      <Panel
        title="libvirt objects"
        actions={
          <Button size="xs" variant="default" leftSection={<IconRefresh size={14} />} loading={scan.isFetching} onClick={() => scan.refetch()}>
            Rescan
          </Button>
        }
      >
        <QueryState q={scan}>
          {() => (
            <Table fz="sm" highlightOnHover>
              <Table.Thead>
                <Table.Tr>
                  <Table.Th>Kind</Table.Th>
                  <Table.Th>Name</Table.Th>
                  <Table.Th>State</Table.Th>
                  <Table.Th>archmox</Table.Th>
                  <Table.Th>Disks</Table.Th>
                  <Table.Th>Findings</Table.Th>
                  <Table.Th />
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {cands.length === 0 && <EmptyRow cols={7} text="No libvirt domains or networks found." />}
                {cands.map((c) => {
                  const blocked = c.issues?.some((i) => i.severity === "blocker");
                  return (
                    <Table.Tr key={`${c.kind}/${c.name}`} data-testid={`adopt-${c.name}`}>
                      <Table.Td>{c.kind === "vm" ? "VM" : c.kind}</Table.Td>
                      <Table.Td>
                        <Text size="sm" fw={500}>
                          {c.name}
                        </Text>
                        {c.uuid && (
                          <Text size="xs" c="dimmed" ff="monospace">
                            {c.uuid}
                          </Text>
                        )}
                      </Table.Td>
                      <Table.Td>{c.state}</Table.Td>
                      <Table.Td>{c.managed ? <Badge color="grape" variant="light">adopted{c.vmid ? ` as ${c.vmid}` : ""}</Badge> : <Badge color="gray" variant="light">unmanaged</Badge>}</Table.Td>
                      <Table.Td>
                        {(c.disks ?? []).map((d) => (
                          <Text key={d.target} size="xs" ff="monospace">
                            {d.target} → {d.slot}: {d.volid ?? d.path}
                          </Text>
                        ))}
                      </Table.Td>
                      <Table.Td>
                        <IssueList issues={c.issues} />
                      </Table.Td>
                      <Table.Td>
                        {c.managed ? (
                          <Button
                            size="xs"
                            variant="default"
                            onClick={() => release.mutate({ params: { path: { node } }, body: c.kind === "vm" ? { vmid: c.vmid } : { network: c.name } })}
                          >
                            Release
                          </Button>
                        ) : (
                          <Button size="xs" disabled={blocked || c.kind === "storage"} onClick={() => setSel(c)}>
                            Adopt…
                          </Button>
                        )}
                      </Table.Td>
                    </Table.Tr>
                  );
                })}
              </Table.Tbody>
            </Table>
          )}
        </QueryState>
      </Panel>
      <Panel title="Host coexistence checks">
        <ChecksTable checks={scan.data?.host_checks} />
      </Panel>
      <Panel title="XML backups">
        <Table fz="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Directory</Table.Th>
              <Table.Th>Time</Table.Th>
              <Table.Th>Files</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {(backups.data ?? []).length === 0 && <EmptyRow cols={3} text="No adoption backups yet." />}
            {(backups.data ?? []).map((b) => (
              <Table.Tr key={b.dir}>
                <Table.Td>
                  <Text size="xs" ff="monospace">
                    {b.dir}
                  </Text>
                </Table.Td>
                <Table.Td>{formatDate(b.time)}</Table.Td>
                <Table.Td>
                  <Text size="xs">{(b.files ?? []).join(", ")}</Text>
                </Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
        <Text size="xs" c="dimmed" mt="xs">
          Full rollback of a domain: <Code>virsh define &lt;dir&gt;/domain-&lt;name&gt;.inactive.xml</Code>
        </Text>
      </Panel>
      {sel && <AdoptDialog node={node} cand={sel} onClose={() => setSel(null)} />}
    </Stack>
  );
}

function AdoptDialog({ node, cand, onClose }: { node: string; cand: AdoptCandidate; onClose: () => void }) {
  const next = $api.useQuery("get", "/cluster/nextid", {}, { enabled: cand.kind === "vm" });
  const [vmid, setVmid] = useState<number | string>("");
  const [createStorage, setCreateStorage] = useState(true);
  const [handover, setHandover] = useState(false);
  const [plan, setPlan] = useState<AdoptCandidate | null>(null);
  const [step, setStep] = useState(0);
  const dry = $api.useMutation("post", "/nodes/{node}/adopt");
  const run = $api.useMutation("post", "/nodes/{node}/adopt", useActionCallbacks({ invalidate: ["/nodes/{node}/adopt", "/nodes/{node}/qemu", "/nodes/{node}/network"], openTask: true, onDone: onClose }));
  const req = (dry_run: boolean): AdoptRequest => ({
    kind: cand.kind === "network" ? "network" : "vm",
    name: cand.name ?? "",
    vmid: cand.kind === "vm" ? Number(vmid || next.data?.vmid) || undefined : undefined,
    dry_run,
    create_storage: createStorage,
    handover_autostart: handover,
  });
  const doPlan = () =>
    dry.mutate(
      { params: { path: { node } }, body: req(true) },
      {
        onSuccess: (d) => {
          setPlan((d as AdoptCandidate) ?? null);
          setStep(1);
        },
        onError: (e) => notifyError(e, "Plan failed"),
      },
    );
  const blockers = plan?.issues?.filter((i) => i.severity === "blocker") ?? [];
  return (
    <Modal opened onClose={onClose} title={`Adopt ${cand.kind} ${cand.name}`} size="xl">
      <Stepper active={step} size="xs">
        <Stepper.Step label="Options">
          <Stack mt="sm">
            {cand.kind === "vm" && (
              <>
                <NumberInput label="VMID" min={100} value={vmid === "" ? (next.data?.vmid ?? "") : vmid} onChange={setVmid} description="ubuntu2204 is planned as 100" />
                <Switch label="Create a storage for disk directories that are not in any storage" checked={createStorage} onChange={(e) => setCreateStorage(e.currentTarget.checked)} />
                <Switch
                  label="Hand over start-on-boot to archmox (disables libvirt autostart)"
                  checked={handover}
                  onChange={(e) => setHandover(e.currentTarget.checked)}
                  description="Default off: libvirt autostart stays as it is"
                />
              </>
            )}
            <Group justify="flex-end">
              <Button onClick={doPlan} loading={dry.isPending}>
                Plan (dry run)
              </Button>
            </Group>
          </Stack>
        </Stepper.Step>
        <Stepper.Step label="Plan">
          <Stack mt="sm">
            {dry.error && <Alert color="red">{errorMessage(dry.error)}</Alert>}
            {plan && (
              <>
                <Text size="sm">
                  {plan.kind === "vm" ? (
                    <>
                      Domain <b>{plan.name}</b> becomes VM <b>{plan.vmid}</b>. It keeps running; no device changes.
                    </>
                  ) : (
                    <>
                      Network <b>{plan.name}</b> is registered as a libvirt network. Nothing changes in libvirt.
                    </>
                  )}
                </Text>
                {(plan.disks ?? []).length > 0 && (
                  <Table fz="sm">
                    <Table.Thead>
                      <Table.Tr>
                        <Table.Th>Target</Table.Th>
                        <Table.Th>Path</Table.Th>
                        <Table.Th>Slot</Table.Th>
                        <Table.Th>Volume</Table.Th>
                      </Table.Tr>
                    </Table.Thead>
                    <Table.Tbody>
                      {(plan.disks ?? []).map((d) => (
                        <Table.Tr key={d.target}>
                          <Table.Td>{d.target}</Table.Td>
                          <Table.Td>
                            <Text size="xs" ff="monospace">
                              {d.path}
                            </Text>
                          </Table.Td>
                          <Table.Td>{d.slot}</Table.Td>
                          <Table.Td>{d.volid}</Table.Td>
                        </Table.Tr>
                      ))}
                    </Table.Tbody>
                  </Table>
                )}
                {(plan.nets ?? []).map((n) => (
                  <Text key={n.slot} size="xs" ff="monospace">
                    {n.slot}: {n.mac} on {n.source} → network {n.network || "-"}
                  </Text>
                ))}
                {(plan.create_storages?.length ?? 0) + (plan.register_networks?.length ?? 0) > 0 && (
                  <Text size="sm">
                    {plan.create_storages?.length ? <>Creates storage {plan.create_storages.join(", ")}. </> : null}
                    {plan.register_networks?.length ? <>Registers libvirt network {plan.register_networks.join(", ")}. </> : null}
                    Release removes them again.
                  </Text>
                )}
                <IssueList issues={plan.issues} />
                <Text size="sm" fw={600}>
                  Steps
                </Text>
                <List size="sm">
                  <List.Item>Back up all libvirt XML definitions (the task fails if this fails)</List.Item>
                  {plan.kind === "vm" && <List.Item>Store config and base XML; reserve the VMID with lock "adopt"</List.Item>}
                  {plan.kind === "vm" && <List.Item>Tag the domain with archmox metadata (the only libvirt write)</List.Item>}
                  <List.Item>Release the lock and show the guest as adopted</List.Item>
                </List>
              </>
            )}
            <Group justify="space-between">
              <Button variant="default" onClick={() => setStep(0)}>
                Back
              </Button>
              <Button color="grape" disabled={!plan || blockers.length > 0} loading={run.isPending} onClick={() => run.mutate({ params: { path: { node } }, body: req(false) })}>
                Adopt
              </Button>
            </Group>
          </Stack>
        </Stepper.Step>
      </Stepper>
    </Modal>
  );
}
