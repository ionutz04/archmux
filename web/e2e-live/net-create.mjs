// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Network: create an isolated libvirt network (amxtest1/amxtbr1) and a Linux
// bridge (amxtbr2) through the UI; the bridge goes through apply + confirm.
import { open, shot, api, BASE, NODE } from "./lib.mjs";
const { browser, page, errs } = await open();
await page.goto(`${BASE}/node/${NODE}/network`, { waitUntil: "networkidle" });
// libvirt isolated network
await page.getByRole("button", { name: "Create", exact: true }).click();
await page.getByRole("menuitem", { name: /libvirt network/ }).click();
const dlg = page.getByRole("dialog");
await dlg.getByRole("textbox", { name: "Name", exact: true }).fill("amxtest1");
await dlg.getByRole("textbox", { name: "Mode" }).click();
await page.getByRole("option", { name: "isolated", exact: true }).click();
await dlg.getByRole("textbox", { name: "Bridge name", exact: true }).fill("amxtbr1");
await dlg.getByRole("textbox", { name: "Gateway IP/CIDR", exact: true }).fill("10.251.77.1/24");
await dlg.getByRole("textbox", { name: "DHCP start", exact: true }).fill("10.251.77.100");
await dlg.getByRole("textbox", { name: "DHCP end", exact: true }).fill("10.251.77.200");
await dlg.getByRole("textbox", { name: "Comment", exact: true }).fill("archmox e2e");
await shot(page, "net-01-libvirt-dialog");
await dlg.locator("button[type=submit]").click();
await page.getByText("amxtest1").first().waitFor();
await dlg.waitFor({ state: "hidden", timeout: 15000 }).catch(async () => { console.log("BUG: create dialog still open"); await shot(page, "net-02b-dialog-open"); await page.keyboard.press("Escape"); });
await page.waitForTimeout(1000);
await shot(page, "net-02-libvirt-created");
// Linux bridge, no ports, static IP; pending -> diff -> apply -> confirm
await page.getByRole("button", { name: "Create", exact: true }).click();
await page.getByRole("menuitem", { name: "Linux bridge" }).click();
await dlg.getByRole("textbox", { name: "Name", exact: true }).fill("amxtbr2");
await dlg.getByRole("textbox", { name: "IPv4 method" }).click();
await page.getByRole("option", { name: "static", exact: true }).click();
await dlg.getByRole("textbox", { name: "IPv4/CIDR", exact: true }).fill("10.251.78.1/24");
await dlg.getByRole("textbox", { name: "Comment", exact: true }).fill("archmox e2e");
await dlg.locator("button[type=submit]").click();
await page.getByText("Pending changes").waitFor();
await dlg.waitFor({ state: "hidden", timeout: 15000 }).catch(async () => { console.log("BUG: bridge dialog still open"); await page.keyboard.press("Escape"); });
await page.waitForTimeout(1000);
const diff = await api(page, "GET", `/nodes/${NODE}/network/diff`);
console.log("DIFF:\n" + diff.body);
await shot(page, "net-03-bridge-pending");
const bad = String(diff.body).split("\n").filter((l) => /^[+-]/.test(l) && !/amxtbr2|^(\+\+\+|---)/.test(l));
if (bad.length) { console.log("UNEXPECTED DIFF LINES, not applying:\n" + bad.join("\n")); process.exit(2); }
await page.getByRole("textbox", { name: "Auto-revert after (s)", exact: true }).fill("60");
await page.getByRole("button", { name: "Apply configuration" }).click();
await page.getByText("Apply network configuration").waitFor();
await shot(page, "net-04-apply-countdown");
await page.getByText("Confirmed").first().waitFor({ timeout: 90000 });
await shot(page, "net-05-confirmed");
await page.getByRole("button", { name: "Close" }).click();
await page.waitForTimeout(1500);
await shot(page, "net-06-list");
console.log("ERRORS:", JSON.stringify(errs, null, 1));
await browser.close();
