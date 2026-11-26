// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Component tests of the main flows against the MSW mock (src/mocks).
import { screen, waitFor, within } from "@testing-library/react";
import { http, HttpResponse } from "msw";
import { afterEach, describe, expect, it } from "vitest";
import { mockConfig } from "./mocks/db";
import { ApplyCountdown } from "./pages/network/NetworkEditor";
import { server } from "./test/setup";
import { recordRequests, renderApp, renderWithProviders } from "./test/utils";

let rec: ReturnType<typeof recordRequests>;
afterEach(() => rec?.stop());

describe("authentication", () => {
  it("signs in automatically with a Tailscale identity", async () => {
    renderApp("/datacenter/summary");
    expect(await screen.findByText("Datacenter (single node)")).toBeInTheDocument();
    expect(screen.queryByText("archmox login")).not.toBeInTheDocument();
  });

  it("shows the PAM form without an identity and sends CSRF headers afterwards", async () => {
    mockConfig.auth = "none";
    rec = recordRequests();
    const { user } = renderApp("/datacenter/cluster");
    expect(await screen.findByText("archmox login")).toBeInTheDocument();
    await user.type(screen.getByLabelText(/User name/), "ionutz");
    await user.type(screen.getByLabelText(/Password/), "secret");
    await user.click(screen.getByRole("button", { name: "Login" }));
    await screen.findByRole("heading", { name: "Pending nodes" });
    await rec.settle();
    expect(rec.find("POST", "/api/v1/access/ticket")[0].body).toEqual({ username: "ionutz@pam", password: "secret" });

    await user.click(screen.getByRole("button", { name: "Scan now" }));
    await waitFor(() => expect(rec.find("POST", "/api/v1/cluster/discovery/scan")).toHaveLength(1));
    const scan = rec.find("POST", "/api/v1/cluster/discovery/scan")[0];
    expect(scan.headers.get("X-Requested-With")).toBe("archmox");
    expect(scan.headers.get("CSRFPreventionToken")).toBe("mock-csrf-token");
  });

  it("rejects a wrong password", async () => {
    mockConfig.auth = "none";
    const { user } = renderApp("/");
    await screen.findByText("archmox login");
    await user.type(screen.getByLabelText(/User name/), "ionutz");
    await user.type(screen.getByLabelText(/Password/), "wrong");
    await user.click(screen.getByRole("button", { name: "Login" }));
    expect(await screen.findByText("Login failed")).toBeInTheDocument();
  });
});

describe("cluster page", () => {
  it("accepts a pending node through POST /cluster/pending/{id}/accept", async () => {
    rec = recordRequests();
    const { user } = renderApp("/datacenter/cluster");
    const row = await screen.findByTestId("pending-zenbook");
    expect(within(row).getByText("pending")).toBeInTheDocument();
    // The incompatible candidate cannot be accepted.
    expect(within(screen.getByTestId("pending-labbox")).getByRole("button", { name: "Accept" })).toBeDisabled();
    // Join policy from the config file is shown.
    expect(screen.getByText(/every new node needs a click on Accept/)).toBeInTheDocument();

    await user.click(within(row).getByRole("button", { name: "Accept" }));
    await waitFor(() => expect(rec.find("POST", "/api/v1/cluster/pending/b2c4e6f8-0000-4000-8000-000000000002/accept")).toHaveLength(1));
    await rec.settle();
    expect(rec.find("POST", /\/accept$/)[0].body).toEqual({ role: "auto" });
    // The mock join task finishes; zenbook becomes a member and leaves the pending list.
    await waitFor(() => expect(screen.queryByTestId("pending-zenbook")).not.toBeInTheDocument(), { timeout: 5000 });
  });

  it("rejects and un-rejects a candidate", async () => {
    rec = recordRequests();
    const { user } = renderApp("/datacenter/cluster");
    const row = await screen.findByTestId("pending-zenbook");
    await user.click(within(row).getByRole("button", { name: "Reject" }));
    await waitFor(() => expect(rec.find("POST", /\/cluster\/pending\/.*\/reject$/)).toHaveLength(1));
    await waitFor(() => expect(screen.queryByTestId("pending-zenbook")).not.toBeInTheDocument());
    await user.click(screen.getByLabelText("Show rejected"));
    await user.click(await within(await screen.findByTestId("pending-zenbook")).findByRole("button", { name: "Un-reject" }));
    await waitFor(() => expect(rec.find("DELETE", /\/cluster\/pending\/.*\/reject$/)).toHaveLength(1));
  });
});

