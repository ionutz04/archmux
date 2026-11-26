// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// VM: create through the wizard from the imported Debian cloud image on
// the isolated amxtest1 network, set cloud-init, start, noVNC + serial console.
import { open, shot, api, waitTask, BASE, NODE } from "./lib.mjs";
const VMID = Number(process.env.AMX_VMID ?? 9001);
const { browser, page, errs } = await open();
const step = async (name, fn) => { const t = Date.now(); try { await fn(); console.log(`PASS ${name} (${Date.now() - t} ms)`); } catch (e) { console.log(`FAIL ${name}: ${e.message.split("\n")[0]}`); await shot(page, `vm-FAIL-${name.replace(/\W+/g, "_")}`); } };
const pick = async (scope, label, option) => { await scope.getByRole("textbox", { name: label, exact: true }).click(); await page.getByRole("option", typeof option === "string" ? { name: option, exact: true } : { name: option }).click(); };
await page.goto(`${BASE}/datacenter/summary`, { waitUntil: "networkidle" });
await step("create VM in wizard", async () => {
  await page.getByRole("button", { name: "Create VM" }).first().click();
  const d = page.getByRole("dialog");
  await d.getByRole("textbox", { name: "VM ID" }).fill(String(VMID));
  await d.getByRole("textbox", { name: "Name", exact: true }).fill(`amxtest-vm${VMID}`);
  await d.getByRole("button", { name: "Next" }).click();
  await d.getByText("Import disk image").click();
  await pick(d, "Image to import as the first disk", "amxtest:import/debian-12-genericcloud-amd64.qcow2");
  await d.getByRole("button", { name: "Next" }).click(); // System
  await d.getByRole("button", { name: "Next" }).click(); // Disks
  await pick(d, "Storage", /^amxtest /);
  await d.getByRole("button", { name: "Next" }).click(); // CPU
  await d.getByRole("textbox", { name: "Cores" }).fill("1");
  await d.getByRole("button", { name: "Next" }).click(); // Memory
  await d.getByRole("textbox", { name: "Memory (MiB)" }).fill("1024");
  await d.getByRole("button", { name: "Next" }).click(); // Network
  await pick(d, "Network", /^amxtest1/);
  await d.getByRole("button", { name: "Next" }).click(); // Confirm
  await shot(page, "vm-01-wizard-confirm");
  console.log("  body:", (await d.getByTestId("vm-create-body").innerText()).replace(/\s+/g, " "));
  const resp = page.waitForResponse((r) => r.url().endsWith(`/nodes/${NODE}/qemu`) && r.request().method() === "POST");
  await d.getByRole("button", { name: "Finish" }).click();
  const r = await resp;
  const j = await r.json();
  if (r.status() >= 300) throw new Error(`create ${r.status()} ${JSON.stringify(j)}`);
  const st = await waitTask(page, j.upid);
  if (st.exitstatus !== "OK") throw new Error("task: " + st.exitstatus);
});
await step("cloud-init settings in UI", async () => {
  await page.goto(`${BASE}/node/${NODE}/qemu/${VMID}/cloudinit`, { waitUntil: "networkidle" });
  await page.getByRole("textbox", { name: "User", exact: true }).fill("amxtest");
  await page.getByLabel("Password", { exact: true }).fill("amxtest-pass-1");
  await page.getByRole("textbox", { name: "net0 IPv4" }).fill("dhcp");
  await page.getByRole("button", { name: "Save" }).click();
  await page.getByRole("tab", { name: "user-data" }).waitFor();
  await page.waitForTimeout(1000);
  await shot(page, "vm-02-cloudinit");
});
await step("add serial0 (config change while stopped)", async () => {
  const cfg = (await api(page, "GET", `/nodes/${NODE}/qemu/${VMID}/config`)).body;
  const r = await api(page, "PUT", `/nodes/${NODE}/qemu/${VMID}/config`, { serials: { serial0: "pty" }, digest: cfg.digest });
  if (r.status >= 300) throw new Error(JSON.stringify(r.body));
  if (r.body?.upid) await waitTask(page, r.body.upid);
});
await step("start VM", async () => {
  const r = await api(page, "POST", `/nodes/${NODE}/qemu/${VMID}/status/start`);
  const st = await waitTask(page, r.body.upid);
  if (st.exitstatus !== "OK") throw new Error(st.exitstatus);
});
await step("noVNC console connects", async () => {
  await page.goto(`${BASE}/node/${NODE}/qemu/${VMID}/console`, { waitUntil: "networkidle" });
  await page.locator("canvas").first().waitFor({ timeout: 20000 });
  await page.waitForTimeout(5000);
  await shot(page, "vm-03-novnc");
  const txt = await page.locator("main, body").first().innerText();
  if (/disconnected|failed|error/i.test(txt.split("\n").slice(0, 40).join(" "))) console.log("  console page text hints at a problem");
  const box = await page.locator("canvas").first().boundingBox();
  if (!box || box.width < 200) throw new Error("no VNC framebuffer");
});
await step("DHCP lease on amxtest1", async () => {
  const t0 = Date.now();
  for (;;) {
    const r = await api(page, "GET", `/nodes/${NODE}/network/amxtest1/leases`);
    if (Array.isArray(r.body) && r.body.length) { console.log("  lease:", JSON.stringify(r.body)); break; }
    if (Date.now() - t0 > 120000) throw new Error("no lease after 120 s");
    await page.waitForTimeout(3000);
  }
  await page.goto(`${BASE}/node/${NODE}/network/amxtest1/summary`, { waitUntil: "networkidle" });
  await page.waitForTimeout(1000);
  await shot(page, "vm-04-leases");
});
console.log("ERRORS:", JSON.stringify(errs, null, 1));
await browser.close();
