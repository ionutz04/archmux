// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Alert, Anchor, Button, Code, Group, Modal, NumberInput, ScrollArea, SegmentedControl, Select, SimpleGrid, Stack, Stepper, Switch, TagsInput, Text, TextInput } from "@mantine/core";
import { useNavigate } from "react-router";
import { $api } from "../../api/client";
import type { DiskConfig, NICConfig, VMConfig } from "../../api/types";
import { useActionCallbacks } from "../../lib/query";
import { useLocalNode, useNetworkOptions, useNodeOptions, useStorageOptions, useVolumes } from "../../lib/options";
import { guestPath, storagePath } from "../../lib/routes";
import { OSTYPES } from "./Options";

export interface VMWizardState {
  node: string;
  vmid: number | "";
  name: string;
  tags: string[];
  onboot: boolean;
  media: "iso" | "import" | "none";
  iso: string;
  importFrom: string;
  ostype: NonNullable<VMConfig["ostype"]>;
  machine: string;
  bios: "seabios" | "ovmf";
  efiStorage: string;
  secureboot: boolean;
  tpm: boolean;
  agent: boolean;
  display: NonNullable<NonNullable<VMConfig["display"]>["type"]>;
  bus: "scsi" | "virtio" | "sata" | "ide";
  diskStorage: string;
  diskSize: number;
  diskFormat: "qcow2" | "raw";
  cache: NonNullable<DiskConfig["cache"]>;
  discard: boolean;
  ssd: boolean;
  iothread: boolean;
  sockets: number;
  cores: number;
  cpuType: string;
  memory: number;
  balloon: number;
  noNetwork: boolean;
  network: string;
  model: NICConfig["model"];
  mac: string;
  vlan: number | "";
  firewall: boolean;
  start: boolean;
}

export const defaultVMWizard = (node = ""): VMWizardState => ({
  node,
  vmid: "",
  name: "",
  tags: [],
  onboot: false,
  media: "iso",
  iso: "",
  importFrom: "",
  ostype: "l26",
  machine: "q35",
  bios: "seabios",
  efiStorage: "",
  secureboot: true,
  tpm: false,
  agent: true,
  display: "std",
  bus: "scsi",
  diskStorage: "",
  diskSize: 32,
  diskFormat: "qcow2",
  cache: "none",
  discard: true,
  ssd: false,
  iothread: true,
  sockets: 1,
  cores: 2,
  cpuType: "host",
  memory: 2048,
  balloon: 0,
  noNetwork: false,
  network: "",
  model: "virtio",
  mac: "",
  vlan: "",
  firewall: false,
  start: false,
});

/** The POST /nodes/{node}/qemu body for the wizard state (pure; unit-tested). */
export function buildVMCreateBody(s: VMWizardState): VMConfig & { start?: boolean; import_from?: string } {
  const disk0 = `${s.bus}0`;
  const disks: Record<string, DiskConfig> = {};
  {
    // With import_from the server wants exactly one "<storage>:0" disk: the
    // image is copied there and keeps its own size.
    disks[disk0] = {
      volume: `${s.diskStorage}:${s.media === "import" ? 0 : s.diskSize}`,
      format: s.diskFormat,
      cache: s.cache,
      discard: s.discard || undefined,
      ssd: s.ssd || undefined,
      iothread: (s.iothread && (s.bus === "scsi" || s.bus === "virtio")) || undefined,
    };
  }
  if (s.media === "iso") disks["ide2"] = { volume: s.iso || "none", media: "cdrom" };
  const nets: Record<string, NICConfig> = {};
  if (!s.noNetwork) {
    nets.net0 = { model: s.model, network: s.network, mac: s.mac || undefined, tag: s.vlan === "" ? undefined : s.vlan, firewall: s.firewall || undefined };
  }
  const order = [disk0, ...(s.media === "iso" ? ["ide2"] : []), ...(s.noNetwork ? [] : ["net0"])];
  const body: VMConfig & { start?: boolean; import_from?: string } = {
    vmid: s.vmid === "" ? 0 : s.vmid,
    name: s.name || undefined,
    tags: s.tags.length ? s.tags : undefined,
    ostype: s.ostype,
    machine: s.machine,
    bios: s.bios,
    cpu: { sockets: s.sockets, cores: s.cores, type: s.cpuType },
    memory: { size: s.memory, balloon: s.balloon || undefined },
    disks,
    nets,
    display: { type: s.display },
    agent: { enabled: s.agent },
    boot: { order, onboot: s.onboot },
    start: s.start,
  };
  if (s.media === "import") body.import_from = s.importFrom;
  if (s.bios === "ovmf") {
    body.efidisk = { volume: `${s.efiStorage || s.diskStorage}:1` };
    body.secureboot = s.secureboot;
  }
  if (s.tpm) body.tpm = { version: "2.0", volume: `${s.efiStorage || s.diskStorage}:1` };
  return JSON.parse(JSON.stringify(body));
}

