// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Fresh install (mock data set "fresh": storage "local" seeded, no volumes, no
// guests): create the first container, downloading its template from the
// catalogue inside the CT wizard.
import { expect, test, type Request } from "@playwright/test";

const TEMPLATE = "debian-13-default_20261117_amd64.tar.xz";

test("fresh install: create a container, downloading the template in the wizard", async ({ page }) => {
  const posts: Request[] = [];
  page.on("request", (r) => {
    const p = new URL(r.url()).pathname;
    if (r.method() === "POST" && (p === "/api/v1/nodes/omarchyhq/aplinfo" || p === "/api/v1/nodes/omarchyhq/lxc")) posts.push(r);
  });
  await page.goto("/datacenter/summary?scenario=fresh");
  await expect(page.getByText("Datacenter (single node)")).toBeVisible();
  await page.getByRole("button", { name: "Create CT" }).click();
  const dialog = page.getByRole("dialog", { name: "Create container" });
  await expect(dialog.getByLabel("CT ID")).toHaveValue("100");
  await dialog.getByLabel("Hostname").fill("first");
  await dialog.getByLabel("Root password").fill("secret");
  await dialog.getByRole("button", { name: "Next" }).click();

  // Template step: empty state, Next disabled until a template exists.
  await expect(dialog.getByText("No container templates on omarchyhq yet")).toBeVisible();
  await expect(dialog.getByRole("button", { name: "Next" })).toBeDisabled();
  await dialog.getByRole("textbox", { name: "Template" }).click();
  await expect(page.getByText("No container templates on this node yet")).toBeVisible();
  await page.keyboard.press("Escape");

  await dialog.getByRole("button", { name: "Download template…" }).click();
  await dialog.getByRole("button", { name: `Download ${TEMPLATE}` }).click();
  await expect(dialog.getByTestId("template-downloading")).toContainText(`local:vztmpl/${TEMPLATE}`);
  // Auto-selected when the download task ends.
  await expect(dialog.getByRole("textbox", { name: "Template" })).toHaveValue(`local:vztmpl/${TEMPLATE}`, { timeout: 15_000 });
  await expect(dialog.getByRole("button", { name: "Next" })).toBeEnabled();

  for (let i = 0; i < 5; i++) await dialog.getByRole("button", { name: "Next" }).click();
  await expect(dialog.getByTestId("ct-create-body")).toContainText(`"ostemplate": "local:vztmpl/${TEMPLATE}"`);
  await dialog.getByRole("button", { name: "Finish" }).click();
  await expect.poll(() => posts.map((r) => new URL(r.url()).pathname)).toEqual(["/api/v1/nodes/omarchyhq/aplinfo", "/api/v1/nodes/omarchyhq/lxc"]);
  expect(posts[0].postDataJSON()).toEqual({ storage: "local", template: TEMPLATE });
  expect(posts[1].postDataJSON()).toMatchObject({ vmid: 100, hostname: "first", ostemplate: `local:vztmpl/${TEMPLATE}`, rootfs: { volume: "local:8" }, nets: { net0: { name: "eth0", network: "default", ip: "dhcp" } } });
  await expect(page.getByText(/Container 100/)).toBeVisible();
});

test("fresh install: the storage tab offers the template catalogue", async ({ page }) => {
  await page.goto("/node/omarchyhq/storage/local/vztmpl?scenario=fresh");
  await expect(page.getByText(/No container templates yet/)).toBeVisible();
  await page.getByRole("button", { name: "Download template" }).click();
  const dialog = page.getByRole("dialog", { name: "Download a container template to local" });
  await dialog.getByRole("button", { name: `Download ${TEMPLATE}` }).click();
  // The catalogue closes and the task viewer shows the download.
  await expect(dialog).toBeHidden();
  await expect(page.getByText(TEMPLATE).first()).toBeVisible({ timeout: 15_000 });
});
