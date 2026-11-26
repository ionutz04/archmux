// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// VM hardware editor with pending-change markers (ARCHITECTURE §5.5, VM-13).
import { useState } from "react";
import { Alert, Badge, Button, Group, Menu, Modal, NumberInput, Select, SimpleGrid, Stack, Switch, Table, Text, TextInput } from "@mantine/core";
import { notifications } from "@mantine/notifications";
import { IconArrowBackUp, IconChevronDown, IconPlus } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { ConfigUpdate, DiskConfig, NICConfig, PendingChange, VMConfig } from "../../api/types";
import { ConfirmButton, Panel } from "../../components/common";
import { formatBytes, formatMiB, randomMAC } from "../../lib/format";
import { useActionCallbacks } from "../../lib/query";
import { useNetworkOptions, useStorageOptions, useVolumeOptions } from "../../lib/options";

type Kind = "memory" | "cpu" | "bios" | "display" | "machine" | "disk" | "cdrom" | "net" | "serial" | "efidisk" | "tpm";

export interface HwRow {
  key: string;
  label: string;
  value: string;
  kind: Kind;
  removable: boolean;
}

export function diskText(d: DiskConfig): string {
  const opts = [
    d.media === "cdrom" ? "media=cdrom" : "",
    d.size ? `size=${formatBytes(d.size, 0).replace(" ", "")}` : "",
    d.format ? `format=${d.format}` : "",
    d.cache ? `cache=${d.cache}` : "",
    d.discard ? "discard=on" : "",
    d.ssd ? "ssd=1" : "",
    d.iothread ? "iothread=1" : "",
    d.readonly ? "ro=1" : "",
    d.backup === false ? "backup=0" : "",
  ].filter(Boolean);
  return [d.volume, ...opts].join(",");
}

export function nicText(n: NICConfig): string {
  return [`${n.model}=${n.mac ?? "auto"}`, `network=${n.network}`, n.tag ? `tag=${n.tag}` : "", n.firewall ? "firewall=1" : "", n.link_down ? "link_down=1" : "", n.rate ? `rate=${n.rate}` : ""]
    .filter(Boolean)
    .join(",");
}

const SLOT_ORDER = ["ide", "sata", "scsi", "virtio", "unused"];
const slotRank = (k: string) => {
  const m = /^([a-z]+)(\d+)$/.exec(k);
  return m ? SLOT_ORDER.indexOf(m[1]) * 100 + Number(m[2]) : 9999;
};

/** Flattens a VMConfig into Proxmox-style hardware rows. */
export function hardwareRows(c: VMConfig): HwRow[] {
  const rows: HwRow[] = [];
  const mem = c.memory ?? {};
  rows.push({
    key: "memory",
    label: "Memory",
    value: `${formatMiB(mem.size)}${mem.balloon ? ` [balloon=${formatMiB(mem.balloon)}]` : ""}${mem.shared ? " [shared]" : ""}${mem.hugepages ? " [hugepages]" : ""}`,
    kind: "memory",
    removable: false,
  });
  const cpu = c.cpu ?? {};
  const sockets = cpu.sockets ?? 1;
  const cores = cpu.cores ?? 1;
  rows.push({ key: "cpu", label: "Processors", value: `${sockets * cores} (${sockets} sockets, ${cores} cores) [${cpu.type ?? "host"}]${cpu.limit ? ` limit=${cpu.limit}` : ""}`, kind: "cpu", removable: false });
  rows.push({ key: "bios", label: "BIOS", value: c.bios === "ovmf" ? `OVMF (UEFI)${c.secureboot ? ", secure boot" : ""}` : "SeaBIOS", kind: "bios", removable: false });
  rows.push({ key: "display", label: "Display", value: `${c.display?.type ?? "std"}${c.display?.vnc_listen ? ` (vnc ${c.display.vnc_listen})` : ""}`, kind: "display", removable: false });
  rows.push({ key: "machine", label: "Machine", value: c.machine ?? "q35", kind: "machine", removable: false });
  for (const k of Object.keys(c.disks ?? {}).sort((a, b) => slotRank(a) - slotRank(b))) {
    const d = c.disks![k];
    const cd = d.media === "cdrom";
    rows.push({ key: `disks.${k}`, label: k.startsWith("unused") ? `Unused disk (${k})` : cd ? `CD/DVD drive (${k})` : `Hard disk (${k})`, value: diskText(d), kind: cd ? "cdrom" : "disk", removable: true });
  }
  for (const k of Object.keys(c.nets ?? {}).sort()) rows.push({ key: `nets.${k}`, label: `Network device (${k})`, value: nicText(c.nets![k]), kind: "net", removable: true });
  for (const [k, v] of Object.entries(c.serials ?? {})) rows.push({ key: `serials.${k}`, label: `Serial port (${k})`, value: v, kind: "serial", removable: true });
  if (c.efidisk) rows.push({ key: "efidisk", label: "EFI disk", value: diskText(c.efidisk), kind: "efidisk", removable: true });
  if (c.tpm) rows.push({ key: "tpm", label: "TPM state", value: `v${c.tpm.version ?? "2.0"}${c.tpm.volume ? `,${c.tpm.volume}` : ""}`, kind: "tpm", removable: true });
  return rows;
}

