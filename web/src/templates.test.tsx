// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Container templates on a fresh install: the CT wizard's empty state and
// inline catalogue download, and the storage view's template tab.
import { screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { resetDB } from "./mocks/db";
import { recordRequests, renderApp } from "./test/utils";

let rec: ReturnType<typeof recordRequests>;
afterEach(() => rec?.stop());

const DEBIAN = "debian-13-default_20261117_amd64.tar.xz";
const ALPINE = "alpine-3.22-default_20261117_amd64.tar.xz";

describe("CT wizard on a fresh install", () => {
  beforeEach(() => resetDB("fresh"));

  it("shows the empty state, downloads a template inline and selects it", async () => {
    rec = recordRequests();
    const { user } = renderApp("/datacenter/summary");
    await user.click(await screen.findByRole("button", { name: "Create CT" }));
    const dialog = await screen.findByRole("dialog", { name: "Create container" });
    await waitFor(() => expect(within(dialog).getByLabelText(/CT ID/)).toHaveValue("100"));
    await user.type(within(dialog).getByLabelText("Root password"), "secret");
    await user.click(within(dialog).getByRole("button", { name: "Next" }));

    // Template step: nothing on the node yet, so Next stays disabled.
    expect(await within(dialog).findByText("No container templates on omarchyhq yet")).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Next" })).toBeDisabled();
    await waitFor(() => expect((within(dialog).getByRole("textbox", { name: "Download to storage" }) as HTMLInputElement).value).toMatch(/^local \(dir, /));

    await user.click(within(dialog).getByRole("button", { name: "Download template…" }));
    await user.click(await within(dialog).findByRole("button", { name: `Download ${DEBIAN}` }));
    expect(await within(dialog).findByTestId("template-downloading")).toHaveTextContent(`local:vztmpl/${DEBIAN}`);
    await waitFor(() => expect(rec.find("POST", "/api/v1/nodes/omarchyhq/aplinfo")).toHaveLength(1));
    await rec.settle();
    expect(rec.find("POST", "/api/v1/nodes/omarchyhq/aplinfo")[0].body).toEqual({ storage: "local", template: DEBIAN });

    // The end of the task refreshes the list and selects the new template.
    await waitFor(() => expect(within(dialog).getByRole("textbox", { name: "Template" })).toHaveValue(`local:vztmpl/${DEBIAN}`), { timeout: 8000 });
    expect(within(dialog).queryByText("No container templates on omarchyhq yet")).not.toBeInTheDocument();
    expect(within(dialog).queryByTestId("template-downloading")).not.toBeInTheDocument();
    const next = within(dialog).getByRole("button", { name: "Next" });
    expect(next).toBeEnabled();

    for (let i = 0; i < 5; i++) await user.click(within(dialog).getByRole("button", { name: "Next" }));
    expect(within(dialog).getByTestId("ct-create-body")).toHaveTextContent(`"ostemplate": "local:vztmpl/${DEBIAN}"`);
    await user.click(within(dialog).getByRole("button", { name: "Finish" }));
    await waitFor(() => expect(rec.find("POST", "/api/v1/nodes/omarchyhq/lxc")).toHaveLength(1));
    await rec.settle();
    expect(rec.find("POST", "/api/v1/nodes/omarchyhq/lxc")[0].body).toMatchObject({ vmid: 100, ostemplate: `local:vztmpl/${DEBIAN}`, rootfs: { volume: "local:8" } });
  }, 30_000);
});

describe("storage view: container templates", () => {
  it("names the tab like everywhere else and offers the catalogue first (fresh install)", async () => {
    resetDB("fresh");
    const { user } = renderApp("/node/omarchyhq/storage/local/vztmpl");
    const nav = await screen.findByRole("navigation", { name: "Views" });
    expect((await within(nav).findByText("Container templates")).closest("[data-active]")).not.toBeNull();
    // The panel uses the same name (no "Container template" / "CT templates" variants).
    expect(within(screen.getByTestId("view-vztmpl")).getByText("Container templates")).toBeInTheDocument();
    expect(await screen.findByText(/No container templates yet/)).toBeInTheDocument();
    const actions = ["Download template", "Upload", "From URL…"];
    for (const name of actions) expect(screen.getByRole("button", { name })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Templates" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Download from URL" })).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Download template" }));
    const dialog = await screen.findByRole("dialog", { name: "Download a container template to local" });
    // The catalogue loads (with a loading state) and nothing is marked as downloaded.
    expect(await within(dialog).findByRole("button", { name: `Download ${DEBIAN}` })).toBeEnabled();
    expect(within(dialog).queryByText(/^downloaded/)).not.toBeInTheDocument();
  });

  it("marks templates already on the node and downloads another one", async () => {
    rec = recordRequests();
    const { user } = renderApp("/node/omarchyhq/storage/local/vztmpl");
    await screen.findByText(DEBIAN);
    await user.click(await screen.findByRole("button", { name: "Download template" }));
    const dialog = await screen.findByRole("dialog", { name: "Download a container template to local" });
    const have = await within(dialog).findByRole("button", { name: `Download ${DEBIAN}` });
    expect(have).toBeDisabled();
    expect(have).toHaveTextContent("Downloaded");
    expect(within(dialog).getByText("downloaded (local)")).toBeInTheDocument();

    await user.click(within(dialog).getByRole("button", { name: `Download ${ALPINE}` }));
    await waitFor(() => expect(rec.find("POST", "/api/v1/nodes/omarchyhq/aplinfo")).toHaveLength(1));
    await rec.settle();
    expect(rec.find("POST", "/api/v1/nodes/omarchyhq/aplinfo")[0].body).toEqual({ storage: "local", template: ALPINE });
    // The dialog closes, the task viewer opens and the new template shows up when it ends.
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Download a container template to local" })).not.toBeInTheDocument());
    expect(await screen.findByText(ALPINE, {}, { timeout: 8000 })).toBeInTheDocument();
  }, 20_000);
});
