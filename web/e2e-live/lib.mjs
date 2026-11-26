// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Shared helpers for the live (real install) browser checks used for
// docs/E2E-REPORT.md. They drive the real UI through tailscale serve as the
// logged-in tailnet user and create/delete only throwaway objects (VMIDs
// 9000-9199, amxtest*/amxtbr* names). Not part of `make check`.
//   AMX_OUT=<dir> node e2e-live/smoke.mjs        every page, console errors
//   net-create, storage, vm-create, vm-life, ct, net-delete: in that order
// Env: AMX_URL (default https://omarchyhq.tailf118d9.ts.net:8006), AMX_NODE,
// AMX_OUT (screenshots), AMX_ISO/AMX_ISO_SHA/AMX_IMG_SHA (storage.mjs),
// AMX_CT_STORAGE (ct.mjs; a btrfs storage for snapshots).
import { chromium } from "@playwright/test";
export const BASE = process.env.AMX_URL ?? "https://omarchyhq.tailf118d9.ts.net:8006";
export const OUT = process.env.AMX_OUT ?? "/tmp/amx-shots";
export const NODE = process.env.AMX_NODE ?? "omarchyhq";
export async function open() {
  const browser = await chromium.launch({ executablePath: "/usr/bin/chromium" });
  const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const page = await ctx.newPage();
  const errs = [];
  page.on("console", (m) => { if (m.type() === "error") errs.push(m.text()); });
  page.on("pageerror", (e) => errs.push("pageerror: " + e.message));
  page.on("response", (r) => { if (r.status() >= 400 && r.url().includes("/api/")) errs.push(`HTTP ${r.status()} ${r.request().method()} ${r.url()}`); });
  page.setDefaultTimeout(20000);
  return { browser, ctx, page, errs };
}
export async function shot(page, name) { await page.screenshot({ path: `${OUT}/${name}.png` }); console.log("shot", name); }
export async function api(page, method, path, body) {
  return page.evaluate(async ([m, p, b]) => {
    const r = await fetch("/api/v1" + p, { method: m, headers: { "Content-Type": "application/json", "X-Requested-With": "archmox" }, body: b ? JSON.stringify(b) : undefined });
    const t = await r.text(); let j; try { j = JSON.parse(t); } catch { j = t; }
    return { status: r.status, body: j };
  }, [method, path, body]);
}
export async function waitTask(page, upid, timeoutMs = 600000) {
  const t0 = Date.now();
  for (;;) {
    const r = await api(page, "GET", `/nodes/${NODE}/tasks/${encodeURIComponent(upid)}/status`);
    if (r.body?.status && r.body.status !== "running") return r.body;
    if (Date.now() - t0 > timeoutMs) throw new Error("task timeout " + upid);
    await page.waitForTimeout(1000);
  }
}