function pendingFor(key: string, pending: PendingChange[]) {
  return pending.filter((p) => p.key === key || p.key?.startsWith(`${key}.`));
}

function fmtPending(p: PendingChange): string {
  if (p.delete) return "(delete)";
  const v = p.pending;
  if (v && typeof v === "object") {
    if ("volume" in (v as object)) return diskText(v as DiskConfig);
    if ("model" in (v as object)) return nicText(v as NICConfig);
    return JSON.stringify(v);
  }
  return `${p.key?.split(".").pop()}=${String(v)}`;
}

export function useConfigUpdate(_node: string, _vmid: number, onDone?: () => void) {
  const cb = useActionCallbacks({
    invalidate: ["/nodes/{node}/qemu/{vmid}/config", "/nodes/{node}/qemu/{vmid}/pending", "/nodes/{node}/qemu/{vmid}/status"],
    onDone: (d) => {
      const r = d as ConfigUpdate | undefined;
      if (r?.pending?.length) notifications.show({ color: "orange", title: "Pending: restart required", message: r.pending.join(", ") });
      else if (r && !r.upid) notifications.show({ color: "teal", message: r.applied_live?.length ? `Applied live: ${r.applied_live.join(", ")}` : "Saved" });
      onDone?.();
    },
  });
  return $api.useMutation("put", "/nodes/{node}/qemu/{vmid}/config", cb);
}

