// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Button, Code, Group, Modal, NumberInput, PasswordInput, ScrollArea, Select, SimpleGrid, Stack, Stepper, Switch, Text, Textarea, TextInput } from "@mantine/core";
import { useNavigate } from "react-router";
import { $api } from "../../api/client";
import type { CTConfig, CTNICConfig } from "../../api/types";
import { useActionCallbacks } from "../../lib/query";
import { useLocalNode, useNodeOptions, useStorageOptions, useVolumeOptions, useNetworkOptions } from "../../lib/options";
import { guestPath } from "../../lib/routes";
import { CTNICFields } from "./CTView";

export interface CTWizardState {
  node: string;
  vmid: number | "";
  hostname: string;
  unprivileged: boolean;
  nesting: boolean;
  password: string;
  sshKeys: string;
  template: string;
  storage: string;
  size: number;
  cores: number;
  memory: number;
  swap: number;
  net: CTNICConfig;
  nameserver: string;
  searchdomain: string;
  start: boolean;
}

export function buildCTCreateBody(s: CTWizardState): CTConfig & { ostemplate: string; password?: string; ssh_public_keys?: string; start?: boolean } {
  return JSON.parse(
    JSON.stringify({
      vmid: s.vmid === "" ? 0 : s.vmid,
      hostname: s.hostname || undefined,
      ostemplate: s.template,
      unprivileged: s.unprivileged,
      features: s.nesting ? { nesting: true } : undefined,
      password: s.password || undefined,
      ssh_public_keys: s.sshKeys.trim() || undefined,
      rootfs: { volume: `${s.storage}:${s.size}` },
      cores: s.cores,
      memory: s.memory,
      swap: s.swap,
      nets: { net0: s.net },
      nameserver: s.nameserver || undefined,
      searchdomain: s.searchdomain || undefined,
      start: s.start,
    }),
  );
}

const STEPS = ["General", "Template", "Disks", "CPU / Memory", "Network", "DNS", "Confirm"];

export default function CreateCTWizard({ node: initialNode, onClose }: { node?: string; onClose: () => void }) {
  const local = useLocalNode();
  const [s, setS] = useState<CTWizardState>({
    node: initialNode ?? "",
    vmid: "",
    hostname: "",
    unprivileged: true,
    nesting: true,
    password: "",
    sshKeys: "",
    template: "",
    storage: "",
    size: 8,
    cores: 1,
    memory: 512,
    swap: 512,
    net: { name: "eth0", network: "", ip: "dhcp" },
    nameserver: "",
    searchdomain: "",
    start: false,
  });
  const node = s.node || local || "";
  const [step, setStep] = useState(0);
  const nav = useNavigate();
  const nodes = useNodeOptions();
  const next = $api.useQuery("get", "/cluster/nextid");
  const templates = useVolumeOptions("vztmpl", node);
  const storages = useStorageOptions("rootdir", node);
  const networks = useNetworkOptions(node);
  const set = <K extends keyof CTWizardState>(k: K, v: CTWizardState[K]) => setS((p) => ({ ...p, [k]: v }));
  const eff: CTWizardState = {
    ...s,
    node,
    vmid: s.vmid === "" ? (next.data?.vmid ?? "") : s.vmid,
    storage: s.storage || storages[0]?.value || "",
    net: { ...s.net, network: s.net.network || networks[0]?.value || "" },
  };
  const body = buildCTCreateBody(eff);
  const create = $api.useMutation(
    "post",
    "/nodes/{node}/lxc",
    useActionCallbacks({
      invalidate: ["/nodes/{node}/lxc"],
      onDone: () => {
        onClose();
        if (eff.vmid) nav(guestPath("lxc", node, Number(eff.vmid)));
      },
    }),
  );
  const valid = [!!eff.vmid && !!node && (!!s.password || !!s.sshKeys.trim()), !!s.template, !!eff.storage, true, !!eff.net.network && !!eff.net.name, true, true];
  return (
    <Modal opened onClose={onClose} title="Create container" size="xl" closeOnClickOutside={false}>
      <Stepper active={step} onStepClick={setStep} size="xs" allowNextStepsSelect={false}>
        <Stepper.Step label="General">
          <SimpleGrid cols={2} mt="sm">
            <Select label="Node" data={nodes} value={node} onChange={(x) => set("node", x ?? "")} />
            <NumberInput label="CT ID" min={100} value={eff.vmid} onChange={(x) => set("vmid", x === "" ? "" : Number(x))} />
            <TextInput label="Hostname" value={s.hostname} onChange={(e) => set("hostname", e.currentTarget.value)} />
            <Group mt="lg">
              <Switch label="Unprivileged" checked={s.unprivileged} onChange={(e) => set("unprivileged", e.currentTarget.checked)} />
              <Switch label="Nesting" checked={s.nesting} onChange={(e) => set("nesting", e.currentTarget.checked)} />
            </Group>
            <PasswordInput label="Root password" value={s.password} onChange={(e) => set("password", e.currentTarget.value)} />
            <Textarea label="SSH public key(s)" autosize minRows={1} value={s.sshKeys} onChange={(e) => set("sshKeys", e.currentTarget.value)} />
          </SimpleGrid>
          <Text size="xs" c="dimmed" mt="xs">
            Set a password or at least one SSH key.
          </Text>
        </Stepper.Step>
        <Stepper.Step label="Template">
          <Select
            mt="sm"
            label="Template"
            data={templates}
            value={s.template || null}
            onChange={(x) => set("template", x ?? "")}
            searchable
            description="Download templates under a storage → CT templates → Templates"
          />
        </Stepper.Step>
        <Stepper.Step label="Disks">
          <SimpleGrid cols={2} mt="sm">
            <Select label="Storage" data={storages} value={eff.storage || null} onChange={(x) => set("storage", x ?? "")} />
            <NumberInput label="Root disk size (GiB)" min={1} value={s.size} onChange={(x) => set("size", Number(x) || 1)} />
          </SimpleGrid>
        </Stepper.Step>
        <Stepper.Step label="CPU / Memory">
          <SimpleGrid cols={3} mt="sm">
            <NumberInput label="Cores" min={1} value={s.cores} onChange={(x) => set("cores", Number(x) || 1)} />
            <NumberInput label="Memory (MiB)" min={16} step={256} value={s.memory} onChange={(x) => set("memory", Number(x) || 16)} />
            <NumberInput label="Swap (MiB)" min={0} step={256} value={s.swap} onChange={(x) => set("swap", Number(x) || 0)} />
          </SimpleGrid>
        </Stepper.Step>
        <Stepper.Step label="Network">
          <Stack mt="sm">
            <CTNICFields n={eff.net} setN={(n) => set("net", n)} node={node} />
          </Stack>
        </Stepper.Step>
        <Stepper.Step label="DNS">
          <SimpleGrid cols={2} mt="sm">
            <TextInput label="DNS domain" placeholder="use host settings" value={s.searchdomain} onChange={(e) => set("searchdomain", e.currentTarget.value)} />
            <TextInput label="DNS servers" placeholder="use host settings" value={s.nameserver} onChange={(e) => set("nameserver", e.currentTarget.value)} />
          </SimpleGrid>
        </Stepper.Step>
        <Stepper.Step label="Confirm">
          <Stack mt="sm">
            <ScrollArea h={260}>
              <Code block data-testid="ct-create-body">
                {JSON.stringify({ ...body, password: body.password ? "********" : undefined }, null, 2)}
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
