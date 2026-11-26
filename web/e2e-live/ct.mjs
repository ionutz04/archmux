// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// CT: download a template in the UI, create in the wizard on amxtest1, start,
// xterm console, config change, snapshot, backup + restore, delete.
import { open, shot, api, waitTask, BASE, NODE } from "./lib.mjs";
const CTID = Number(process.env.AMX_CTID ?? 9101), RESTORED = CTID + 1;
const TPL = "debian-bookworm-default_20261118_amd64.tar.xz";
const ROOT_STORAGE = process.env.AMX_CT_STORAGE ?? "amxtest";
const { browser, page, errs } = await open();
const step = async (name, fn) => { const t = Date.now(); try { await fn(); console.log(`PASS ${name} (${Date.now() - t} ms)`); } catch (e) { console.log(`FAIL ${name}: ${e.message.split("\n")[0]}`); await shot(page, `ct-FAIL-${name.replace(/\W+/g, "_")}`); } };
const pick = async (scope, label, option) => { await scope.getByRole("textbox", { name: label, exact: true }).click(); await page.getByRole("option", typeof option === "string" ? { name: option, exact: true } : { name: option }).click(); };
const task = async (r) => { if (r.status >= 300) throw new Error(`${r.status} ${JSON.stringify(r.body)}`); if (!r.body?.upid) return; const st = await waitTask(page, r.body.upid); if (st.exitstatus !== "OK") throw new Error("task: " + st.exitstatus); };
await page.goto(`${BASE}/datacenter/summary`, { waitUntil: "networkidle" });
await step("download CT template in UI", async () => {
  const have = await api(page, "GET", `/nodes/${NODE}/storage/amxtest/content?content=vztmpl`);
  if (JSON.stringify(have.body).includes(TPL)) return console.log("  (already there)");
  await page.goto(`${BASE}/node/${NODE}/storage/amxtest/vztmpl`, { waitUntil: "networkidle" });
  await page.getByRole("button", { name: "Templates" }).click();
  const d = page.getByRole("dialog");
  const row = d.getByRole("row").filter({ hasText: TPL });
  const resp = page.waitForResponse((r) => r.url().includes("/aplinfo") && r.request().method() === "POST");
  await row.getByRole("button", { name: "Download" }).click();
  const j = await (await resp).json();
  const st = await waitTask(page, j.upid);
  if (st.exitstatus !== "OK") throw new Error(st.exitstatus);
  await page.keyboard.press("Escape");
  await shot(page, "ct-01-template");
});
await step("create CT in wizard", async () => {
  await page.goto(`${BASE}/datacenter/summary`, { waitUntil: "networkidle" });
  await page.getByRole("button", { name: "Create CT" }).first().click();
  const d = page.getByRole("dialog");
  await d.getByRole("textbox", { name: "CT ID" }).fill(String(CTID));
  await d.getByRole("textbox", { name: "Hostname" }).fill(`amxtest-ct${CTID}`);
  await d.getByLabel("Root password").fill("amxtest-pass-1");
  await d.getByRole("button", { name: "Next" }).click();
  await pick(d, "Template", `amxtest:vztmpl/${TPL}`);
  await d.getByRole("button", { name: "Next" }).click();
  await pick(d, "Storage", new RegExp(`^${ROOT_STORAGE} `));
  await d.getByRole("textbox", { name: "Root disk size (GiB)" }).fill("2");
  await d.getByRole("button", { name: "Next" }).click();
  await d.getByRole("textbox", { name: "Memory (MiB)" }).fill("512");
  await d.getByRole("button", { name: "Next" }).click();
  await pick(d, "Network", /^amxtest1/);
  await d.getByRole("textbox", { name: "IPv4/CIDR" }).fill("dhcp");
  await d.getByRole("button", { name: "Next" }).click();
  await d.getByRole("button", { name: "Next" }).click();
  await shot(page, "ct-02-wizard-confirm");
  const resp = page.waitForResponse((r) => r.url().endsWith(`/nodes/${NODE}/lxc`) && r.request().method() === "POST");
  await d.getByRole("button", { name: "Finish" }).click();
  const r = await resp; const j = await r.json();
  if (r.status() >= 300) throw new Error(`create ${r.status()} ${JSON.stringify(j)}`);
  const st = await waitTask(page, j.upid);
  if (st.exitstatus !== "OK") throw new Error("task: " + st.exitstatus);
});
await step("start CT", async () => task(await api(page, "POST", `/nodes/${NODE}/lxc/${CTID}/status/start`)));
await step("CT console (xterm) in browser", async () => {
  await page.goto(`${BASE}/node/${NODE}/lxc/${CTID}/console`, { waitUntil: "networkidle" });
  await page.locator(".xterm").first().waitFor();
  await page.waitForTimeout(2500);
  await page.locator(".xterm").first().click();
  await page.keyboard.press("Enter");
  await page.waitForTimeout(1500);
  const shell = page.getByText("Shell (attach)");
  if (await shell.count()) { await shell.first().click(); await page.waitForTimeout(2500); await page.locator(".xterm").first().click(); }
  await page.keyboard.type("echo AMX-$((40+2)); hostname\n");
  await page.waitForTimeout(2000);
  await shot(page, "ct-03-console");
  const txt = await page.locator(".xterm-rows").first().innerText();
  if (!txt.includes("AMX-42")) throw new Error("no shell output; screen: " + txt.slice(-300).replace(/\s+/g, " "));
});
await step("CT got DHCP on amxtest1", async () => {
  const t0 = Date.now();
  for (;;) {
    const r = await api(page, "GET", `/nodes/${NODE}/network/amxtest1/leases`);
    const l = (r.body || []).find((x) => (x.hostname || "").includes(`ct${CTID}`));
    if (l) { console.log("  lease:", JSON.stringify(l)); break; }
    if (Date.now() - t0 > 90000) throw new Error("no lease: " + JSON.stringify(r.body));
    await page.waitForTimeout(3000);
  }
});
await step("config change (memory 768, cores 2)", async () => {
  const cfg = (await api(page, "GET", `/nodes/${NODE}/lxc/${CTID}/config`)).body;
  const r = await api(page, "PUT", `/nodes/${NODE}/lxc/${CTID}/config`, { memory: 768, cores: 2, digest: cfg.digest });
  if (r.status >= 300) throw new Error(JSON.stringify(r.body));
  const c2 = (await api(page, "GET", `/nodes/${NODE}/lxc/${CTID}/config`)).body;
  const pend = (await api(page, "GET", `/nodes/${NODE}/lxc/${CTID}/pending`)).body;
  console.log("  memory", c2.memory, "cores", c2.cores, "pending", JSON.stringify(pend).slice(0, 200));
  await page.goto(`${BASE}/node/${NODE}/lxc/${CTID}/resources`, { waitUntil: "networkidle" });
  await shot(page, "ct-04-resources");
});
await step("snapshot + rollback", async () => {
  await task(await api(page, "POST", `/nodes/${NODE}/lxc/${CTID}/snapshot`, { name: "amxtsnap1", description: "e2e" }));
  const l = (await api(page, "GET", `/nodes/${NODE}/lxc/${CTID}/snapshot`)).body;
  if (!JSON.stringify(l).includes("amxtsnap1")) throw new Error("snapshot not listed");
  await page.goto(`${BASE}/node/${NODE}/lxc/${CTID}/snapshots`, { waitUntil: "networkidle" });
  await shot(page, "ct-05-snapshots");
  await task(await api(page, "POST", `/nodes/${NODE}/lxc/${CTID}/snapshot/amxtsnap1/rollback`));
  await task(await api(page, "DELETE", `/nodes/${NODE}/lxc/${CTID}/snapshot/amxtsnap1`));
});
let backupVol = "";
await step("backup (snapshot mode)", async () => {
  const r = await api(page, "POST", `/nodes/${NODE}/vzdump`, { vmids: [CTID], storage: "amxtest", mode: "snapshot", compress: "zstd" });
  await task(r);
  const l = (await api(page, "GET", `/nodes/${NODE}/storage/amxtest/content?content=backup`)).body;
  backupVol = l.filter((v) => v.vmid === CTID).map((v) => v.volid).pop();
  console.log("  backup", backupVol);
  if (!backupVol) throw new Error("no backup volume");
});
await step("restore to new CTID and start", async () => {
  await task(await api(page, "POST", `/nodes/${NODE}/restore`, { archive: backupVol, vmid: RESTORED, storage: ROOT_STORAGE }));
  await task(await api(page, "POST", `/nodes/${NODE}/lxc/${RESTORED}/status/start`));
  await page.waitForTimeout(3000);
  const s = (await api(page, "GET", `/nodes/${NODE}/lxc/${RESTORED}/status/current`)).body;
  console.log("  restored status", s.status);
  if (s.status !== "running") throw new Error("restored CT not running");
  await page.goto(`${BASE}/node/${NODE}/lxc/${RESTORED}/summary`, { waitUntil: "networkidle" });
  await shot(page, "ct-06-restored");
});
await step("delete CTs and backup", async () => {
  for (const id of [RESTORED, CTID]) {
    await task(await api(page, "POST", `/nodes/${NODE}/lxc/${id}/status/stop`));
    await task(await api(page, "DELETE", `/nodes/${NODE}/lxc/${id}?purge=1&destroy-unreferenced-disks=1`));
  }
  if (backupVol) await task(await api(page, "DELETE", `/nodes/${NODE}/storage/amxtest/content/${encodeURIComponent(backupVol)}`));
  const res = (await api(page, "GET", `/cluster/resources?type=vm`)).body;
  if (res.some((r) => r.vmid === CTID || r.vmid === RESTORED)) throw new Error("CT still listed");
});
console.log("ERRORS:", JSON.stringify(errs, null, 1));
await browser.close();