export function Hardware({ node, vmid, cfg: withPending, running }: { node: string; vmid: number; cfg: VMConfig; running: boolean }) {
  const p = { params: { path: { node, vmid } } };
  const current = $api.useQuery("get", "/nodes/{node}/qemu/{vmid}/config", { params: { path: { node, vmid }, query: { current: true } } });
  const pendingQ = $api.useQuery("get", "/nodes/{node}/qemu/{vmid}/pending", p);
  const cfg = current.data ?? withPending;
  const pending = pendingQ.data ?? [];
  const [sel, setSel] = useState<string | null>(null);
  const [dialog, setDialog] = useState<{ kind: Kind | "resize" | "move"; key?: string } | null>(null);
  const put = useConfigUpdate(node, vmid);
  const rows = hardwareRows(cfg);
  // Pending additions (keys that do not exist in the current config yet).
  for (const pc of pending) {
    const k = pc.key ?? "";
    if (!pc.delete && !rows.some((r) => k === r.key || k.startsWith(`${r.key}.`))) {
      const [area] = k.split(".");
      rows.push({ key: k, label: k, value: "", kind: area === "nets" ? "net" : area === "disks" ? "disk" : "memory", removable: true });
    }
  }
  const row = rows.find((r) => r.key === sel);
  const rowPending = row ? pendingFor(row.key, pending) : [];
  const digest = cfg.digest;
  const remove = (key: string) => put.mutate({ ...p, body: { delete: [key], digest } });
  const revert = (keys: string[]) => put.mutate({ ...p, body: { revert: keys, digest } });

  return (
    <Panel
      title="Hardware"
      actions={
        <>
          <Menu>
            <Menu.Target>
              <Button size="xs" leftSection={<IconPlus size={14} />} rightSection={<IconChevronDown size={14} />}>
                Add
              </Button>
            </Menu.Target>
            <Menu.Dropdown>
              <Menu.Item onClick={() => setDialog({ kind: "disk" })}>Hard disk</Menu.Item>
              <Menu.Item onClick={() => setDialog({ kind: "cdrom" })}>CD/DVD drive</Menu.Item>
              <Menu.Item onClick={() => setDialog({ kind: "net" })}>Network device</Menu.Item>
              <Menu.Item onClick={() => setDialog({ kind: "serial" })}>Serial port</Menu.Item>
              <Menu.Item disabled={!!cfg.efidisk || cfg.bios !== "ovmf"} onClick={() => setDialog({ kind: "efidisk" })}>
                EFI disk
              </Menu.Item>
              <Menu.Item disabled={!!cfg.tpm} onClick={() => setDialog({ kind: "tpm" })}>
                TPM state
              </Menu.Item>
            </Menu.Dropdown>
          </Menu>
          <Button size="xs" variant="default" disabled={!row || ["serial", "efidisk", "tpm"].includes(row.kind)} onClick={() => row && setDialog({ kind: row.kind, key: row.key })}>
            Edit
          </Button>
          <ConfirmButton
            title="Remove device"
            disabled={!row?.removable}
            message={`Remove ${row?.label}? ${running ? "Devices that cannot be unplugged become a pending change." : ""}`}
            onConfirm={() => row && remove(row.key)}
          >
            Remove
          </ConfirmButton>
          <Button size="xs" variant="default" disabled={row?.kind !== "disk"} onClick={() => row && setDialog({ kind: "resize", key: row.key })}>
            Resize
          </Button>
          <Button size="xs" variant="default" disabled={row?.kind !== "disk"} onClick={() => row && setDialog({ kind: "move", key: row.key })}>
            Move disk
          </Button>
          <Button size="xs" variant="default" leftSection={<IconArrowBackUp size={14} />} disabled={rowPending.length === 0} onClick={() => revert(rowPending.map((x) => x.key ?? ""))}>
            Revert
          </Button>
        </>
      }
    >
      {pending.length > 0 && (
        <Alert color="orange" mb="xs" p="xs">
          {pending.length} pending change{pending.length > 1 ? "s" : ""} (orange). They apply on the next cold start of the VM; Revert drops them.
        </Alert>
      )}
      <Table fz="sm" highlightOnHover>
        <Table.Tbody>
          {rows.map((r) => {
            const pend = pendingFor(r.key, pending);
            return (
              <Table.Tr
                key={r.key}
                onClick={() => setSel(r.key)}
                bg={sel === r.key ? "var(--mantine-primary-color-light)" : undefined}
                style={{ cursor: "pointer" }}
                data-testid={`hw-${r.key}`}
              >
                <Table.Td w={220} fw={500}>
                  {r.label}
                </Table.Td>
                <Table.Td>
                  <Text size="sm" ff="monospace" td={pend.some((x) => x.delete) ? "line-through" : undefined}>
                    {r.value}
                  </Text>
                  {pend.map((x) => (
                    <Text key={x.key} size="sm" ff="monospace" className="pending-value" data-testid="pending-value">
                      {fmtPending(x)}
                    </Text>
                  ))}
                </Table.Td>
                <Table.Td w={120}>{pend.length > 0 && <Badge color="orange" variant="light">pending</Badge>}</Table.Td>
              </Table.Tr>
            );
          })}
        </Table.Tbody>
      </Table>
      {dialog && (
        <HardwareDialog
          node={node}
          vmid={vmid}
          cfg={cfg}
          kind={dialog.kind}
          rowKey={dialog.key}
          running={running}
          onClose={() => setDialog(null)}
        />
      )}
    </Panel>
  );
}

function nextSlot(cfg: VMConfig, bus: string, max: number): string {
  for (let i = 0; i <= max; i++) if (!cfg.disks?.[`${bus}${i}`]) return `${bus}${i}`;
  return `${bus}${max}`;
}

