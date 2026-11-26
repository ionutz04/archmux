// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { describe, expect, it } from "vitest";
import { buildServerTree } from "../layout/ResourceTree";
import { hasPriv } from "../auth/AuthContext";
import { hardwareRows } from "../pages/vm/Hardware";
import { snapshotTree } from "../pages/vm/Snapshots";
import { buildVMCreateBody, defaultVMWizard } from "../pages/vm/CreateVMWizard";
import { buildCTCreateBody } from "../pages/ct/CreateCTWizard";
import { resourcePath } from "./routes";
import { EVENT_INVALIDATIONS, EVENT_TYPES } from "./events";

describe("resource tree", () => {
  it("groups resources under nodes, VMs first by id", () => {
    const tree = buildServerTree([
      { id: "storage/n1/local", type: "storage", node: "n1", storage: "local" },
      { id: "qemu/101", type: "qemu", node: "n1", vmid: 101 },
      { id: "node/n1", type: "node", node: "n1" },
      { id: "lxc/100", type: "lxc", node: "n1", vmid: 100 },
      { id: "qemu/100", type: "qemu", node: "n1", vmid: 100 },
      { id: "qemu/200", type: "qemu", node: "gone", vmid: 200 },
    ]);
    expect(tree.map((t) => t.node.node)).toEqual(["n1", "gone"]);
    expect(tree[0].children.map((c) => c.id)).toEqual(["qemu/100", "qemu/101", "lxc/100", "storage/n1/local"]);
    expect(tree[1].node.status).toBe("unknown");
  });

  it("routes resources", () => {
    expect(resourcePath({ type: "qemu", node: "n1", vmid: 100 })).toBe("/node/n1/qemu/100/summary");
    expect(resourcePath({ id: "storage/n1/local", type: "storage", node: "n1", storage: "local" })).toBe("/node/n1/storage/local/summary");
    expect(resourcePath({ id: "network/n1/default", type: "network", node: "n1" })).toBe("/node/n1/network/default/summary");
  });
});

describe("permissions", () => {
  it("walks up the path", () => {
    const me = { userid: "a@pam", permissions: { "/": ["Sys.Audit"], "/vms/100": ["VM.Console"] } };
    expect(hasPriv(me, "/vms/100", "VM.Console")).toBe(true);
    expect(hasPriv(me, "/vms/100", "Sys.Audit")).toBe(false); // the more specific level wins
    expect(hasPriv(me, "/storage/local", "Sys.Audit")).toBe(true);
    expect(hasPriv({ userid: "root@pam" }, "/x", "Anything")).toBe(true);
  });
});

describe("hardware rows", () => {
  it("flattens a VM config", () => {
    const rows = hardwareRows({
      memory: { size: 4096, balloon: 1024 },
      cpu: { sockets: 2, cores: 4, type: "host" },
      disks: { sata0: { volume: "local:iso/x.iso", media: "cdrom" }, scsi0: { volume: "local:100/d.qcow2", size: 32 * 1024 ** 3, discard: true } },
      nets: { net0: { model: "virtio", network: "default", mac: "52:54:00:00:00:01", firewall: true } },
    });
    const byKey = Object.fromEntries(rows.map((r) => [r.key, r]));
    expect(byKey.memory.value).toBe("4 GiB [balloon=1 GiB]");
    expect(byKey.cpu.value).toContain("8 (2 sockets, 4 cores) [host]");
    expect(byKey["disks.scsi0"].value).toBe("local:100/d.qcow2,size=32GiB,discard=on");
    expect(byKey["disks.sata0"].kind).toBe("cdrom");
    expect(byKey["nets.net0"].value).toBe("virtio=52:54:00:00:00:01,network=default,firewall=1");
    // sata before scsi (Proxmox order: ide, sata, scsi, virtio)
    expect(rows.findIndex((r) => r.key === "disks.sata0")).toBeLessThan(rows.findIndex((r) => r.key === "disks.scsi0"));
  });
});

describe("snapshot tree", () => {
  it("orders by parent with NOW last", () => {
    const rows = snapshotTree([
      { name: "current", current: true, parent: "b" },
      { name: "b", parent: "a", snaptime: "2026-01-02" },
      { name: "a", snaptime: "2026-01-01" },
      { name: "c", parent: "a", snaptime: "2026-01-03" },
    ]);
    expect(rows.map(([s, d]) => `${s.name}:${d}`)).toEqual(["a:0", "b:1", "current:2", "c:1"]);
  });
});

describe("create bodies", () => {
  it("builds the VM create request", () => {
    const body = buildVMCreateBody({ ...defaultVMWizard("n1"), vmid: 120, name: "web", iso: "local:iso/arch.iso", diskStorage: "local", network: "default" });
    expect(body).toEqual({
      vmid: 120,
      name: "web",
      ostype: "l26",
      machine: "q35",
      bios: "seabios",
      cpu: { sockets: 1, cores: 2, type: "host" },
      memory: { size: 2048 },
      disks: {
        scsi0: { volume: "local:32", format: "qcow2", cache: "none", discard: true, iothread: true },
        ide2: { volume: "local:iso/arch.iso", media: "cdrom" },
      },
      nets: { net0: { model: "virtio", network: "default" } },
      display: { type: "std" },
      agent: { enabled: true },
      boot: { order: ["scsi0", "ide2", "net0"], onboot: false },
      start: false,
    });
  });

  it("adds EFI/TPM and import_from", () => {
    const body = buildVMCreateBody({ ...defaultVMWizard("n1"), vmid: 121, media: "import", importFrom: "local:import/cloud.qcow2", bios: "ovmf", tpm: true, diskStorage: "local", noNetwork: true });
    expect(body.import_from).toBe("local:import/cloud.qcow2");
    // the server needs exactly one "<storage>:0" disk for the import, and it
    // must be the boot device
    expect(body.disks?.scsi0?.volume).toBe("local:0");
    expect(body.boot?.order?.[0]).toBe("scsi0");
    expect(body.efidisk).toEqual({ volume: "local:1" });
    expect(body.tpm).toEqual({ version: "2.0", volume: "local:1" });
    expect(body.nets).toEqual({});
    expect(body.boot?.order).toEqual(["scsi0"]);
  });

  it("builds the CT create request", () => {
    const body = buildCTCreateBody({
      node: "n1",
      vmid: 130,
      hostname: "ct",
      unprivileged: true,
      nesting: true,
      password: "pw",
      sshKeys: "",
      template: "local:vztmpl/debian.tar.xz",
      storage: "local",
      size: 8,
      cores: 1,
      memory: 512,
      swap: 0,
      net: { name: "eth0", network: "default", ip: "dhcp" },
      nameserver: "",
      searchdomain: "",
      start: true,
    });
    expect(body).toMatchObject({ vmid: 130, ostemplate: "local:vztmpl/debian.tar.xz", rootfs: { volume: "local:8" }, features: { nesting: true }, password: "pw", start: true });
  });
});

describe("events", () => {
  it("maps every documented event type to query invalidations", () => {
    for (const t of EVENT_TYPES) expect(EVENT_INVALIDATIONS[t]?.length).toBeGreaterThan(0);
  });
});
