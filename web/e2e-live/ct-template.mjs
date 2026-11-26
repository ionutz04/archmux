// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Template UX re-check on a live install: the Create CT wizard on a node with
// no container templates shows the empty state, downloads a template inline
// (auto-selected), creates and starts an unprivileged CT, then removes the CT,
// the template and the throwaway network again. Also checks that `local` has
// the `import` content type and that Datacenter > Options saves a no-op.
// Env: AMX_CTID (default 9150), AMX_TPL (default alpine-3.22-default_...).
import { open, shot, api, waitTask, BASE, NODE } from "./lib.mjs";
const CTID = Number(process.env.AMX_CTID ?? 9150);
const TPL = process.env.AMX_TPL ?? "alpine-3.22-default_20261117_amd64.tar.xz";
const VOLID = `local:vztmpl/${TPL}`;
const NET = "amxtest1";
const { browser, page, errs } = await open();
let failed = 0;
const step = async (name, fn) => { const t = Date.now(); try { await fn(); console.log(`PASS ${name} (${Date.now() - t} ms)`); } catch (e) { failed++; console.log(`FAIL ${name}: ${e.message.split("\n")[0]}`); await shot(page, `tpl-FAIL-${name.replace(/\W+/g, "_")}`); } };
const ok = (r, what) => { if (r.status >= 300) throw new Error(`${what}: ${r.status} ${JSON.stringify(r.body)}`); return r.body; };
const task = async (r, what) => { const b = ok(r, what); if (!b?.upid) return; const st = await waitTask(page, b.upid); if (st.exitstatus !== "OK") throw new Error(`${what} task: ${st.exitstatus}`); };
const pick = async (scope, label, option) => { await scope.getByRole("textbox", { name: label, exact: true }).click(); await page.getByRole("option", { name: option }).first().click(); };

await page.goto(`${BASE}/datacenter/summary`, { waitUntil: "networkidle" });
const before = ok(await api(page, "GET", `/nodes/${NODE}/storage/local/content?content=vztmpl`), "list templates");
console.log(`templates before: ${before.length}`);

await step("local storage has import content (migration)", async () => {
  const s = ok(await api(page, "GET", "/storage/local"), "storage local");
  if (!s.content.includes("import")) throw new Error("content: " + s.content.join(","));
  await page.goto(`${BASE}/node/${NODE}/storage/local/summary`, { waitUntil: "networkidle" });
  await shot(page, "tpl-01-local-storage");
});

await step("Datacenter Options loads and saves a no-op", async () => {
  const a = ok(await api(page, "GET", "/cluster/options"), "options");
  await page.goto(`${BASE}/datacenter/options`, { waitUntil: "networkidle" });
  await page.getByLabel("MAC address prefix").waitFor();
  await shot(page, "tpl-02-options");
  const put = page.waitForResponse((r) => r.url().endsWith("/api/v1/cluster/options") && r.request().method() === "PUT");
  await page.getByRole("button", { name: "Save", exact: true }).first().click();
  const r = await put;
  if (r.status() >= 300) throw new Error(`PUT ${r.status()} ${await r.text()}`);
  await page.getByText("Options saved").waitFor();
  const b = ok(await api(page, "GET", "/cluster/options"), "options");
  const strip = (o) => JSON.stringify({ ...o, digest: undefined });
  if (strip(a) !== strip(b)) throw new Error(`options changed: ${strip(a)} -> ${strip(b)}`);
});

// A browser on the node drops in-flight requests when a bridge appears or
// goes (ERR_NETWORK_CHANGED): judge network steps by the resulting list.
const hasNet = async () => { for (let i = 0; ; i++) { try { return ok(await api(page, "GET", `/nodes/${NODE}/network`), "networks").some((n) => n.id === NET); } catch (e) { if (i > 5) throw e; await page.waitForTimeout(1000); } } };
const tolerant = async (fn) => { try { return await fn(); } catch (e) { if (!/Failed to fetch/.test(e.message)) throw e; await page.waitForTimeout(2000); } };
await step(`create throwaway network ${NET}`, async () => {
  await tolerant(async () => ok(await api(page, "POST", `/nodes/${NODE}/network`, { id: NET, type: "libvirt", autostart: true, comments: "archmox e2e", libvirt: { forward: "isolated", bridge: "amxtbr1", cidr: "10.251.77.1/24", dhcp_range: ["10.251.77.100", "10.251.77.200"] } }), "network create"));
  if (!(await hasNet())) throw new Error(`${NET} not created`);
});

