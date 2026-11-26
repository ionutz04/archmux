// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Storage: add a dir storage (amxtest), download a cloud image with a
// checksum, upload an ISO with a checksum, list content, allocate + free.
import { open, shot, api, waitTask, BASE, NODE } from "./lib.mjs";
const ISO = process.env.AMX_ISO, ISO_SHA = process.env.AMX_ISO_SHA, IMG_SHA = process.env.AMX_IMG_SHA;
const { browser, page, errs } = await open();
const gotoTab = async (tab, label) => {
  await page.goto(`${BASE}/node/${NODE}/storage/amxtest/${tab}`, { waitUntil: "networkidle" });
  if (!page.url().endsWith("/" + tab)) { console.log(`  BUG: deep link /${tab} landed on ${page.url().split("/").pop()}`); await page.getByText(label, { exact: true }).first().click(); await page.waitForLoadState("networkidle"); }
};
const step = async (name, fn) => { const t = Date.now(); try { await fn(); console.log(`PASS ${name} (${Date.now() - t} ms)`); } catch (e) { console.log(`FAIL ${name}: ${e.message.split("\n")[0]}`); await shot(page, "storage-FAIL-" + name.replace(/\W+/g, "_")); } };
await step("add dir storage in UI", async () => {
  await page.goto(`${BASE}/datacenter/summary`, { waitUntil: "networkidle" });
  if ((await api(page, "GET", "/storage/amxtest")).status === 200) { console.log("  (already exists)"); return; }
  await page.goto(`${BASE}/datacenter/storage`, { waitUntil: "networkidle" });
  await page.getByRole("button", { name: "Add", exact: true }).click();
  const d = page.getByRole("dialog");
  await d.getByRole("textbox", { name: "ID", exact: true }).fill("amxtest");
  await d.getByRole("textbox", { name: "Directory", exact: true }).fill("/var/lib/archmox-test/e2e-amxtest");
  await d.getByRole("textbox", { name: "Content" }).click({ force: true });
  for (const o of ["Disk image", "Container", "ISO image", "Container template", "Backup", "Snippets", "Import"]) {
    const opt = page.getByRole("option", { name: o, exact: true });
    if ((await opt.getAttribute("aria-selected")) !== "true") await opt.click();
  }
  await page.keyboard.press("Escape");
  await shot(page, "storage-01-add-dialog");
  await d.getByRole("button", { name: "Add", exact: true }).click();
  await d.waitFor({ state: "hidden" });
  await page.getByText("amxtest", { exact: true }).first().waitFor();
  await shot(page, "storage-02-list");
});
await step("download cloud image (sha512) via URL", async () => {
  await gotoTab("import", "Import");
  await page.getByRole("button", { name: "Download from URL" }).click();
  const d = page.getByRole("dialog");
  await d.getByRole("textbox", { name: "URL" }).fill("https://cloud.debian.org/images/cloud/bookworm/latest/debian-12-genericcloud-amd64.qcow2");
  await d.getByRole("textbox", { name: "Hash algorithm" }).click();
  await page.getByRole("option", { name: "sha512" }).click();
  await d.getByRole("textbox", { name: "Checksum (optional)" }).fill(IMG_SHA);
  await shot(page, "storage-03-download-dialog");
  const resp = page.waitForResponse((r) => r.url().includes("/download-url"));
  await d.getByRole("button", { name: "Download" }).click();
  const r = await (await resp).json();
  console.log("  download upid", r.upid);
  const st = await waitTask(page, r.upid, 900000);
  if (st.exitstatus !== "OK") throw new Error("task " + st.exitstatus);
  await page.reload({ waitUntil: "networkidle" });
  await page.getByText("debian-12-genericcloud-amd64.qcow2").first().waitFor();
  await shot(page, "storage-04-import-listed");
});
await step("download with wrong checksum is refused", async () => {
  const r = await api(page, "POST", `/nodes/${NODE}/storage/amxtest/download-url`, { url: "https://cloud.debian.org/images/cloud/bookworm/latest/SHA512SUMS", filename: "amxtest-bad.qcow2", content: "import", checksum: "00".repeat(32), checksum_algorithm: "sha256" });
  if (!r.body.upid) throw new Error("no task: " + JSON.stringify(r.body));
  const st = await waitTask(page, r.body.upid);
  console.log("  bad checksum task:", st.exitstatus);
  if (st.exitstatus === "OK") throw new Error("bad checksum accepted");
  const l = await api(page, "GET", `/nodes/${NODE}/storage/amxtest/content?content=import`);
  if (JSON.stringify(l.body).includes("amxtest-bad")) throw new Error("bad file left behind");
});
await step("upload ISO with sha256 in UI", async () => {
  await gotoTab("iso", "ISO images");
  await page.getByRole("button", { name: "Upload" }).click();
  const d = page.getByRole("dialog");
  const [fc] = await Promise.all([page.waitForEvent("filechooser"), d.getByRole("button", { name: /File|Select file/ }).first().click()]);
  await fc.setFiles(ISO);
  await d.getByRole("textbox", { name: "Checksum (optional)" }).fill(ISO_SHA);
  await shot(page, "storage-05-upload-dialog");
  await d.getByRole("button", { name: "Upload" }).click();
  await d.waitFor({ state: "hidden", timeout: 60000 });
  await page.getByText("amxtest-small.iso").first().waitFor();
  await shot(page, "storage-06-iso-listed");
});
await step("allocate and free a disk", async () => {
  await gotoTab("images", "VM disks");
  await page.getByRole("button", { name: "Allocate disk" }).click();
  const d = page.getByRole("dialog");
  await d.getByRole("textbox", { name: "Owner VMID" }).fill("9199");
  await d.getByRole("textbox", { name: "Size (GiB)" }).fill("1");
  await d.locator("button[type=submit]").click();
  await d.waitFor({ state: "hidden" });
  await page.getByText(/vm-9199-disk/).first().waitFor();
  await shot(page, "storage-07-allocated");
  const l = await api(page, "GET", `/nodes/${NODE}/storage/amxtest/content?content=images`);
  const vol = l.body.find((v) => v.vmid === 9199);
  console.log("  allocated", vol.volid, vol.size);
  const del = await api(page, "DELETE", `/nodes/${NODE}/storage/amxtest/content/${encodeURIComponent(vol.volid)}`);
  if (del.body?.upid) await waitTask(page, del.body.upid);
  const l2 = await api(page, "GET", `/nodes/${NODE}/storage/amxtest/content?content=images`);
  if (l2.body.some((v) => v.vmid === 9199)) throw new Error("not freed");
});
console.log("ERRORS:", JSON.stringify(errs, null, 1));
await browser.close();
