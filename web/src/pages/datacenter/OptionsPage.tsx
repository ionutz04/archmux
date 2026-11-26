// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useEffect, useState } from "react";
import { Button, Group, MultiSelect, NumberInput, PasswordInput, Select, SimpleGrid, Stack, TextInput } from "@mantine/core";
import { notifications } from "@mantine/notifications";
import { $api } from "../../api/client";
import type { ClusterOptions, NotificationTarget } from "../../api/types";
import { Panel, QueryState } from "../../components/common";
import { notifyError, useActionCallbacks } from "../../lib/query";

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
          onChange={(x) => setV({ ...v, next_id: { lower: Number(x), upper: v.next_id?.upper ?? 1000000 } })}
        />
        <NumberInput
          label="Next free VMID: upper bound"
          value={v.next_id?.upper ?? 1000000}
          onChange={(x) => setV({ ...v, next_id: { lower: v.next_id?.lower ?? 100, upper: Number(x) } })}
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
  const test = $api.useMutation("post", "/cluster/notifications/test", {
    onSuccess: (r) =>
      r?.sent
        ? notifications.show({ color: "teal", message: `Test notification sent (${r.type})` })
        : notifications.show({ color: "red", title: "Test notification failed", message: r?.message ?? "not sent", autoClose: 10000 }),
    onError: (err) => notifyError(err),
  });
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
          data={[
            { value: "none", label: "none" },
            { value: "sendmail", label: "e-mail (sendmail)" },
            { value: "webhook", label: "webhook (JSON POST)" },
            { value: "gotify", label: "gotify" },
          ]}
          value={v.type ?? "none"}
          onChange={(x) => setV({ ...v, type: (x ?? "none") as NotificationTarget["type"] })}
        />
        {v.type === "sendmail" && (
          <TextInput label="Mail to" description="needs a local MTA (msmtp-mta, postfix, ...)" value={v.mailto ?? ""} onChange={(e) => setV({ ...v, mailto: e.currentTarget.value })} />
        )}
        {v.type === "webhook" && <TextInput label="Webhook URL" value={v.webhook_url ?? ""} onChange={(e) => setV({ ...v, webhook_url: e.currentTarget.value })} />}
        {v.type === "gotify" && (
          <>
            <TextInput label="Gotify server URL" placeholder="https://gotify.example.org" value={v.gotify_url ?? ""} onChange={(e) => setV({ ...v, gotify_url: e.currentTarget.value })} />
            <PasswordInput label="Application token" value={v.gotify_token ?? ""} onChange={(e) => setV({ ...v, gotify_token: e.currentTarget.value })} />
          </>
        )}
        <MultiSelect
          label="Notify on (matcher)"
          data={["backup-failed", "backup-ok", "updates", "needs-restart", "cluster"]}
          value={v.on ?? []}
          onChange={(x) => setV({ ...v, on: x as NotificationTarget["on"] })}
        />
      </SimpleGrid>
      <Group justify="flex-end" mt="sm">
        <Button variant="default" disabled={(v.type ?? "none") === "none"} loading={test.isPending} onClick={() => test.mutate({ body: v })}>
          Send test
        </Button>
        <Button type="submit" loading={save.isPending}>
          Save
        </Button>
      </Group>
    </form>
  );
}