function nextNet(cfg: VMConfig): string {
  for (let i = 0; i < 32; i++) if (!cfg.nets?.[`net${i}`]) return `net${i}`;
  return "net31";
}

const BUS_MAX: Record<string, number> = { scsi: 30, virtio: 15, sata: 5, ide: 3 };

function HardwareDialog({
  node,
  vmid,
  cfg,
  kind,
  rowKey,
  running,
  onClose,
}: {
  node: string;
  vmid: number;
  cfg: VMConfig;
  kind: Kind | "resize" | "move";
  rowKey?: string;
  running: boolean;
  onClose: () => void;
}) {
  const p = { params: { path: { node, vmid } } };
  const put = useConfigUpdate(node, vmid, onClose);
  const save = (body: Partial<VMConfig> & { delete?: string[] }) => put.mutate({ ...p, body: { ...body, digest: cfg.digest } });
  const slot = rowKey?.split(".")[1];
  const title: Record<string, string> = {
    memory: "Memory",
    cpu: "Processors",
    bios: "BIOS",
    display: "Display",
    machine: "Machine",
    disk: slot ? `Edit hard disk ${slot}` : "Add hard disk",
    cdrom: slot ? `Edit CD/DVD drive ${slot}` : "Add CD/DVD drive",
    net: slot ? `Edit network device ${slot}` : "Add network device",
    serial: "Add serial port",
    efidisk: "Add EFI disk",
    tpm: "Add TPM state",
    resize: `Resize ${slot}`,
    move: `Move ${slot}`,
  };
  return (
    <Modal opened onClose={onClose} title={title[kind]} size="lg">
      {running && ["memory", "cpu", "bios", "machine", "display"].includes(kind) && (
        <Alert color="orange" mb="xs" p="xs">
          The VM is running: changes that cannot be applied live become pending until the next cold start.
        </Alert>
      )}
      {kind === "memory" && <MemoryForm cfg={cfg} busy={put.isPending} onSave={save} />}
      {kind === "cpu" && <CPUForm cfg={cfg} busy={put.isPending} onSave={save} />}
      {kind === "bios" && <BiosForm cfg={cfg} busy={put.isPending} onSave={save} />}
      {kind === "machine" && (
        <SimpleForm busy={put.isPending} onSave={(v) => save({ machine: v })} label="Machine type" initial={cfg.machine ?? "q35"} description="q35 is pinned to the newest pc-q35-X.Y at creation" />
      )}
      {kind === "display" && <DisplayForm cfg={cfg} busy={put.isPending} onSave={save} />}
      {(kind === "disk" || kind === "efidisk") && <DiskForm node={node} cfg={cfg} slot={slot} efi={kind === "efidisk"} busy={put.isPending} onSave={save} />}
      {kind === "cdrom" && <CDROMForm node={node} cfg={cfg} slot={slot} busy={put.isPending} onSave={save} />}
      {kind === "net" && <NICForm node={node} cfg={cfg} slot={slot} busy={put.isPending} onSave={save} />}
      {kind === "serial" && <SerialForm cfg={cfg} busy={put.isPending} onSave={save} />}
      {kind === "tpm" && <TPMForm node={node} busy={put.isPending} onSave={save} />}
      {kind === "resize" && slot && <ResizeForm node={node} vmid={vmid} disk={slot} onClose={onClose} />}
      {kind === "move" && slot && <MoveForm node={node} vmid={vmid} disk={slot} onClose={onClose} />}
    </Modal>
  );
}

function Footer({ busy, disabled }: { busy?: boolean; disabled?: boolean }) {
  return (
    <Group justify="flex-end" mt="md">
      <Button type="submit" loading={busy} disabled={disabled}>
        OK
      </Button>
    </Group>
  );
}

type SaveFn = (b: Partial<VMConfig> & { delete?: string[] }) => void;

