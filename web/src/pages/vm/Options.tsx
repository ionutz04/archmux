// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Button, Group, MultiSelect, NumberInput, PasswordInput, Select, SimpleGrid, Stack, Switch, Tabs, TagsInput, Text, Textarea, TextInput } from "@mantine/core";
import { IconRefresh } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { CloudInitConfig, VMConfig } from "../../api/types";
import { Panel, QueryState } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";
import { useVolumes } from "../../lib/options";
import { useConfigUpdate } from "./Hardware";

export const OSTYPES = [
  { value: "l26", label: "Linux 6.x/5.x/4.x/3.x/2.6" },
  { value: "win11", label: "Windows 11/2022/2025" },
  { value: "win10", label: "Windows 10/2016/2019" },
  { value: "other", label: "Other" },
];

export function VMOptions({ node, vmid, cfg }: { node: string; vmid: number; cfg: VMConfig }) {
  const [v, setV] = useState(() => ({
    name: cfg.name ?? "",
    description: cfg.description ?? "",
    tags: cfg.tags ?? [],
    ostype: cfg.ostype ?? "l26",
    onboot: !!cfg.boot?.onboot,
    order: cfg.boot?.order ?? [],
    startup: cfg.boot?.startup ?? {},
    protection: !!cfg.protection,
    agent: !!cfg.agent?.enabled,
    fstrim: !!cfg.agent?.fstrim_cloned_disks,
  }));
  const put = useConfigUpdate(node, vmid);
  const bootable = [...Object.keys(cfg.disks ?? {}).filter((k) => !k.startsWith("unused")), ...Object.keys(cfg.nets ?? {})];
  return (
    <Panel title="Options">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          put.mutate({
            params: { path: { node, vmid } },
            body: {
              name: v.name,
              description: v.description,
              tags: v.tags,
              ostype: v.ostype as VMConfig["ostype"],
              boot: { onboot: v.onboot, order: v.order, startup: v.startup },
              protection: v.protection,
              agent: { enabled: v.agent, fstrim_cloned_disks: v.fstrim },
              digest: cfg.digest,
            },
          });
        }}
      >
        <Stack>
          <SimpleGrid cols={{ base: 1, md: 2 }}>
            <TextInput label="Name" value={v.name} onChange={(e) => setV({ ...v, name: e.currentTarget.value })} />
            <Select label="OS type" data={OSTYPES} value={v.ostype} onChange={(x) => setV({ ...v, ostype: (x ?? "l26") as typeof v.ostype })} />
            <TagsInput label="Tags" value={v.tags} onChange={(x) => setV({ ...v, tags: x })} />
            <MultiSelect label="Boot order" data={[...new Set([...bootable, ...v.order])]} value={v.order} onChange={(x) => setV({ ...v, order: x })} description="Devices are tried in the order selected" />
          </SimpleGrid>
          <SimpleGrid cols={3}>
            <NumberInput label="Start order" min={0} value={v.startup.order ?? ""} onChange={(x) => setV({ ...v, startup: { ...v.startup, order: x === "" ? undefined : Number(x) } })} />
            <NumberInput label="Startup delay (s)" min={0} value={v.startup.up ?? ""} onChange={(x) => setV({ ...v, startup: { ...v.startup, up: x === "" ? undefined : Number(x) } })} />
            <NumberInput label="Shutdown timeout (s)" min={0} value={v.startup.down ?? ""} onChange={(x) => setV({ ...v, startup: { ...v.startup, down: x === "" ? undefined : Number(x) } })} />
          </SimpleGrid>
          <Group>
            <Switch label="Start at boot" checked={v.onboot} onChange={(e) => setV({ ...v, onboot: e.currentTarget.checked })} />
            <Switch label="Protection (prevent removal)" checked={v.protection} onChange={(e) => setV({ ...v, protection: e.currentTarget.checked })} />
            <Switch label="QEMU guest agent" checked={v.agent} onChange={(e) => setV({ ...v, agent: e.currentTarget.checked })} />
            <Switch label="fstrim cloned disks" checked={v.fstrim} disabled={!v.agent} onChange={(e) => setV({ ...v, fstrim: e.currentTarget.checked })} />
          </Group>
          <Textarea label="Notes" autosize minRows={3} value={v.description} onChange={(e) => setV({ ...v, description: e.currentTarget.value })} />
          {cfg.libvirt?.adopted && (
            <Text size="xs" c="dimmed">
              Adopted guest: start-at-boot mirrors libvirt autostart unless autostart was handed over to archmox.
            </Text>
          )}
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

