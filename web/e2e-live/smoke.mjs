// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Live UI smoke: every main page, console errors, screenshots.
import { chromium } from "@playwright/test";
const BASE = process.env.AMX_URL ?? "https://omarchyhq.tailf118d9.ts.net:8006";
const OUT = process.env.AMX_OUT ?? "/tmp/amx-shots";
const node = "omarchyhq";
const pages = [
  ...["summary","cluster","options","storage","backup","apply","tasks","users","groups","roles","acl","tokens","pools","realms","firewall","fwgroups","ipsets"].map(t => `/datacenter/${t}`),
  ...["summary","shell","services","network","dns","time","journal","updates","disks","firewall","adopt","tasks"].map(t => `/node/${node}/${t}`),
  ...["summary","console","hardware","cloudinit","options","snapshots","backup","firewall","tasks"].map(t => `/node/${node}/qemu/100/${t}`),
  `/node/${node}/storage/local/summary`, `/node/${node}/storage/libvirt-images/summary`,
  `/node/${node}/network/default/summary`, `/node/${node}/network/sportradar/summary`,
];
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium" });
const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
const page = await ctx.newPage();
let errs = [];
page.on("console", m => { if (m.type() === "error") errs.push(m.text()); });
page.on("pageerror", e => errs.push("pageerror: " + e.message));
page.on("response", r => { if (r.status() >= 400 && r.url().includes("/api/")) errs.push(`HTTP ${r.status()} ${r.request().method()} ${r.url()}`); });
let fail = 0;
for (const p of pages) {
  errs = [];
  await page.goto(BASE + p, { waitUntil: "networkidle" }).catch(e => errs.push("goto: " + e.message));
  await page.waitForTimeout(p.endsWith("/console") || p.endsWith("/shell") ? 3500 : 1200);
  const name = p.replace(/^\//, "").replace(/\//g, "_");
  await page.screenshot({ path: `${OUT}/${name}.png` });
  const boundary = await page.getByText(/something went wrong/i).count();
  if (boundary) errs.push("error boundary shown");
  console.log(`${errs.length ? "FAIL" : "ok  "} ${p}${errs.length ? "\n      " + errs.join("\n      ") : ""}`);
  if (errs.length) fail++;
}
// Resource tree
await page.goto(BASE + "/datacenter/summary", { waitUntil: "networkidle" });
await page.waitForTimeout(1500);
const nav = await page.locator("nav, aside").first().innerText().catch(() => "");
console.log("TREE:\n" + nav);
await browser.close();
process.exit(fail ? 1 : 0);