function MemoryForm({ cfg, busy, onSave }: { cfg: VMConfig; busy: boolean; onSave: SaveFn }) {
  const [m, setM] = useState({ ...cfg.memory });
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        onSave({ memory: m });
      }}
    >
      <Stack>
        <NumberInput label="Memory (MiB)" min={64} step={512} value={m.size ?? 2048} onChange={(x) => setM({ ...m, size: Number(x) })} />
        <NumberInput label="Minimum memory / balloon target (MiB, 0 = no ballooning)" min={0} step={512} value={m.balloon ?? 0} onChange={(x) => setM({ ...m, balloon: Number(x) })} />
        <Switch label="Shared memory (memfd; needed for virtiofs)" checked={!!m.shared} onChange={(e) => setM({ ...m, shared: e.currentTarget.checked })} />
        <Switch label="Hugepages" checked={!!m.hugepages} onChange={(e) => setM({ ...m, hugepages: e.currentTarget.checked })} />
      </Stack>
      <Footer busy={busy} />
    </form>
  );
}

function CPUForm({ cfg, busy, onSave }: { cfg: VMConfig; busy: boolean; onSave: SaveFn }) {
  const [c, setC] = useState({ sockets: 1, cores: 1, type: "host", ...cfg.cpu });
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        onSave({ cpu: c });
      }}
    >
      <SimpleGrid cols={2}>
        <NumberInput label="Sockets" min={1} max={4} value={c.sockets} onChange={(x) => setC({ ...c, sockets: Number(x) })} />
        <NumberInput label="Cores" min={1} max={128} value={c.cores} onChange={(x) => setC({ ...c, cores: Number(x) })} />
        <Select label="Type" data={["host", "x86-64-v2-AES", "x86-64-v3", "x86-64-v4", "qemu64", "kvm64"]} value={c.type ?? "host"} onChange={(x) => setC({ ...c, type: x ?? "host" })} searchable />
        <NumberInput label="CPU limit (0 = unlimited)" min={0} step={0.5} decimalScale={2} value={c.limit ?? 0} onChange={(x) => setC({ ...c, limit: Number(x) || undefined })} />
        <NumberInput label="CPU units (weight)" min={1} max={10000} value={c.units ?? ""} onChange={(x) => setC({ ...c, units: x === "" ? undefined : Number(x) })} />
        <TextInput label="Extra CPU flags" placeholder="+aes;-pcid" value={c.flags ?? ""} onChange={(e) => setC({ ...c, flags: e.currentTarget.value || undefined })} />
      </SimpleGrid>
      <Text size="sm" mt="xs">
        Total cores: {c.sockets * c.cores}
      </Text>
      <Footer busy={busy} />
    </form>
  );
}

function BiosForm({ cfg, busy, onSave }: { cfg: VMConfig; busy: boolean; onSave: SaveFn }) {
  const [bios, setBios] = useState(cfg.bios ?? "seabios");
  const [sb, setSb] = useState(!!cfg.secureboot);
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        onSave({ bios, secureboot: bios === "ovmf" ? sb : undefined });
      }}
    >
      <Stack>
        <Select
          label="BIOS"
          data={[
            { value: "seabios", label: "SeaBIOS" },
            { value: "ovmf", label: "OVMF (UEFI)" },
          ]}
          value={bios}
          onChange={(x) => setBios((x ?? "seabios") as VMConfig["bios"] & string)}
        />
        {bios === "ovmf" && <Switch label="Secure boot" checked={sb} onChange={(e) => setSb(e.currentTarget.checked)} />}
        {bios === "ovmf" && !cfg.efidisk && <Text size="xs" c="orange">Add an EFI disk to persist UEFI variables.</Text>}
      </Stack>
      <Footer busy={busy} />
    </form>
  );
}

function SimpleForm({ label, initial, description, busy, onSave }: { label: string; initial: string; description?: string; busy: boolean; onSave: (v: string) => void }) {
  const [v, setV] = useState(initial);
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        onSave(v);
      }}
    >
      <TextInput label={label} description={description} value={v} onChange={(e) => setV(e.currentTarget.value)} />
      <Footer busy={busy} />
    </form>
  );
}

function DisplayForm({ cfg, busy, onSave }: { cfg: VMConfig; busy: boolean; onSave: SaveFn }) {
  const [t, setT] = useState(cfg.display?.type ?? "std");
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        onSave({ display: { type: t } });
      }}
    >
      <Select
        label="Graphic card"
        data={[
          { value: "std", label: "Standard VGA" },
          { value: "virtio", label: "VirtIO-GPU" },
          { value: "qxl", label: "SPICE (qxl)" },
          { value: "serial0", label: "Serial terminal 0" },
          { value: "none", label: "None" },
        ]}
        value={t}
        onChange={(x) => setT((x ?? "std") as typeof t)}
      />
      <Footer busy={busy} />
    </form>
  );
}

