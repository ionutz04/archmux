// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Power and lifecycle buttons shared by the VM and CT title bars.
import { useState } from "react";
import { Button, Checkbox, Group, Menu, Modal, NumberInput, Select, Stack, Switch, TextInput } from "@mantine/core";
import { IconChevronDown, IconCopy, IconDots, IconLockOpen, IconPlayerPlay, IconPower, IconTemplate, IconTerminal2, IconTrash, IconUnlink } from "@tabler/icons-react";
import { useNavigate } from "react-router";
import { $api, fetchClient } from "../../api/client";
import type { GuestType } from "../../api/types";
import { useTasks } from "../../components/tasks/TaskContext";
import { dcPath, guestPath } from "../../lib/routes";
import { notifyError, useActionCallbacks } from "../../lib/query";
import { useStorageOptions } from "../../lib/options";

type Action = "start" | "stop" | "shutdown" | "reboot" | "reset" | "suspend" | "resume";

export function GuestActions({
  type,
  node,
  vmid,
  name,
  status,
  lock,
  template,
  adopted,
}: {
  type: GuestType;
  node: string;
  vmid: number;
  name: string;
  status?: string;
  lock?: string;
  template?: boolean;
  adopted?: boolean;
}) {
  const nav = useNavigate();
  const tasks = useTasks();
  const [dialog, setDialog] = useState<"clone" | "remove" | null>(null);
  const inv = [`/nodes/{node}/${type}`, "/cluster/resources"];
  const cb = useActionCallbacks({ invalidate: inv });
  const powerQ = $api.useMutation("post", "/nodes/{node}/qemu/{vmid}/status/{action}", cb);
  const powerL = $api.useMutation("post", "/nodes/{node}/lxc/{vmid}/status/{action}", cb);
  const tmplQ = $api.useMutation("post", "/nodes/{node}/qemu/{vmid}/template", cb);
  const tmplL = $api.useMutation("post", "/nodes/{node}/lxc/{vmid}/template", cb);
  const unlockCb = useActionCallbacks({ invalidate: inv, success: "Lock cleared" });
  const unlockQ = $api.useMutation("post", "/nodes/{node}/qemu/{vmid}/unlock", unlockCb);
  const unlockL = $api.useMutation("post", "/nodes/{node}/lxc/{vmid}/unlock", unlockCb);
  const release = $api.useMutation("post", "/nodes/{node}/adopt/release", useActionCallbacks({ invalidate: inv, onDone: () => nav(dcPath()) }));
  const running = status === "running";
  const paused = status === "paused";
  const p = { params: { path: { node, vmid } } };

  const power = (action: Action, body?: { timeout?: number; force_stop?: boolean }) => {
    if (type === "qemu") powerQ.mutate({ params: { path: { node, vmid, action } }, body });
    else if (action !== "reset") powerL.mutate({ params: { path: { node, vmid, action } }, body });
  };

  return (
    <Group gap={6}>
      <Button size="xs" leftSection={<IconPlayerPlay size={14} />} disabled={running || template} onClick={() => power(paused ? "resume" : "start")}>
        {paused ? "Resume" : "Start"}
      </Button>
      <Button.Group>
        <Button size="xs" variant="default" leftSection={<IconPower size={14} />} disabled={!running} onClick={() => power("shutdown", { timeout: 180, force_stop: true })}>
          Shutdown
        </Button>
        <Menu position="bottom-end">
          <Menu.Target>
            <Button size="xs" variant="default" px={6} aria-label="More power actions">
              <IconChevronDown size={14} />
            </Button>
          </Menu.Target>
          <Menu.Dropdown>
            <Menu.Item disabled={!running} onClick={() => power("reboot")}>
              Reboot
            </Menu.Item>
            <Menu.Item disabled={!running && !paused} color="red" onClick={() => power("stop")}>
              Stop (hard)
            </Menu.Item>
            {type === "qemu" && (
              <Menu.Item disabled={!running} onClick={() => power("reset")}>
                Reset
              </Menu.Item>
            )}
            <Menu.Item disabled={!running} onClick={() => power("suspend")}>
              Pause
            </Menu.Item>
            <Menu.Item disabled={!paused} onClick={() => power("resume")}>
              Resume
            </Menu.Item>
          </Menu.Dropdown>
        </Menu>
      </Button.Group>
      <Button size="xs" variant="default" leftSection={<IconTerminal2 size={14} />} onClick={() => nav(guestPath(type, node, vmid, "console"))}>
        Console
      </Button>
      <Menu position="bottom-end">
        <Menu.Target>
          <Button size="xs" variant="default" leftSection={<IconDots size={14} />}>
            More
          </Button>
        </Menu.Target>
        <Menu.Dropdown>
          <Menu.Item leftSection={<IconCopy size={14} />} onClick={() => setDialog("clone")}>
            Clone
          </Menu.Item>
          <Menu.Item leftSection={<IconTemplate size={14} />} disabled={template || running} onClick={() => (type === "qemu" ? tmplQ.mutate(p) : tmplL.mutate(p))}>
            Convert to template
          </Menu.Item>
          {lock && (
            <Menu.Item leftSection={<IconLockOpen size={14} />} onClick={() => (type === "qemu" ? unlockQ.mutate(p) : unlockL.mutate(p))}>
              Unlock ({lock})
            </Menu.Item>
          )}
          {adopted && (
            <Menu.Item leftSection={<IconUnlink size={14} />} onClick={() => release.mutate({ params: { path: { node } }, body: { vmid } })}>
              Release adoption (keep libvirt domain)
            </Menu.Item>
          )}
          <Menu.Divider />
          <Menu.Item color="red" leftSection={<IconTrash size={14} />} onClick={() => setDialog("remove")}>
            Remove
          </Menu.Item>
        </Menu.Dropdown>
      </Menu>
      {dialog === "clone" && <CloneDialog type={type} node={node} vmid={vmid} name={name} template={template} onClose={() => setDialog(null)} />}
      {dialog === "remove" && (
        <RemoveDialog
          type={type}
          vmid={vmid}
          adopted={adopted}
          onClose={() => setDialog(null)}
          onConfirm={async (opts) => {
            setDialog(null);
            try {
              const res =
                type === "qemu"
                  ? await fetchClient.DELETE("/nodes/{node}/qemu/{vmid}", { params: { path: { node, vmid }, query: opts } })
                  : await fetchClient.DELETE("/nodes/{node}/lxc/{vmid}", { params: { path: { node, vmid }, query: { purge: opts.purge } } });
              if (res.data?.upid) tasks.started(res.data.upid);
              nav(dcPath());
            } catch (e) {
              notifyError(e);
            }
          }}
        />
      )}
    </Group>
  );
}