/**
 * Opens a Mantine Select and picks an option (retrying while its data loads).
 * Options live in a portal that the surrounding modal marks aria-hidden, hence `hidden: true`.
 */
async function pick(user: ReturnType<typeof renderApp>["user"], label: RegExp | string, option: string) {
  const input = screen.getByRole("textbox", { name: label });
  await waitFor(async () => {
    if (!screen.queryByRole("option", { name: option, hidden: true })) {
      await user.click(document.body);
      await user.click(input);
    }
    expect(screen.getByRole("option", { name: option, hidden: true })).toBeInTheDocument();
  });
  await user.click(screen.getByRole("option", { name: option, hidden: true }));
}

describe("create VM wizard", () => {
  it("submits the expected JSON", async () => {
    rec = recordRequests();
    const { user } = renderApp("/datacenter/summary");
    await screen.findByText("Datacenter (single node)");
    await user.click(screen.getByRole("button", { name: "Create VM" }));
    const dialog = await screen.findByRole("dialog", { name: "Create virtual machine" });
    await waitFor(() => expect(within(dialog).getByLabelText(/VM ID/)).toHaveValue("101"));
    await user.type(within(dialog).getByLabelText("Name"), "web01");
    await user.click(within(dialog).getByRole("button", { name: "Next" }));
    await pick(user, "ISO image", "local:iso/archlinux-2026.11.01-x86_64.iso");
    for (let i = 0; i < 6; i++) await user.click(within(dialog).getByRole("button", { name: "Next" }));
    await user.click(within(dialog).getByRole("button", { name: "Finish" }));

    await waitFor(() => expect(rec.find("POST", "/api/v1/nodes/omarchyhq/qemu")).toHaveLength(1));
    await rec.settle();
    expect(rec.find("POST", "/api/v1/nodes/omarchyhq/qemu")[0].body).toEqual({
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
    // The UI navigates to the new VM.
    expect(await screen.findByText(/Virtual machine 101/)).toBeInTheDocument();
  });

  it("creates a VM from an imported cloud image", async () => {
    rec = recordRequests();
    const { user } = renderApp("/datacenter/summary");
    await screen.findByText("Datacenter (single node)");
    await user.click(screen.getByRole("button", { name: "Create VM" }));
    const dialog = await screen.findByRole("dialog", { name: "Create virtual machine" });
    await waitFor(() => expect(within(dialog).getByLabelText(/VM ID/)).toHaveValue("101"));
    await user.click(within(dialog).getByRole("button", { name: "Next" }));
    await user.click(within(dialog).getByText("Import disk image"));
    await pick(user, "Image to import as the first disk", "local:import/debian-12-genericcloud-amd64.qcow2");
    for (let i = 0; i < 6; i++) await user.click(within(dialog).getByRole("button", { name: "Next" }));
    await user.click(within(dialog).getByRole("button", { name: "Finish" }));
    await waitFor(() => expect(rec.find("POST", "/api/v1/nodes/omarchyhq/qemu")).toHaveLength(1));
    const b = rec.find("POST", "/api/v1/nodes/omarchyhq/qemu")[0].body as { import_from: string; disks: Record<string, { volume: string }> };
    expect(b.import_from).toBe("local:import/debian-12-genericcloud-amd64.qcow2");
    expect(b.disks.scsi0.volume).toBe("local:0");
    expect(await screen.findByText(/Virtual machine 101/)).toBeInTheDocument();
  });
});

describe("network apply", () => {
  it("creates a pending bridge, applies it and confirms automatically", async () => {
    rec = recordRequests();
    const { user } = renderApp("/node/omarchyhq/network");
    await screen.findByText("sportradar");
    await user.click(screen.getByRole("button", { name: "Create" }));
    await user.click(await screen.findByRole("menuitem", { name: "Linux bridge" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText(/Name/), "vmbr1");
    await user.click(within(dialog).getByRole("button", { name: "OK" }));
    expect(await screen.findByText("Pending changes")).toBeInTheDocument();
    expect(await screen.findByTestId("network-diff")).toHaveTextContent("vmbr1");

    await user.click(screen.getByRole("button", { name: "Apply configuration" }));
    expect(await screen.findByTestId("revert-countdown")).toBeInTheDocument();
    expect(await screen.findByText("Confirmed", {}, { timeout: 8000 })).toBeInTheDocument();
    await rec.settle();
    const applied = rec.find("POST", "/api/v1/nodes/omarchyhq/network/apply")[0];
    const sent = applied.body as { timeout: number; apply_id: string };
    expect(sent.timeout).toBe(120);
    expect(sent.apply_id).toMatch(/^[0-9a-f]{16}$/);
    const confirm = rec.find("POST", "/api/v1/nodes/omarchyhq/network/confirm");
    expect(confirm).toHaveLength(1);
    expect((confirm[0].body as { apply_id: string }).apply_id).toBe(sent.apply_id);
  }, 20_000);

  it("still confirms by its own apply id when the apply response is lost", async () => {
    rec = recordRequests();
    let lost = "";
    server.use(
      http.post("*/api/v1/nodes/:node/network/apply", async ({ request }) => {
        lost = ((await request.clone().json()) as { apply_id: string }).apply_id;
        return HttpResponse.error(); // the browser dropped the request (ERR_NETWORK_CHANGED)
      }),
      http.post("*/api/v1/nodes/:node/network/confirm", async ({ request }) => {
        const { apply_id } = (await request.json()) as { apply_id: string };
        return apply_id === lost ? new HttpResponse(null, { status: 204 }) : HttpResponse.json({ status: 410, code: "gone", detail: "unknown" }, { status: 410 });
      }),
    );
    const { user } = renderApp("/node/omarchyhq/network");
    await screen.findByText("sportradar");
    await user.click(screen.getByRole("button", { name: "Create" }));
    await user.click(await screen.findByRole("menuitem", { name: "Linux bridge" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText(/Name/), "vmbr2");
    await user.click(within(dialog).getByRole("button", { name: "OK" }));
    await user.click(await screen.findByRole("button", { name: "Apply configuration" }));
    expect(await screen.findByTestId("revert-countdown")).toBeInTheDocument();
    expect(await screen.findByText("Confirmed", {}, { timeout: 8000 })).toBeInTheDocument();
    expect(lost).toMatch(/^[0-9a-f]{16}$/);
  }, 20_000);

  it("closes the libvirt dialog when the create response is lost but the network exists", async () => {
    server.use(
      http.post("*/api/v1/nodes/:node/network", () => HttpResponse.error()),
      http.get("*/api/v1/nodes/:node/network/amxnat9", () => HttpResponse.json({ id: "amxnat9", node: "omarchyhq", type: "libvirt", autostart: true, active: true })),
    );
    const { user } = renderApp("/node/omarchyhq/network");
    await screen.findByText("sportradar");
    await user.click(screen.getByRole("button", { name: "Create" }));
    await user.click(await screen.findByRole("menuitem", { name: /libvirt network/ }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByRole("textbox", { name: "Name" }), "amxnat9");
    await user.click(within(dialog).getByRole("button", { name: "OK" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });

  it("retries the confirm until the API is reachable again", async () => {
    let calls = 0;
    server.use(
      http.post("*/api/v1/nodes/:node/network/confirm", () => {
        calls++;
        return calls < 3 ? HttpResponse.error() : new HttpResponse(null, { status: 204 });
      }),
    );
    renderWithProviders(<ApplyCountdown node="omarchyhq" apply={{ apply_id: "a1", revert_at: new Date(Date.now() + 60_000).toISOString() }} onDone={() => {}} settleMs={10} retryMs={20} />);
    expect(await screen.findByText("Confirmed", {}, { timeout: 5000 })).toBeInTheDocument();
    expect(calls).toBe(3);
  });

  it("reports a revert when the server already rolled back (410)", async () => {
    server.use(http.post("*/api/v1/nodes/:node/network/confirm", () => HttpResponse.json({ status: 410, code: "conflict", detail: "gone" }, { status: 410 })));
    renderWithProviders(<ApplyCountdown node="omarchyhq" apply={{ apply_id: "a2", revert_at: new Date(Date.now() + 60_000).toISOString() }} onDone={() => {}} settleMs={10} />);
    expect(await screen.findByText("Reverted", {}, { timeout: 5000 })).toBeInTheDocument();
  });
});

describe("VM hardware", () => {
  it("shows pending values and reverts them", async () => {
    rec = recordRequests();
    const { user } = renderApp("/node/omarchyhq/qemu/100/hardware");
    const pending = await screen.findByTestId("pending-value");
    expect(pending).toHaveTextContent("size=12288");
    await user.click(screen.getByTestId("hw-memory"));
    await user.click(screen.getByRole("button", { name: "Revert" }));
    await waitFor(() => expect(rec.find("PUT", "/api/v1/nodes/omarchyhq/qemu/100/config")).toHaveLength(1));
    await rec.settle();
    expect(rec.find("PUT", "/api/v1/nodes/omarchyhq/qemu/100/config")[0].body).toMatchObject({ revert: ["memory.size"] });
    await waitFor(() => expect(screen.queryByTestId("pending-value")).not.toBeInTheDocument());
  });

  it("shows the adopted badge with preserved elements", async () => {
    renderApp("/node/omarchyhq/qemu/100/summary");
    expect((await screen.findAllByText("adopted")).length).toBeGreaterThanOrEqual(2); // header badge + resource tree
    expect(await screen.findByText(/virtiofs/)).toBeInTheDocument();
  });
});

describe("tasks", () => {
  it("opens the task viewer with the log", async () => {
    const { user } = renderApp("/datacenter/tasks");
    const cells = await screen.findAllByText("Adopt ubuntu2204");
    await user.click(cells[0]);
    const log = await screen.findByTestId("task-log");
    await waitFor(() => expect(log).toHaveTextContent("adopted VM 100 (ubuntu2204)"));
  });
});

describe("API tokens", () => {
  it("shows the secret exactly once after creation", async () => {
    rec = recordRequests();
    const { user } = renderApp("/datacenter/tokens");
    await screen.findByText("ansible runner");
    await user.click(screen.getByRole("button", { name: "Add" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText(/Token ID/), "ci");
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    const secret = await screen.findByTestId("token-secret");
    expect((secret as HTMLInputElement).value).toMatch(/^mock-secret-/);
    expect(rec.find("POST", "/api/v1/access/users/ionutz.jr@gmail.com@tailscale/tokens/ci")).toHaveLength(1);
  });
});

describe("adoption", () => {
  it("plans with a dry run, then adopts", async () => {
    rec = recordRequests();
    const { user } = renderApp("/node/omarchyhq/adopt");
    const row = await screen.findByTestId("adopt-win11-lab");
    await user.click(within(row).getByRole("button", { name: "Adopt…" }));
    const dialog = await screen.findByRole("dialog");
    await waitFor(() => expect(within(dialog).getByLabelText("VMID")).toHaveValue("101"));
    await user.click(within(dialog).getByRole("button", { name: "Plan (dry run)" }));
    expect(await within(dialog).findByText(/becomes VM/)).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Adopt" }));
    await waitFor(() => expect(rec.find("POST", "/api/v1/nodes/omarchyhq/adopt")).toHaveLength(2));
    await rec.settle();
    const [plan, adopt] = rec.find("POST", "/api/v1/nodes/omarchyhq/adopt");
    expect(plan.body).toMatchObject({ kind: "vm", name: "win11-lab", vmid: 101, dry_run: true, handover_autostart: false });
    expect(adopt.body).toMatchObject({ kind: "vm", name: "win11-lab", vmid: 101, dry_run: false });
  });
});