const STEPS = ["General", "OS", "System", "Disks", "CPU", "Memory", "Network", "Confirm"];

export default function CreateVMWizard({ node: initialNode, onClose }: { node?: string; onClose: () => void }) {
  const local = useLocalNode();
  const [s, setS] = useState<VMWizardState>(() => defaultVMWizard(initialNode ?? ""));
  const node = s.node || local || "";
  const [step, setStep] = useState(0);
  const nav = useNavigate();
  const nodes = useNodeOptions();
  const next = $api.useQuery("get", "/cluster/nextid");
  const isos = useVolumes("iso", node);
  const imports = useVolumes("import", node);
  /** Closes the wizard and opens a storage tab (where volumes are uploaded or downloaded). */
  const openStorage = (storage: string, tab: string) => {
    onClose();
    nav(storagePath(node, storage, tab));
  };
  const storages = useStorageOptions("images", node);
  const networks = useNetworkOptions(node);
  const set = <K extends keyof VMWizardState>(k: K, v: VMWizardState[K]) => setS((p) => ({ ...p, [k]: v }));
  const eff: VMWizardState = {
    ...s,
    node,
    vmid: s.vmid === "" ? (next.data?.vmid ?? "") : s.vmid,
    diskStorage: s.diskStorage || storages[0]?.value || "",
    network: s.network || networks[0]?.value || "",
  };
  const body = buildVMCreateBody(eff);
  const create = $api.useMutation(
    "post",
    "/nodes/{node}/qemu",
    useActionCallbacks({
      invalidate: ["/nodes/{node}/qemu"],
      openTask: false,
      onDone: () => {
        onClose();
        if (eff.vmid) nav(guestPath("qemu", node, Number(eff.vmid)));
      },
    }),
  );
  const valid = [!!eff.vmid && !!node, eff.media !== "import" || !!eff.importFrom, true, !!eff.diskStorage, eff.cores > 0, eff.memory >= 64, eff.noNetwork || !!eff.network, true];

  return (
    <Modal opened onClose={onClose} title="Create virtual machine" size="xl" closeOnClickOutside={false}>
      <Stepper active={step} onStepClick={setStep} size="xs" allowNextStepsSelect={false}>
        <Stepper.Step label="General">
          <SimpleGrid cols={2} mt="sm">
            <Select label="Node" data={nodes} value={node} onChange={(x) => set("node", x ?? "")} required />
            <NumberInput label="VM ID" min={100} value={eff.vmid} onChange={(x) => set("vmid", x === "" ? "" : Number(x))} required />
            <TextInput label="Name" value={s.name} onChange={(e) => set("name", e.currentTarget.value)} />
            <TagsInput label="Tags" value={s.tags} onChange={(x) => set("tags", x)} />
            <Switch mt="sm" label="Start at boot" checked={s.onboot} onChange={(e) => set("onboot", e.currentTarget.checked)} />
          </SimpleGrid>
        </Stepper.Step>
        <Stepper.Step label="OS">
          <Stack mt="sm">
            <SegmentedControl
              value={s.media}
              onChange={(x) => set("media", x as VMWizardState["media"])}
              data={[
                { value: "iso", label: "ISO image" },
                { value: "import", label: "Import disk image" },
                { value: "none", label: "No media" },
              ]}
            />
            {s.media === "iso" && (
              <>
                <Select
                  label="ISO image"
                  data={isos.options}
                  value={s.iso || null}
                  onChange={(x) => set("iso", x ?? "")}
                  searchable
                  placeholder={isos.loaded && isos.options.length === 0 ? "No ISO images yet" : "Select ISO"}
                  nothingFoundMessage={isos.options.length ? "No ISO image matches" : "No ISO images on this node yet"}
                />
                {isos.loaded && isos.options.length === 0 && (
                  <MissingVolumes kind="ISO images" node={node} storages={isos.storages} tab="iso" open={openStorage} what="Upload an ISO image, or download one from a URL" />
                )}
              </>
            )}
            {s.media === "import" && (
              <>
                <Select
                  label="Image to import as the first disk"
                  data={imports.options}
                  value={s.importFrom || null}
                  onChange={(x) => set("importFrom", x ?? "")}
                  searchable
                  placeholder={imports.loaded && imports.options.length === 0 ? "No import images yet" : undefined}
                  nothingFoundMessage={imports.options.length ? "No image matches" : "No import images on this node yet"}
                  description="Volumes with content 'import' (qcow2/raw/vmdk cloud images)"
                />
                {imports.loaded && imports.options.length === 0 && (
                  <MissingVolumes kind="import images" node={node} storages={imports.storages} tab="import" open={openStorage} what="Download a cloud image (qcow2/raw) from a URL, or upload one" />
                )}
              </>
            )}
            <Select label="Guest OS" data={OSTYPES} value={s.ostype} onChange={(x) => set("ostype", (x ?? "l26") as VMWizardState["ostype"])} />
          </Stack>
        </Stepper.Step>
        <Stepper.Step label="System">
          <SimpleGrid cols={2} mt="sm">
            <Select label="Machine" data={["q35", "pc"]} value={s.machine} onChange={(x) => set("machine", x ?? "q35")} />
            <Select
              label="BIOS"
              data={[
                { value: "seabios", label: "SeaBIOS" },
                { value: "ovmf", label: "OVMF (UEFI)" },
              ]}
              value={s.bios}
              onChange={(x) => set("bios", (x ?? "seabios") as VMWizardState["bios"])}
            />
            {(s.bios === "ovmf" || s.tpm) && (
              <Select label="EFI / TPM storage" data={storages} value={s.efiStorage || eff.diskStorage || null} onChange={(x) => set("efiStorage", x ?? "")} />
            )}
            {s.bios === "ovmf" && <Switch mt="lg" label="Secure boot (pre-enrolled keys)" checked={s.secureboot} onChange={(e) => set("secureboot", e.currentTarget.checked)} />}
            <Select
              label="Graphic card"
              data={[
                { value: "std", label: "Standard VGA" },
                { value: "virtio", label: "VirtIO-GPU" },
                { value: "qxl", label: "SPICE" },
                { value: "serial0", label: "Serial terminal" },
              ]}
              value={s.display}
              onChange={(x) => set("display", (x ?? "std") as VMWizardState["display"])}
            />
            <Group mt="lg">
              <Switch label="QEMU agent" checked={s.agent} onChange={(e) => set("agent", e.currentTarget.checked)} />
              <Switch label="TPM 2.0" checked={s.tpm} onChange={(e) => set("tpm", e.currentTarget.checked)} />
            </Group>
          </SimpleGrid>
        </Stepper.Step>
        <Stepper.Step label="Disks">
          {s.media === "import" ? (
            <Stack mt="sm">
              <Text size="sm">
                The imported image becomes {s.bus}0 on the storage below, with the image's size. Resize it later under Hardware.
              </Text>
              <SimpleGrid cols={2}>
                <Select label="Storage" data={storages} value={eff.diskStorage || null} onChange={(x) => set("diskStorage", x ?? "")} required />
                <Select label="Format" data={["qcow2", "raw"]} value={s.diskFormat} onChange={(x) => set("diskFormat", (x ?? "qcow2") as "qcow2")} />
              </SimpleGrid>
            </Stack>
          ) : (
            <SimpleGrid cols={3} mt="sm">
              <Select
                label="Bus"
                data={["scsi", "virtio", "sata", "ide"]}
                value={s.bus}
                onChange={(x) => set("bus", (x ?? "scsi") as VMWizardState["bus"])}
              />
              <Select label="Storage" data={storages} value={eff.diskStorage || null} onChange={(x) => set("diskStorage", x ?? "")} required />
              <NumberInput label="Disk size (GiB)" min={1} value={s.diskSize} onChange={(x) => set("diskSize", Number(x) || 1)} />
              <Select label="Format" data={["qcow2", "raw"]} value={s.diskFormat} onChange={(x) => set("diskFormat", (x ?? "qcow2") as "qcow2")} />
              <Select label="Cache" data={["none", "writeback", "writethrough", "directsync", "unsafe"]} value={s.cache} onChange={(x) => set("cache", (x ?? "none") as "none")} />
              <Group mt="lg">
                <Switch label="Discard" checked={s.discard} onChange={(e) => set("discard", e.currentTarget.checked)} />
                <Switch label="SSD" checked={s.ssd} onChange={(e) => set("ssd", e.currentTarget.checked)} />
                <Switch label="IO thread" checked={s.iothread} onChange={(e) => set("iothread", e.currentTarget.checked)} />
              </Group>
            </SimpleGrid>
          )}
        </Stepper.Step>
        <Stepper.Step label="CPU">
          <SimpleGrid cols={3} mt="sm">
            <NumberInput label="Sockets" min={1} max={4} value={s.sockets} onChange={(x) => set("sockets", Number(x) || 1)} />
            <NumberInput label="Cores" min={1} max={128} value={s.cores} onChange={(x) => set("cores", Number(x) || 1)} />
            <Select label="Type" data={["host", "x86-64-v2-AES", "x86-64-v3", "x86-64-v4", "qemu64"]} value={s.cpuType} onChange={(x) => set("cpuType", x ?? "host")} />
          </SimpleGrid>
        </Stepper.Step>
        <Stepper.Step label="Memory">
          <SimpleGrid cols={2} mt="sm">
            <NumberInput label="Memory (MiB)" min={64} step={512} value={s.memory} onChange={(x) => set("memory", Number(x) || 64)} />
            <NumberInput label="Minimum memory (balloon, MiB; 0 = off)" min={0} step={512} value={s.balloon} onChange={(x) => set("balloon", Number(x) || 0)} />
          </SimpleGrid>
        </Stepper.Step>
        <Stepper.Step label="Network">
          <Stack mt="sm">
            <Switch label="No network device" checked={s.noNetwork} onChange={(e) => set("noNetwork", e.currentTarget.checked)} />
            {!s.noNetwork && (
              <SimpleGrid cols={2}>
                <Select label="Network" data={networks} value={eff.network || null} onChange={(x) => set("network", x ?? "")} required />
                <Select label="Model" data={["virtio", "e1000", "e1000e", "vmxnet3", "rtl8139"]} value={s.model} onChange={(x) => set("model", (x ?? "virtio") as NICConfig["model"])} />
                <TextInput label="MAC address" placeholder="auto" value={s.mac} onChange={(e) => set("mac", e.currentTarget.value)} />
                <NumberInput label="VLAN tag" min={1} max={4094} value={s.vlan} onChange={(x) => set("vlan", x === "" ? "" : Number(x))} />
                <Switch label="Firewall" checked={s.firewall} onChange={(e) => set("firewall", e.currentTarget.checked)} />
              </SimpleGrid>
            )}
          </Stack>
        </Stepper.Step>
        <Stepper.Step label="Confirm">
          <Stack mt="sm">
            <Text size="sm">
              Create VM <b>{eff.vmid}</b> {s.name && <>({s.name})</>} on <b>{node}</b>:
            </Text>
            <ScrollArea h={260}>
              <Code block data-testid="vm-create-body">
                {JSON.stringify(body, null, 2)}
              </Code>
            </ScrollArea>
            <Switch label="Start after created" checked={s.start} onChange={(e) => set("start", e.currentTarget.checked)} />
          </Stack>
        </Stepper.Step>
      </Stepper>
      <Group justify="space-between" mt="md">
        <Text size="xs" c="dimmed">
          Step {step + 1} of {STEPS.length}: {STEPS[step]}
        </Text>
        <Group>
          <Button variant="default" onClick={() => (step === 0 ? onClose() : setStep(step - 1))}>
            {step === 0 ? "Cancel" : "Back"}
          </Button>
          {step < STEPS.length - 1 ? (
            <Button onClick={() => setStep(step + 1)} disabled={!valid[step]}>
              Next
            </Button>
          ) : (
            <Button loading={create.isPending} disabled={!valid.every(Boolean)} onClick={() => create.mutate({ params: { path: { node } }, body })}>
              Finish
            </Button>
          )}
        </Group>
      </Group>
    </Modal>
  );
}

/** Empty state of a volume picker: where to get the missing volumes (or which storage to enable). */
export function MissingVolumes({
  kind,
  node,
  storages,
  tab,
  what,
  open,
}: {
  kind: string;
  node: string;
  storages: { value: string }[];
  tab: string;
  what: string;
  open: (storage: string, tab: string) => void;
}) {
  if (storages.length === 0)
    return (
      <Alert color="yellow" title={`No storage on ${node} holds ${kind}`}>
        Enable the content type on a storage (Datacenter → Storage → Edit → Content) first.
      </Alert>
    );
  return (
    <Alert color="yellow" title={`No ${kind} on ${node} yet`}>
      {what} on{" "}
      {storages.map((st, i) => (
        <span key={st.value}>
          {i > 0 && ", "}
          <Anchor component="button" type="button" size="sm" onClick={() => open(st.value, tab)}>
            {st.value}
          </Anchor>
        </span>
      ))}
      ; this closes the wizard.
    </Alert>
  );
}