function CloneDialog({ type, node, vmid, name, template, onClose }: { type: GuestType; node: string; vmid: number; name: string; template?: boolean; onClose: () => void }) {
  const next = $api.useQuery("get", "/cluster/nextid");
  const [newid, setNewid] = useState<number | string>("");
  const [newName, setNewName] = useState(`${name}-clone`);
  const [full, setFull] = useState(true);
  const [storage, setStorage] = useState<string | null>(null);
  const storages = useStorageOptions(type === "qemu" ? "images" : "rootdir", node);
  const cb = useActionCallbacks({ invalidate: ["/cluster/resources"], onDone: onClose });
  const cq = $api.useMutation("post", "/nodes/{node}/qemu/{vmid}/clone", cb);
  const cl = $api.useMutation("post", "/nodes/{node}/lxc/{vmid}/clone", cb);
  const id = newid === "" ? (next.data?.vmid ?? 0) : Number(newid);
  return (
    <Modal opened onClose={onClose} title={`Clone ${type === "qemu" ? "VM" : "CT"} ${vmid}`}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          const body = { newid: id, name: newName, full: template ? full : true, storage: storage ?? undefined };
          if (type === "qemu") cq.mutate({ params: { path: { node, vmid } }, body });
          else cl.mutate({ params: { path: { node, vmid } }, body });
        }}
      >
        <Stack>
          <NumberInput label="New VMID" min={100} value={newid === "" ? (next.data?.vmid ?? "") : newid} onChange={setNewid} />
          <TextInput label="Name" value={newName} onChange={(e) => setNewName(e.currentTarget.value)} />
          {template && <Switch label="Full clone (off: linked clone)" checked={full} onChange={(e) => setFull(e.currentTarget.checked)} />}
          <Select label="Target storage" placeholder="Same as source" clearable data={storages} value={storage} onChange={setStorage} />
          <Group justify="flex-end">
            <Button type="submit" loading={cq.isPending || cl.isPending} disabled={!id}>
              Clone
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}

function RemoveDialog({
  type,
  vmid,
  adopted,
  onClose,
  onConfirm,
}: {
  type: GuestType;
  vmid: number;
  adopted?: boolean;
  onClose: () => void;
  onConfirm: (o: { purge: boolean; destroy_unreferenced_disks: boolean; keep_domain: boolean }) => void;
}) {
  const [typed, setTyped] = useState("");
  const [purge, setPurge] = useState(true);
  const [destroy, setDestroy] = useState(true);
  const [keep, setKeep] = useState(!!adopted);
  return (
    <Modal opened onClose={onClose} title={`Remove ${type === "qemu" ? "VM" : "CT"} ${vmid}`}>
      <Stack>
        <Checkbox label="Purge from backup jobs, ACLs and firewall" checked={purge} onChange={(e) => setPurge(e.currentTarget.checked)} />
        {type === "qemu" && <Checkbox label="Destroy unreferenced disks owned by this guest" checked={destroy} disabled={keep} onChange={(e) => setDestroy(e.currentTarget.checked)} />}
        {type === "qemu" && adopted && (
          <Checkbox label="Only forget it: keep the libvirt domain and its disks (same as release adoption)" checked={keep} onChange={(e) => setKeep(e.currentTarget.checked)} />
        )}
        <TextInput label={`Type the ID (${vmid}) to confirm`} value={typed} onChange={(e) => setTyped(e.currentTarget.value)} data-autofocus />
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>
            Cancel
          </Button>
          <Button color="red" disabled={typed !== String(vmid)} onClick={() => onConfirm({ purge, destroy_unreferenced_disks: destroy && !keep, keep_domain: keep })}>
            Remove
          </Button>
        </Group>
      </Stack>
    </Modal>
  );
}
