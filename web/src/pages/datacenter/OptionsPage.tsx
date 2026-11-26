// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useEffect, useState } from "react";
import { Button, Group, MultiSelect, NumberInput, Select, SimpleGrid, Stack, TextInput } from "@mantine/core";
import { $api } from "../../api/client";
import type { ClusterOptions, NotificationTarget } from "../../api/types";
import { Panel, QueryState } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";

export default function OptionsPage() {
  const opts = $api.useQuery("get", "/cluster/options");
  const notif = $api.useQuery("get", "/cluster/notifications", {}, { retry: false });
  return (
    <Stack gap="xs">
      <Panel title="Datacenter options">
        <QueryState q={opts}>{() => <OptionsForm initial={opts.data!} />}</QueryState>
      </Panel>
      <Panel title="Notifications">
        <QueryState q={notif}>{() => <NotificationsForm initial={notif.data!} />}</QueryState>
      </Panel>
    </Stack>
  );
}

function OptionsForm({ initial }: { initial: ClusterOptions }) {
  const [v, setV] = useState<ClusterOptions>(initial);
  useEffect(() => setV(initial), [initial]);
  const save = $api.useMutation("put", "/cluster/options", useActionCallbacks({ invalidate: ["/cluster/options"], success: "Options saved" }));
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        save.mutate({ body: v });
      }}
    >
      <SimpleGrid cols={{ base: 1, md: 2 }}>
        <Select
          label="Default console"
          data={[
            { value: "novnc", label: "noVNC (graphical)" },
            { value: "xtermjs", label: "xterm.js (serial)" },
          ]}
          value={v.console ?? "novnc"}
          onChange={(x) => setV({ ...v, console: (x ?? "novnc") as ClusterOptions["console"] })}
        />
        <TextInput label="Keyboard layout (VNC)" value={v.keyboard ?? ""} onChange={(e) => setV({ ...v, keyboard: e.currentTarget.value })} placeholder="en-us" />
        <TextInput label="MAC address prefix" value={v.mac_prefix ?? ""} onChange={(e) => setV({ ...v, mac_prefix: e.currentTarget.value })} placeholder="52:54:00" />
        <TextInput label="Email from" value={v.email_from ?? ""} onChange={(e) => setV({ ...v, email_from: e.currentTarget.value })} />
        <NumberInput
          label="Next free VMID: lower bound"
          value={v.next_id?.lower ?? 100}
          min={100}
          onChange={(x) => setV({ ...v, next_id: { ...v.next_id, lower: Number(x) } })}
        />
        <NumberInput
          label="Next free VMID: upper bound"
          value={v.next_id?.upper ?? 1000000}
          onChange={(x) => setV({ ...v, next_id: { ...v.next_id, upper: Number(x) } })}
        />
      </SimpleGrid>
      <Group justify="flex-end" mt="sm">
        <Button variant="default" onClick={() => setV(initial)}>
          Reset
        </Button>
        <Button type="submit" loading={save.isPending}>
          Save
        </Button>
      </Group>
    </form>
  );
}

function NotificationsForm({ initial }: { initial: NotificationTarget }) {
  const [v, setV] = useState<NotificationTarget>(initial);
  useEffect(() => setV(initial), [initial]);
  const save = $api.useMutation("put", "/cluster/notifications", useActionCallbacks({ invalidate: ["/cluster/notifications"], success: "Notifications saved" }));
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        save.mutate({ body: v });
      }}
    >
      <SimpleGrid cols={{ base: 1, md: 2 }}>
        <Select
          label="Target"
          data={["none", "sendmail", "webhook"]}
          value={v.type ?? "none"}
          onChange={(x) => setV({ ...v, type: (x ?? "none") as NotificationTarget["type"] })}
        />
        {v.type === "sendmail" && <TextInput label="Mail to" value={v.mailto ?? ""} onChange={(e) => setV({ ...v, mailto: e.currentTarget.value })} />}
        {v.type === "webhook" && <TextInput label="Webhook URL" value={v.webhook_url ?? ""} onChange={(e) => setV({ ...v, webhook_url: e.currentTarget.value })} />}
        <MultiSelect
          label="Notify on"
          data={["backup-failed", "backup-ok", "updates", "needs-restart", "cluster"]}
          value={v.on ?? []}
          onChange={(x) => setV({ ...v, on: x as NotificationTarget["on"] })}
        />
      </SimpleGrid>
      <Group justify="flex-end" mt="sm">
        <Button type="submit" loading={save.isPending}>
          Save
        </Button>
      </Group>
    </form>
  );
}