function DiskForm({ node, cfg, slot, efi, busy, onSave }: { node: string; cfg: VMConfig; slot?: string; efi?: boolean; busy: boolean; onSave: SaveFn }) {
  const existing = slot ? cfg.disks?.[slot] : undefined;
  const [bus, setBus] = useState("scsi");
  const [storage, setStorage] = useState<string | null>(null);
  const [size, setSize] = useState<number | string>(efi ? 1 : 32);
  const [d, setD] = useState<DiskConfig>(existing ?? { volume: "", format: "qcow2", discard: true, cache: "none" });
  const storages = useStorageOptions("images", node);
  const target = slot ?? nextSlot(cfg, bus, BUS_MAX[bus]);
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        const vol = existing ? d.volume : `${storage ?? storages[0]?.value}:${size}`;
        if (efi) onSave({ efidisk: { volume: vol, format: d.format } });
        else onSave({ disks: { [target]: { ...d, volume: vol, size: undefined } } });
      }}
    >
      <Stack>
        {!existing && (
          <SimpleGrid cols={3}>
            {!efi && (
              <Select
                label="Bus"
                data={[
                  { value: "scsi", label: "SCSI (virtio-scsi)" },
                  { value: "virtio", label: "VirtIO block" },
                  { value: "sata", label: "SATA" },
                  { value: "ide", label: "IDE" },
                ]}
                value={bus}
                onChange={(x) => setBus(x ?? "scsi")}
              />
            )}
            <Select label="Storage" data={storages} value={storage ?? storages[0]?.value ?? null} onChange={setStorage} required />
            <NumberInput label="Size (GiB)" min={1} value={size} onChange={setSize} />
          </SimpleGrid>
        )}
        {existing && <TextInput label="Volume" readOnly value={existing.volume} description="Use Resize or Move disk to change size or location" />}
        {!efi && (
          <>
            <Text size="xs" c="dimmed">
              Slot: {target}
            </Text>
            <SimpleGrid cols={3}>
              <Select label="Format" data={["qcow2", "raw", "vmdk"]} disabled={!!existing} value={d.format ?? "qcow2"} onChange={(x) => setD({ ...d, format: (x ?? "qcow2") as DiskConfig["format"] })} />
              <Select
                label="Cache"
                data={["none", "writeback", "writethrough", "directsync", "unsafe"]}
                value={d.cache ?? "none"}
                onChange={(x) => setD({ ...d, cache: (x ?? "none") as DiskConfig["cache"] })}
              />
              <Select label="Async IO" clearable data={["io_uring", "native", "threads"]} value={d.aio ?? null} onChange={(x) => setD({ ...d, aio: (x ?? undefined) as DiskConfig["aio"] })} />
            </SimpleGrid>
            <Group>
              <Switch label="Discard" checked={!!d.discard} onChange={(e) => setD({ ...d, discard: e.currentTarget.checked })} />
              <Switch label="SSD emulation" checked={!!d.ssd} onChange={(e) => setD({ ...d, ssd: e.currentTarget.checked })} />
              <Switch label="IO thread" checked={!!d.iothread} onChange={(e) => setD({ ...d, iothread: e.currentTarget.checked })} />
              <Switch label="Read-only" checked={!!d.readonly} onChange={(e) => setD({ ...d, readonly: e.currentTarget.checked })} />
              <Switch label="Include in backup" checked={d.backup !== false} onChange={(e) => setD({ ...d, backup: e.currentTarget.checked })} />
            </Group>
            <SimpleGrid cols={4}>
              {(["mbps_rd", "mbps_wr", "iops_rd", "iops_wr"] as const).map((k) => (
                <NumberInput key={k} label={k} min={0} value={d.limits?.[k] ?? ""} onChange={(x) => setD({ ...d, limits: { ...d.limits, [k]: x === "" ? undefined : Number(x) } })} />
              ))}
            </SimpleGrid>
            <TextInput label="Serial" value={d.serial ?? ""} onChange={(e) => setD({ ...d, serial: e.currentTarget.value || undefined })} />
          </>
        )}
      </Stack>
      <Footer busy={busy} disabled={!existing && !storage && !storages[0]} />
    </form>
  );
}