await step("wizard: empty state, inline download, auto-select, create", async () => {
  await page.goto(`${BASE}/datacenter/summary`, { waitUntil: "networkidle" });
  await page.getByRole("button", { name: "Create CT" }).first().click();
  const d = page.getByRole("dialog", { name: "Create container" });
  await d.getByRole("textbox", { name: "CT ID" }).fill(String(CTID));
  await d.getByRole("textbox", { name: "Hostname" }).fill(`amxtest-ct${CTID}`);
  await d.getByLabel("Root password").fill("amxtest-pass-1");
  if (!(await d.getByRole("switch", { name: "Unprivileged" }).isChecked())) throw new Error("unprivileged not default");
  await d.getByRole("button", { name: "Next" }).click();
  if (before.length === 0) {
    await d.getByTestId("no-templates").waitFor();
    if (await d.getByRole("button", { name: "Next" }).isEnabled()) throw new Error("Next enabled without a template");
  }
  await shot(page, "tpl-03-wizard-empty");
  await d.getByRole("button", { name: "Download template…" }).click();
  await d.getByLabel("Search").fill("alpine-3.22-default");
  await shot(page, "tpl-04-wizard-catalogue");
  await d.getByRole("button", { name: `Download ${TPL}` }).click();
  await d.getByTestId("template-downloading").waitFor();
  await shot(page, "tpl-05-wizard-downloading");
  await page.waitForFunction(([v]) => [...document.querySelectorAll("input")].some((i) => i.value === v), [VOLID], { timeout: 300000 });
  if (!(await d.getByRole("button", { name: "Next" }).isEnabled())) throw new Error("Next disabled after download");
  await shot(page, "tpl-06-wizard-selected");
  await d.getByRole("button", { name: "Next" }).click();
  await pick(d, "Storage", /^local\b/);
  await d.getByRole("textbox", { name: "Root disk size (GiB)" }).fill("1");
  await d.getByRole("button", { name: "Next" }).click();
  await d.getByRole("textbox", { name: "Memory (MiB)" }).fill("256");
  await d.getByRole("button", { name: "Next" }).click();
  await pick(d, "Network", new RegExp(`^${NET}`));
  await d.getByRole("textbox", { name: "IPv4/CIDR" }).fill("dhcp");
  await d.getByRole("button", { name: "Next" }).click();
  await d.getByRole("button", { name: "Next" }).click();
  await shot(page, "tpl-07-wizard-confirm");
  const resp = page.waitForResponse((r) => r.url().endsWith(`/nodes/${NODE}/lxc`) && r.request().method() === "POST");
  await d.getByRole("button", { name: "Finish" }).click();
  const r = await resp; const j = await r.json();
  if (r.status() >= 300) throw new Error(`create ${r.status()} ${JSON.stringify(j)}`);
  if (j.upid) { const st = await waitTask(page, j.upid); if (st.exitstatus !== "OK") throw new Error("task: " + st.exitstatus); }
  const cfg = ok(await api(page, "GET", `/nodes/${NODE}/lxc/${CTID}/config`), "config");
  if (!cfg.unprivileged) throw new Error("CT is privileged");
});

await step("start CT", async () => {
  await task(await api(page, "POST", `/nodes/${NODE}/lxc/${CTID}/status/start`), "start");
  const st = ok(await api(page, "GET", `/nodes/${NODE}/lxc/${CTID}/status/current`), "status");
  if (st.status !== "running") throw new Error("status " + st.status);
  await page.goto(`${BASE}/node/${NODE}/lxc/${CTID}/summary`, { waitUntil: "networkidle" });
  await shot(page, "tpl-08-ct-running");
});

// Cleanup: always runs.
await step("stop + delete CT", async () => {
  const st = await api(page, "GET", `/nodes/${NODE}/lxc/${CTID}/status/current`);
  if (st.status === 404) return;
  if (st.body?.status === "running") await task(await api(page, "POST", `/nodes/${NODE}/lxc/${CTID}/status/stop`), "stop");
  await task(await api(page, "DELETE", `/nodes/${NODE}/lxc/${CTID}`), "delete");
});
await step("delete downloaded template", async () => {
  if (before.some((v) => v.volid === VOLID)) return console.log("  (was there before, kept)");
  const r = await api(page, "DELETE", `/nodes/${NODE}/storage/local/content/${encodeURIComponent(VOLID)}`);
  if (r.status !== 404) await task(r, "template delete");
});
await step(`remove network ${NET}`, async () => {
  await tolerant(async () => { const r = await api(page, "DELETE", `/nodes/${NODE}/network/${NET}`); if (r.status !== 404) ok(r, "network delete"); });
  if (await hasNet()) throw new Error(`${NET} still listed`);
});
await step("host back to prior state", async () => {
  const after = ok(await api(page, "GET", `/nodes/${NODE}/storage/local/content?content=vztmpl`), "list templates");
  if (after.length !== before.length) throw new Error(`templates ${before.length} -> ${after.length}`);
  const cts = ok(await api(page, "GET", `/nodes/${NODE}/lxc`), "lxc");
  if (cts.some((c) => c.vmid === CTID)) throw new Error(`CT ${CTID} still listed`);
});
console.log(errs.length ? "browser errors:\n  " + errs.join("\n  ") : "no browser errors");
await browser.close();
process.exit(failed ? 1 : 0);