export function CloudInit({ node, vmid, cfg }: { node: string; vmid: number; cfg: VMConfig }) {
  const [ci, setCi] = useState<CloudInitConfig>(cfg.cloudinit ?? {});
  const put = useConfigUpdate(node, vmid);
  const regen = $api.useMutation("put", "/nodes/{node}/qemu/{vmid}/cloudinit", useActionCallbacks({}));
  const snippetVols = useVolumes("snippets", node);
  const snippets = snippetVols.options;
  // Empty state shared by the three snippet pickers.
  const snipProps = {
    nothingFoundMessage: snippets.length ? "No snippet matches" : "No snippets on this node",
    description:
      snippetVols.loaded && snippets.length === 0
        ? snippetVols.storages.length
          ? `No snippets yet: upload one under storage ${snippetVols.storages.map((x) => x.value).join(", ")} → Snippets`
          : "No storage on this node holds snippets (enable the Snippets content type on a storage)"
        : undefined,
  };
  const nets = Object.keys(cfg.nets ?? {});
  const p = { params: { path: { node, vmid } } };
  return (
    <Stack gap="xs">
      <Panel
        title="Cloud-Init"
        actions={
          <Button size="xs" variant="default" leftSection={<IconRefresh size={14} />} loading={regen.isPending} onClick={() => regen.mutate(p)}>
            Regenerate image
          </Button>
        }
      >
        <form
          onSubmit={(e) => {
            e.preventDefault();
            put.mutate({ ...p, body: { cloudinit: ci, digest: cfg.digest } });
          }}
        >
          <Stack>
            <SimpleGrid cols={{ base: 1, md: 2 }}>
              <TextInput label="User" value={ci.user ?? ""} onChange={(e) => setCi({ ...ci, user: e.currentTarget.value || undefined })} />
              <PasswordInput label="Password" placeholder="unchanged" value={ci.password ?? ""} onChange={(e) => setCi({ ...ci, password: e.currentTarget.value || undefined })} />
              <TextInput label="DNS domain" value={ci.searchdomain ?? ""} onChange={(e) => setCi({ ...ci, searchdomain: e.currentTarget.value || undefined })} />
              <TextInput label="DNS servers" value={ci.nameserver ?? ""} onChange={(e) => setCi({ ...ci, nameserver: e.currentTarget.value || undefined })} />
            </SimpleGrid>
            <Textarea
              label="SSH public keys (one per line)"
              autosize
              minRows={2}
              value={(ci.sshkeys ?? []).join("\n")}
              onChange={(e) => setCi({ ...ci, sshkeys: e.currentTarget.value.split("\n").filter((l) => l.trim()) })}
              styles={{ input: { fontFamily: "var(--mantine-font-family-monospace)", fontSize: 12 } }}
            />
            {nets.map((n) => {
              const ip = ci.ipconfig?.[n] ?? {};
              const set = (k: keyof typeof ip, val: string) => setCi({ ...ci, ipconfig: { ...ci.ipconfig, [n]: { ...ip, [k]: val || undefined } } });
              return (
                <SimpleGrid key={n} cols={4}>
                  <TextInput label={`${n} IPv4`} placeholder="dhcp or 10.0.0.5/24" value={ip.ip ?? ""} onChange={(e) => set("ip", e.currentTarget.value)} />
                  <TextInput label="Gateway" value={ip.gw ?? ""} onChange={(e) => set("gw", e.currentTarget.value)} />
                  <TextInput label="IPv6" placeholder="auto, dhcp or CIDR" value={ip.ip6 ?? ""} onChange={(e) => set("ip6", e.currentTarget.value)} />
                  <TextInput label="Gateway6" value={ip.gw6 ?? ""} onChange={(e) => set("gw6", e.currentTarget.value)} />
                </SimpleGrid>
              );
            })}
            <SimpleGrid cols={3}>
              <Select label="Custom user-data (snippet)" clearable data={snippets} {...snipProps} value={ci.user_data ?? null} onChange={(x) => setCi({ ...ci, user_data: x ?? undefined })} />
              <Select label="Custom network-data" clearable data={snippets} {...snipProps} value={ci.network_data ?? null} onChange={(x) => setCi({ ...ci, network_data: x ?? undefined })} />
              <Select label="Custom meta-data" clearable data={snippets} {...snipProps} value={ci.meta_data ?? null} onChange={(x) => setCi({ ...ci, meta_data: x ?? undefined })} />
            </SimpleGrid>
            <Switch label="Upgrade packages on first boot" checked={!!ci.upgrade} onChange={(e) => setCi({ ...ci, upgrade: e.currentTarget.checked })} />
            <Group justify="flex-end">
              <Button type="submit" loading={put.isPending}>
                Save
              </Button>
            </Group>
          </Stack>
        </form>
      </Panel>
      <Panel title="Generated configuration">
        {!cfg.cloudinit ? (
          <Text size="sm" c="dimmed" data-testid="ci-none">
            No cloud-init configuration yet. Save the settings above to generate one.
          </Text>
        ) : (
        <Tabs defaultValue="user">
          <Tabs.List>
            <Tabs.Tab value="user">user-data</Tabs.Tab>
            <Tabs.Tab value="network">network-data</Tabs.Tab>
            <Tabs.Tab value="meta">meta-data</Tabs.Tab>
          </Tabs.List>
          {(["user", "network", "meta"] as const).map((t) => (
            <Tabs.Panel key={t} value={t} pt="xs">
              <Dump node={node} vmid={vmid} type={t} />
            </Tabs.Panel>
          ))}
        </Tabs>
        )}
      </Panel>
    </Stack>
  );
}

function Dump({ node, vmid, type }: { node: string; vmid: number; type: "user" | "network" | "meta" }) {
  const q = $api.useQuery("get", "/nodes/{node}/qemu/{vmid}/cloudinit/dump", { params: { path: { node, vmid }, query: { type } }, parseAs: "text" });
  return (
    <QueryState q={q}>
      {() => (
        <pre className="mono" style={{ margin: 0, whiteSpace: "pre-wrap" }}>
          {String(q.data ?? "")}
        </pre>
      )}
    </QueryState>
  );
}