function CDROMForm({ node, cfg, slot, busy, onSave }: { node: string; cfg: VMConfig; slot?: string; busy: boolean; onSave: SaveFn }) {
  const isos = useVolumeOptions("iso", node);
  const existing = slot ? cfg.disks?.[slot]?.volume : undefined;
  const [mode, setMode] = useState(existing && existing !== "none" ? (existing === "cdrom" ? "physical" : "iso") : "none");
  const [iso, setIso] = useState<string | null>(existing && existing !== "none" && existing !== "cdrom" ? existing : null);
  const [bus, setBus] = useState("ide");
  const target = slot ?? nextSlot(cfg, bus, BUS_MAX[bus]);
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        onSave({ disks: { [target]: { volume: mode === "iso" ? (iso ?? "none") : mode === "physical" ? "cdrom" : "none", media: "cdrom" } } });
      }}
    >
      <Stack>
        {!slot && <Select label="Bus" data={["ide", "sata", "scsi"]} value={bus} onChange={(x) => setBus(x ?? "ide")} />}
        <Select
          label="Media"
          data={[
            { value: "iso", label: "ISO image" },
            { value: "physical", label: "Host CD/DVD drive" },
            { value: "none", label: "No media" },
          ]}
          value={mode}
          onChange={(x) => setMode(x ?? "none")}
        />
        {mode === "iso" && (
          <Select
            label="ISO image"
            data={isos}
            value={iso}
            onChange={setIso}
            searchable
            required
            nothingFoundMessage={isos.length ? "No ISO image matches" : "No ISO images on this node yet (storage → ISO images → Upload / From URL…)"}
          />
        )}
        <Text size="xs" c="dimmed">
          Changing the media of a running VM is applied live.
        </Text>
      </Stack>
      <Footer busy={busy} />
    </form>
  );
}

function NICForm({ node, cfg, slot, busy, onSave }: { node: string; cfg: VMConfig; slot?: string; busy: boolean; onSave: SaveFn }) {
  const nets = useNetworkOptions(node);
  const options = $api.useQuery("get", "/cluster/options", {}, { staleTime: 300_000 });
  const [n, setN] = useState<NICConfig>(slot && cfg.nets?.[slot] ? cfg.nets[slot] : { model: "virtio", network: "", firewall: false });
  const target = slot ?? nextNet(cfg);
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        onSave({ nets: { [target]: { ...n, network: n.network || nets[0]?.value || "", mac: n.mac || randomMAC(options.data?.mac_prefix) } } });
      }}
    >
      <Stack>
        <Text size="xs" c="dimmed">
          Device: {target}
        </Text>
        <SimpleGrid cols={2}>
          <Select label="Network" data={nets} value={n.network || nets[0]?.value || null} onChange={(x) => setN({ ...n, network: x ?? "" })} required />
          <Select label="Model" data={["virtio", "e1000", "e1000e", "vmxnet3", "rtl8139"]} value={n.model} onChange={(x) => setN({ ...n, model: (x ?? "virtio") as NICConfig["model"] })} />
          <TextInput label="MAC address" placeholder="auto" value={n.mac ?? ""} onChange={(e) => setN({ ...n, mac: e.currentTarget.value || undefined })} />
          <NumberInput label="VLAN tag" min={1} max={4094} value={n.tag ?? ""} onChange={(x) => setN({ ...n, tag: x === "" ? undefined : Number(x) })} />
          <NumberInput label="Rate limit (MB/s)" min={0} decimalScale={1} value={n.rate ?? ""} onChange={(x) => setN({ ...n, rate: x === "" ? undefined : Number(x) })} />
          <NumberInput label="MTU" min={576} max={65520} value={n.mtu ?? ""} onChange={(x) => setN({ ...n, mtu: x === "" ? undefined : Number(x) })} />
          <NumberInput label="Multiqueue" min={0} max={64} value={n.queues ?? ""} onChange={(x) => setN({ ...n, queues: x === "" ? undefined : Number(x) })} />
        </SimpleGrid>
        <Group>
          <Switch label="Firewall" checked={!!n.firewall} onChange={(e) => setN({ ...n, firewall: e.currentTarget.checked })} />
          <Switch label="Disconnect (link down)" checked={!!n.link_down} onChange={(e) => setN({ ...n, link_down: e.currentTarget.checked })} />
        </Group>
      </Stack>
      <Footer busy={busy} />
    </form>
  );
}

