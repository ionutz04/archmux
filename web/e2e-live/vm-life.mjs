// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// VM lifecycle on VMID 9001 (created by vm-create.mjs): serial console,
// guest boot, hot-add disk + pending, resize, snapshot/rollback, clone,
// template, linked clone, backup (snapshot mode), restore + boot, delete.
import { open, shot, api, waitTask, BASE, NODE } from "./lib.mjs";
const VMID = 9001, CLONE = 9002, LINKED = 9003, RESTORED = 9004;
const { browser, page, errs } = await open();
const step = async (name, fn) => { const t = Date.now(); try { await fn(); console.log(`PASS ${name} (${Date.now() - t} ms)`); } catch (e) { console.log(`FAIL ${name}: ${e.message.split("\n")[0]}`); await shot(page, `vml-FAIL-${name.replace(/\W+/g, "_")}`); } };
const task = async (r) => { if (r.status >= 300) throw new Error(`${r.status} ${JSON.stringify(r.body)}`); if (!r.body?.upid) return r.body; const st = await waitTask(page, r.body.upid); if (st.exitstatus !== "OK") throw new Error("task: " + st.exitstatus); return st; };
const cfgOf = async (id) => (await api(page, "GET", `/nodes/${NODE}/qemu/${id}/config`)).body;
const put = async (id, body) => task(await api(page, "PUT", `/nodes/${NODE}/qemu/${id}/config`, { ...body, digest: (await cfgOf(id)).digest }));
const booted = async (id, timeoutMs = 180000) => {
  // Debian's DHCP client sends the cloud-init hostname; iPXE does not.
  const mac = (Object.values((await cfgOf(id)).nets ?? {})[0] ?? {}).mac?.toLowerCase();
  const t0 = Date.now();
  for (;;) {
    const l = (await api(page, "GET", `/nodes/${NODE}/network/amxtest1/leases`)).body ?? [];
    const hit = l.find((x) => x.mac?.toLowerCase() === mac && x.hostname);
    if (hit) return hit;
    if (Date.now() - t0 > timeoutMs) throw new Error(`VM ${id} (${mac}) did not boot to the OS: leases ${JSON.stringify(l)}`);
    await page.waitForTimeout(4000);
  }
};
await page.goto(`${BASE}/datacenter/summary`, { waitUntil: "networkidle" });
await step("guest OS boots from the imported disk", async () => console.log("  lease:", JSON.stringify(await booted(VMID))));
await step("serial console (xterm) shows the login prompt", async () => {
  await page.goto(`${BASE}/node/${NODE}/qemu/${VMID}/console`, { waitUntil: "networkidle" });
  await page.getByRole("button", { name: "Serial (xterm.js)" }).click();
  await page.locator(".xterm").first().waitFor();
  await page.waitForTimeout(2000);
  await page.locator(".xterm").first().click();
  await page.keyboard.press("Enter");
  await page.waitForTimeout(3000);
  await shot(page, "vml-01-serial");
  const txt = await page.locator(".xterm-rows").first().innerText();
  if (!/login:/i.test(txt)) throw new Error("no login prompt: " + txt.slice(-200).replace(/\s+/g, " "));
});
await step("hot-add disk + pending view", async () => {
  await put(VMID, { disks: { ...(await cfgOf(VMID)).disks, virtio1: { volume: "amxtest:1", format: "qcow2" } } });
  const c = await cfgOf(VMID);
  const p = (await api(page, "GET", `/nodes/${NODE}/qemu/${VMID}/pending`)).body;
  console.log("  virtio1:", JSON.stringify(c.disks.virtio1), "pending:", JSON.stringify(p).slice(0, 300));
  if (!c.disks.virtio1 && !JSON.stringify(p).includes("virtio1")) throw new Error("disk not added");
  await page.goto(`${BASE}/node/${NODE}/qemu/${VMID}/hardware`, { waitUntil: "networkidle" });
  await page.waitForTimeout(1000);
  await shot(page, "vml-02-hardware");
});
await step("pending change (memory 1536 while running)", async () => {
  await put(VMID, { memory: { size: 1536 } });
  const p = (await api(page, "GET", `/nodes/${NODE}/qemu/${VMID}/pending`)).body;
  console.log("  pending:", JSON.stringify(p).slice(0, 300));
  await page.goto(`${BASE}/node/${NODE}/qemu/${VMID}/hardware`, { waitUntil: "networkidle" });
  await page.waitForTimeout(1000);
  await shot(page, "vml-03-pending");
});
await step("resize scsi0 +1G", async () => {
  const before = (await cfgOf(VMID)).disks.scsi0.size;
  await task(await api(page, "POST", `/nodes/${NODE}/qemu/${VMID}/resize`, { disk: "scsi0", size: "+1G" }));
  const after = (await cfgOf(VMID)).disks.scsi0.size;
  console.log("  size", before, "->", after);
  if (!(after > before)) throw new Error("size unchanged");
});
await step("snapshot + rollback + delete snapshot", async () => {
  await task(await api(page, "POST", `/nodes/${NODE}/qemu/${VMID}/snapshot`, { name: "amxtsnap1", description: "e2e" }));
  await page.goto(`${BASE}/node/${NODE}/qemu/${VMID}/snapshots`, { waitUntil: "networkidle" });
  await page.getByText("amxtsnap1").first().waitFor();
  await shot(page, "vml-04-snapshots");
  await task(await api(page, "POST", `/nodes/${NODE}/qemu/${VMID}/snapshot/amxtsnap1/rollback`));
  const s = (await api(page, "GET", `/nodes/${NODE}/qemu/${VMID}/status/current`)).body;
  console.log("  status after rollback:", s.status);
  await task(await api(page, "DELETE", `/nodes/${NODE}/qemu/${VMID}/snapshot/amxtsnap1`));
});
let backupVol = "";
await step("backup (snapshot mode, running VM)", async () => {
  const s = (await api(page, "GET", `/nodes/${NODE}/qemu/${VMID}/status/current`)).body;
  if (s.status !== "running") await task(await api(page, "POST", `/nodes/${NODE}/qemu/${VMID}/status/start`));
  await task(await api(page, "POST", `/nodes/${NODE}/vzdump`, { vmids: [VMID], storage: "amxtest", mode: "snapshot" }));
  const l = (await api(page, "GET", `/nodes/${NODE}/storage/amxtest/content?content=backup`)).body;
  backupVol = l.filter((v) => v.vmid === VMID).map((v) => v.volid).pop();
  console.log("  backup", backupVol);
  if (!backupVol) throw new Error("no backup volume");
  await page.goto(`${BASE}/node/${NODE}/qemu/${VMID}/backup`, { waitUntil: "networkidle" });
  await shot(page, "vml-05-backup");
});
await step("stop VM, full clone, template, linked clone", async () => {
  await task(await api(page, "POST", `/nodes/${NODE}/qemu/${VMID}/status/stop`));
  await task(await api(page, "POST", `/nodes/${NODE}/qemu/${VMID}/clone`, { newid: CLONE, name: "amxtest-clone", full: true, storage: "amxtest" }));
  await task(await api(page, "POST", `/nodes/${NODE}/qemu/${CLONE}/template`));
  if (!(await cfgOf(CLONE)).template) throw new Error("not a template");
  await task(await api(page, "POST", `/nodes/${NODE}/qemu/${CLONE}/clone`, { newid: LINKED, name: "amxtest-linked", full: false }));
  const d = (await cfgOf(LINKED)).disks;
  console.log("  linked disks:", JSON.stringify(d));
  await page.goto(`${BASE}/node/${NODE}/qemu/${LINKED}/hardware`, { waitUntil: "networkidle" });
  await shot(page, "vml-06-linked");
});
await step("linked clone boots", async () => {
  await task(await api(page, "POST", `/nodes/${NODE}/qemu/${LINKED}/status/start`));
  console.log("  lease:", JSON.stringify(await booted(LINKED)));
  await task(await api(page, "POST", `/nodes/${NODE}/qemu/${LINKED}/status/stop`));
});
await step("restore backup to new VMID and boot", async () => {
  await task(await api(page, "POST", `/nodes/${NODE}/restore`, { archive: backupVol, vmid: RESTORED, storage: "amxtest", unique: true, name: "amxtest-restored" }));
  await task(await api(page, "POST", `/nodes/${NODE}/qemu/${RESTORED}/status/start`));
  console.log("  lease:", JSON.stringify(await booted(RESTORED)));
  await page.goto(`${BASE}/node/${NODE}/qemu/${RESTORED}/summary`, { waitUntil: "networkidle" });
  await shot(page, "vml-07-restored");
});
await step("delete VMs and backup", async () => {
  for (const id of [RESTORED, LINKED, CLONE, VMID]) {
    const s = (await api(page, "GET", `/nodes/${NODE}/qemu/${id}/status/current`)).body;
    if (s?.status === "running") await task(await api(page, "POST", `/nodes/${NODE}/qemu/${id}/status/stop`));
    if (s?.status) await task(await api(page, "DELETE", `/nodes/${NODE}/qemu/${id}?purge=1&destroy-unreferenced-disks=1`));
  }
  if (backupVol) await task(await api(page, "DELETE", `/nodes/${NODE}/storage/amxtest/content/${encodeURIComponent(backupVol)}`));
  const res = (await api(page, "GET", `/cluster/resources?type=vm`)).body;
  const left = res.filter((r) => r.vmid >= 9000 && r.vmid < 9200);
  if (left.length) throw new Error("left: " + JSON.stringify(left));
});
console.log("ERRORS:", JSON.stringify(errs, null, 1));
await browser.close();
