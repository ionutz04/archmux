// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// WP-ui acceptance smoke tests (docs/WORKPLAN.md): run in mock mode.
import { expect, test, type Page, type Request } from "@playwright/test";

function capture(page: Page, method: string, path: string | RegExp) {
  const seen: Request[] = [];
  page.on("request", (r) => {
    const p = new URL(r.url()).pathname;
    if (r.method() === method && (typeof path === "string" ? p === path : path.test(p))) seen.push(r);
  });
  return seen;
}

test("create-VM wizard submits the expected JSON", async ({ page }) => {
  const posts = capture(page, "POST", "/api/v1/nodes/omarchyhq/qemu");
  await page.goto("/datacenter/summary");
  await expect(page.getByText("Datacenter (single node)")).toBeVisible();
  await page.getByRole("button", { name: "Create VM" }).click();
  const dialog = page.getByRole("dialog", { name: "Create virtual machine" });
  await expect(dialog.getByLabel("VM ID")).toHaveValue("101");
  await dialog.getByLabel("Name").fill("web01");
  await dialog.getByRole("button", { name: "Next" }).click();
  await dialog.getByRole("textbox", { name: "ISO image" }).click();
  await page.getByRole("option", { name: "local:iso/archlinux-2026.11.01-x86_64.iso" }).click();
  for (let i = 0; i < 6; i++) await dialog.getByRole("button", { name: "Next" }).click();
  await expect(dialog.getByTestId("vm-create-body")).toContainText('"name": "web01"');
  await dialog.getByRole("button", { name: "Finish" }).click();
  await expect.poll(() => posts.length).toBe(1);
  expect(posts[0].postDataJSON()).toEqual({
    vmid: 101,
    name: "web01",
    ostype: "l26",
    machine: "q35",
    bios: "seabios",
    cpu: { sockets: 1, cores: 2, type: "host" },
    memory: { size: 2048 },
    disks: {
      scsi0: { volume: "local:32", format: "qcow2", cache: "none", discard: true, iothread: true },
      ide2: { volume: "local:iso/archlinux-2026.11.01-x86_64.iso", media: "cdrom" },
    },
    nets: { net0: { model: "virtio", network: "default" } },
    display: { type: "std" },
    agent: { enabled: true },
    boot: { order: ["scsi0", "ide2", "net0"], onboot: false },
    start: false,
  });
  await expect(page.getByText(/Virtual machine 101/)).toBeVisible();
});

test("pending-node accept calls the right endpoint", async ({ page }) => {
  const accepts = capture(page, "POST", /^\/api\/v1\/cluster\/pending\/[^/]+\/accept$/);
  await page.goto("/datacenter/cluster");
  const row = page.getByTestId("pending-zenbook");
  await expect(row).toBeVisible();
  await row.getByRole("button", { name: "Accept", exact: true }).click();
  await expect.poll(() => accepts.length).toBe(1);
  expect(new URL(accepts[0].url()).pathname).toBe("/api/v1/cluster/pending/b2c4e6f8-0000-4000-8000-000000000002/accept");
  expect(accepts[0].postDataJSON()).toEqual({ role: "auto" });
  expect(accepts[0].headers()["x-requested-with"]).toBe("archmox");
  // The join task completes and zenbook moves to the members table.
  await expect(row).toBeHidden({ timeout: 10_000 });
});

test("network apply countdown confirms", async ({ page }) => {
  const applies = capture(page, "POST", "/api/v1/nodes/omarchyhq/network/apply");
  const confirms = capture(page, "POST", "/api/v1/nodes/omarchyhq/network/confirm");
  await page.goto("/node/omarchyhq/network");
  await expect(page.getByText("virbr-sr")).toBeVisible();
  await page.getByTestId("view-network").getByRole("button", { name: "Create", exact: true }).click();
  await page.getByRole("menuitem", { name: "Linux bridge" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Name").fill("vmbr1");
  await dialog.getByRole("button", { name: "OK" }).click();
  await expect(page.getByTestId("network-diff")).toContainText("vmbr1");
  await page.getByRole("button", { name: "Apply configuration" }).click();
  await expect(page.getByTestId("revert-countdown")).toBeVisible();
  await expect(page.getByText("Confirmed", { exact: true })).toBeVisible({ timeout: 15_000 });
  expect(confirms).toHaveLength(1);
  // The client chooses the apply id and confirms with the same one.
  expect(applies).toHaveLength(1);
  const id = applies[0].postDataJSON().apply_id;
  expect(id).toMatch(/^[0-9a-f]{16}$/);
  expect(confirms[0].postDataJSON().apply_id).toBe(id);
});

test("PAM login form when there is no Tailscale identity", async ({ page }) => {
  await page.goto("/datacenter/summary?auth=none");
  await expect(page.getByText("archmox login")).toBeVisible();
  await page.getByLabel("User name").fill("ionutz");
  await page.getByLabel("Password").fill("secret");
  const ticket = page.waitForRequest((r) => r.url().endsWith("/api/v1/access/ticket") && r.method() === "POST");
  await page.getByRole("button", { name: "Login" }).click();
  expect((await ticket).postDataJSON()).toEqual({ username: "ionutz@pam", password: "secret" });
  await expect(page.getByText("Datacenter (single node)")).toBeVisible();
});