function SerialForm({ cfg, busy, onSave }: { cfg: VMConfig; busy: boolean; onSave: SaveFn }) {
  const free = [0, 1, 2, 3].map((i) => `serial${i}`).filter((k) => !cfg.serials?.[k]);
  const [k, setK] = useState(free[0] ?? "serial0");
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        onSave({ serials: { [k]: "pty" } });
      }}
    >
      <Select label="Serial port" data={free} value={k} onChange={(x) => setK(x ?? "serial0")} />
      <Text size="xs" c="dimmed" mt="xs">
        The port is a pty; open it from Console → Serial (xterm.js).
      </Text>
      <Footer busy={busy} disabled={free.length === 0} />
    </form>
  );
}

function TPMForm({ node, busy, onSave }: { node: string; busy: boolean; onSave: SaveFn }) {
  const storages = useStorageOptions("images", node);
  const [storage, setStorage] = useState<string | null>(null);
  const [version, setVersion] = useState<"2.0" | "1.2">("2.0");
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        onSave({ tpm: { version, volume: `${storage ?? storages[0]?.value}:1` } });
      }}
    >
      <Stack>
        <Select label="Storage" data={storages} value={storage ?? storages[0]?.value ?? null} onChange={setStorage} />
        <Select label="Version" data={["2.0", "1.2"]} value={version} onChange={(x) => setVersion((x ?? "2.0") as "2.0")} />
        <Text size="xs" c="dimmed">
          TPM is emulated by swtpm (managed by libvirt).
        </Text>
      </Stack>
      <Footer busy={busy} />
    </form>
  );
}

function ResizeForm({ node, vmid, disk, onClose }: { node: string; vmid: number; disk: string; onClose: () => void }) {
  const [inc, setInc] = useState<number | string>(8);
  const r = $api.useMutation("post", "/nodes/{node}/qemu/{vmid}/resize", useActionCallbacks({ invalidate: ["/nodes/{node}/qemu/{vmid}/config"], onDone: onClose }));
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        r.mutate({ params: { path: { node, vmid } }, body: { disk, size: `+${inc}G` } });
      }}
    >
      <NumberInput label="Size increment (GiB)" min={1} value={inc} onChange={setInc} description="Disks can only grow." />
      <Footer busy={r.isPending} />
    </form>
  );
}

function MoveForm({ node, vmid, disk, onClose }: { node: string; vmid: number; disk: string; onClose: () => void }) {
  const storages = useStorageOptions("images", node);
  const [storage, setStorage] = useState<string | null>(null);
  const [format, setFormat] = useState<string | null>(null);
  const [del, setDel] = useState(true);
  const m = $api.useMutation("post", "/nodes/{node}/qemu/{vmid}/move_disk", useActionCallbacks({ invalidate: ["/nodes/{node}/qemu/{vmid}/config"], onDone: onClose }));
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        if (storage) m.mutate({ params: { path: { node, vmid } }, body: { disk, storage, format: format ?? undefined, delete: del } });
      }}
    >
      <Stack>
        <Select label="Target storage" data={storages} value={storage} onChange={setStorage} required />
        <Select label="Format" placeholder="Keep" clearable data={["qcow2", "raw", "vmdk"]} value={format} onChange={setFormat} />
        <Switch label="Delete source" checked={del} onChange={(e) => setDel(e.currentTarget.checked)} />
        <Text size="xs" c="dimmed">
          A running VM is moved live (libvirt block copy).
        </Text>
      </Stack>
      <Footer busy={m.isPending} disabled={!storage} />
    </form>
  );
}
