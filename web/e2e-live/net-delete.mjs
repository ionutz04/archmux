// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Network cleanup through the UI: remove the Linux bridge amxtbr2 (pending,
// then apply + confirm) and the libvirt network amxtest1 (immediate).
import { open, shot, api, BASE, NODE } from "./lib.mjs";
const { browser, page, errs } = await open();
const step = async (name, fn) => { try { await fn(); console.log(`PASS ${name}`); } catch (e) { console.log(`FAIL ${name}: ${e.message.split("\n")[0]}`); await shot(page, `netdel-FAIL-${name.replace(/\W+/g, "_")}`); } };
const remove = async (id) => {
  await page.goto(`${BASE}/node/${NODE}/network`, { waitUntil: "networkidle" });
  await page.getByRole("row").filter({ hasText: id }).first().click();
  await page.getByRole("button", { name: "Remove", exact: true }).click();
  await page.getByRole("dialog").getByRole("button", { name: /Remove|Confirm|OK|Yes/ }).last().click();
  await page.waitForTimeout(1500);
};
await step("remove bridge amxtbr2 (pending) and apply with confirm", async () => {
  await remove("amxtbr2");
  await page.getByText("Pending changes").waitFor();
  await shot(page, "netdel-01-pending");
  await page.getByLabel("Auto-revert after (s)").fill("60");
  await page.getByRole("button", { name: "Apply configuration" }).click();
  await page.getByText("Apply network configuration").waitFor();
  await page.getByRole("alert").filter({ hasText: "Confirmed" }).waitFor({ timeout: 90000 });
  await shot(page, "netdel-02-confirmed");
  await page.getByRole("button", { name: "Close" }).click();
  const l = (await api(page, "GET", `/nodes/${NODE}/network`)).body;
  if (l.some((n) => n.id === "amxtbr2")) throw new Error("amxtbr2 still listed");
});
await step("remove libvirt network amxtest1", async () => {
  await remove("amxtest1");
  const t0 = Date.now();
  for (;;) {
    const l = (await api(page, "GET", `/nodes/${NODE}/network`)).body;
    if (!l.some((n) => n.id === "amxtest1")) break;
    if (Date.now() - t0 > 20000) throw new Error("amxtest1 still listed");
    await page.waitForTimeout(1000);
  }
  await page.reload({ waitUntil: "networkidle" });
  await shot(page, "netdel-03-list");
});
console.log("ERRORS:", JSON.stringify(errs, null, 1));
await browser.close();
