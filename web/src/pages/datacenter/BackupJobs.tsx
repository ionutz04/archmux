// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useEffect, useState } from "react";
import { Badge, Button, Group, Modal, MultiSelect, NumberInput, Select, SimpleGrid, Stack, Switch, Table, Text, TextInput } from "@mantine/core";
import { IconPlayerPlay, IconPlus } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { BackupJob } from "../../api/types";
import { ConfirmButton, EmptyRow, ManagedBy, Panel, QueryState } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";
import { useStorageOptions, useGuestOptions } from "../../lib/options";

export default function BackupJobs() {
  const jobs = $api.useQuery("get", "/cluster/backup");
  const [edit, setEdit] = useState<BackupJob | "new" | null>(null);
  const del = $api.useMutation("delete", "/cluster/backup/{id}", useActionCallbacks({ invalidate: ["/cluster/backup"], success: "Job deleted" }));
  const run = $api.useMutation("post", "/cluster/backup/{id}/run", useActionCallbacks({}));
  return (
    <Panel
      title="Backup jobs"
      actions={
        <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setEdit("new")}>
          Add
        </Button>
      }
    >
      <QueryState q={jobs}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>ID</Table.Th>
                <Table.Th>Enabled</Table.Th>
                <Table.Th>Schedule</Table.Th>
                <Table.Th>Storage</Table.Th>
                <Table.Th>Selection</Table.Th>
                <Table.Th>Mode</Table.Th>
                <Table.Th>Retention</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(jobs.data ?? []).length === 0 && <EmptyRow cols={8} />}
              {(jobs.data ?? []).map((j) => (
                <Table.Tr key={j.id}>
                  <Table.Td>
                    {j.id} <ManagedBy by={j.managed_by} />
                  </Table.Td>
                  <Table.Td>
                    <Badge color={j.enabled === false ? "gray" : "teal"} variant="light">
                      {j.enabled === false ? "no" : "yes"}
                    </Badge>
                  </Table.Td>
                  <Table.Td>
                    <Text ff="monospace" size="xs">
                      {j.schedule}
                    </Text>
                  </Table.Td>
                  <Table.Td>{j.storage}</Table.Td>
                  <Table.Td>{j.all ? `all${j.exclude?.length ? ` except ${j.exclude.join(",")}` : ""}` : (j.vmids ?? []).join(", ")}</Table.Td>
                  <Table.Td>
                    {j.mode ?? "snapshot"} / {j.compress ?? "zstd"}
                  </Table.Td>
                  <Table.Td>
                    <Text size="xs">
                      {Object.entries(j.retention ?? {})
                        .map(([k, v]) => `${k.replace("keep_", "")}=${v}`)
                        .join(" ")}
                    </Text>
                  </Table.Td>
                  <Table.Td>
                    <Group gap={4} justify="flex-end" wrap="nowrap">
                      <Button size="xs" variant="default" leftSection={<IconPlayerPlay size={14} />} onClick={() => run.mutate({ params: { path: { id: j.id } } })}>
                        Run now
                      </Button>
                      <Button size="xs" variant="default" onClick={() => setEdit(j)}>
                        Edit
                      </Button>
                      <ConfirmButton title="Delete backup job" message={`Delete job ${j.id}?`} onConfirm={() => del.mutate({ params: { path: { id: j.id } } })}>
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
      {edit && <JobDialog job={edit === "new" ? undefined : edit} onClose={() => setEdit(null)} />}
    </Panel>
  );
}

function JobDialog({ job, onClose }: { job?: BackupJob; onClose: () => void }) {
  const [v, setV] = useState<BackupJob>(job ?? { id: "", schedule: "*-*-* 02:00", storage: "", enabled: true, all: true, mode: "snapshot", compress: "zstd", retention: { keep_daily: 7 } });
  const fresh = $api.useQuery("get", "/cluster/backup/{id}", { params: { path: { id: job?.id ?? "" } } }, { enabled: !!job });
  useEffect(() => {
    if (fresh.data?.id) setV(fresh.data);
  }, [fresh.data]);
  const storages = useStorageOptions("backup");
  const guests = useGuestOptions();
  const cb = useActionCallbacks({ invalidate: ["/cluster/backup"], success: "Backup job saved", onDone: onClose });
  const create = $api.useMutation("post", "/cluster/backup", cb);
  const update = $api.useMutation("put", "/cluster/backup/{id}", cb);
  const keep = (k: keyof NonNullable<BackupJob["retention"]>) => (
    <NumberInput
      key={k}
      label={k.replace("keep_", "Keep ")}
      min={0}
      value={v.retention?.[k] ?? ""}
      onChange={(x) => setV({ ...v, retention: { ...v.retention, [k]: x === "" ? undefined : Number(x) } })}
    />
  );
  return (
    <Modal opened onClose={onClose} title={job ? `Edit backup job ${job.id}` : "Create backup job"} size="lg">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (job) update.mutate({ params: { path: { id: job.id } }, body: v });
          else create.mutate({ body: v });
        }}
      >
        <Stack>
          <SimpleGrid cols={2}>
            <TextInput label="ID" required disabled={!!job} value={v.id} onChange={(e) => setV({ ...v, id: e.currentTarget.value })} />
            <TextInput
              label="Schedule (systemd calendar)"
              required
              value={v.schedule}
              onChange={(e) => setV({ ...v, schedule: e.currentTarget.value })}
              description="e.g. *-*-* 02:00, Sat 03:30, daily"
            />
            <Select label="Storage" required data={storages} value={v.storage || null} onChange={(x) => setV({ ...v, storage: x ?? "" })} />
            <Switch mt="lg" label="Enabled" checked={v.enabled !== false} onChange={(e) => setV({ ...v, enabled: e.currentTarget.checked })} />
            <Select label="Mode" data={["snapshot", "suspend", "stop"]} value={v.mode ?? "snapshot"} onChange={(x) => setV({ ...v, mode: (x ?? "snapshot") as BackupJob["mode"] })} />
            <Select label="Compression" data={["zstd", "gzip", "lzo", "none"]} value={v.compress ?? "zstd"} onChange={(x) => setV({ ...v, compress: (x ?? "zstd") as BackupJob["compress"] })} />
          </SimpleGrid>
          <Switch label="All guests" checked={!!v.all} onChange={(e) => setV({ ...v, all: e.currentTarget.checked })} />
          {v.all ? (
            <MultiSelect label="Exclude" data={guests} value={(v.exclude ?? []).map(String)} onChange={(x) => setV({ ...v, exclude: x.map(Number) })} searchable />
          ) : (
            <MultiSelect label="Guests" data={guests} value={(v.vmids ?? []).map(String)} onChange={(x) => setV({ ...v, vmids: x.map(Number) })} searchable />
          )}
          <Text size="sm" fw={600}>
            Retention
          </Text>
          <SimpleGrid cols={3}>{(["keep_last", "keep_hourly", "keep_daily", "keep_weekly", "keep_monthly", "keep_yearly"] as const).map(keep)}</SimpleGrid>
          <TextInput label="Notes template" value={v.notes_template ?? ""} onChange={(e) => setV({ ...v, notes_template: e.currentTarget.value })} placeholder="{{guestname}}" />
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={create.isPending || update.isPending}>
              {job ? "Save" : "Create"}
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}
