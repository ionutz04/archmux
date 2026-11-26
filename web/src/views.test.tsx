// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Pools, firewall security groups, IP sets and the compiled ruleset view.
import { screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { Route, Routes } from "react-router";
import { ObjectView } from "./components/ObjectView";
import { recordRequests, renderApp, renderWithProviders } from "./test/utils";

let rec: ReturnType<typeof recordRequests>;
afterEach(() => rec?.stop());

describe("pools", () => {
  it("creates a pool, adds a guest and removes it again", async () => {
    rec = recordRequests();
    const { user } = renderApp("/datacenter/pools");
    const row = await screen.findByTestId("pool-lab");
    expect(within(row).getByText("lab guests")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Create" }));
    let dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText(/Name/), "amxtest");
    await user.click(within(dialog).getByRole("button", { name: "Create" }));
    await screen.findByTestId("pool-amxtest");
    expect(rec.find("POST", "/api/v1/pools")[0].body).toMatchObject({ poolid: "amxtest" });

    await user.click(within(screen.getByTestId("pool-amxtest")).getByRole("button", { name: "Edit" }));
    dialog = await screen.findByRole("dialog");
    await user.type(await within(dialog).findByLabelText("Add VMID"), "9000");
    await user.click(within(dialog).getAllByRole("button", { name: "Add" })[0]);
    await within(dialog).findByRole("button", { name: "Remove 9000" });
    expect(rec.find("PUT", "/api/v1/pools/amxtest")[0].body).toEqual({ vms: [9000] });
    await user.click(within(dialog).getByRole("button", { name: "Remove 9000" }));
    await waitFor(() => expect(rec.find("PUT", "/api/v1/pools/amxtest")).toHaveLength(2));
    expect(rec.find("PUT", "/api/v1/pools/amxtest")[1].body).toEqual({ vms: [9000], delete: true });
  });
});

describe("firewall security groups and IP sets", () => {
  it("lists a group's rules and adds a rule", async () => {
    rec = recordRequests();
    const { user } = renderApp("/datacenter/fwgroups");
    const row = await screen.findByTestId("fwgroup-webserver");
    await user.click(within(row).getByRole("button", { name: "Rules" }));
    await screen.findByText("Rules of webserver");
    expect(await screen.findByText("HTTPS")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Add rule" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Comment"), "ssh from lan");
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    await waitFor(() => expect(rec.find("POST", "/api/v1/cluster/firewall/groups/webserver")).toHaveLength(1));
    expect(rec.find("POST", "/api/v1/cluster/firewall/groups/webserver")[0].body).toMatchObject({ type: "in", action: "ACCEPT", comment: "ssh from lan" });
  });

  it("adds and removes an IP set entry with an encoded CIDR", async () => {
    rec = recordRequests();
    const { user } = renderApp("/datacenter/ipsets");
    const row = await screen.findByTestId("ipset-management");
    await user.click(within(row).getByRole("button", { name: "Entries" }));
    await user.type(await screen.findByLabelText(/Address or CIDR/), "10.9.0.0/16");
    await user.click(screen.getByRole("button", { name: "Add" }));
    await screen.findByText("10.9.0.0/16");
    expect(rec.find("POST", "/api/v1/cluster/firewall/ipset/management")[0].body).toEqual({ cidr: "10.9.0.0/16" });
    const tr = screen.getByText("10.9.0.0/16").closest("tr")!;
    await user.click(within(tr).getByRole("button", { name: "Remove" }));
    await user.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Yes" }));
    await waitFor(() => expect(screen.queryByText("10.9.0.0/16")).not.toBeInTheDocument());
    expect(rec.find("DELETE", "/api/v1/cluster/firewall/ipset/management/10.9.0.0/16")).toHaveLength(1);
  });

  it("loads the ruleset and the log only when their tab is opened", async () => {
    rec = recordRequests();
    const { user } = renderApp("/node/omarchyhq/firewall");
    await screen.findByRole("tab", { name: "Ruleset" });
    await screen.findByText("Add rule");
    expect(rec.find("GET", "/api/v1/nodes/omarchyhq/firewall/ruleset")).toHaveLength(0);
    expect(rec.find("GET", "/api/v1/nodes/omarchyhq/firewall/log")).toHaveLength(0);
    await user.click(screen.getByRole("tab", { name: "Ruleset" }));
    await waitFor(() => expect(rec.find("GET", "/api/v1/nodes/omarchyhq/firewall/ruleset")).toHaveLength(1));
  });

  it("shows the compiled ruleset of a node", async () => {
    const { user } = renderApp("/node/omarchyhq/firewall");
    await user.click(await screen.findByRole("tab", { name: "Ruleset" }));
    expect(await screen.findByTestId("fw-ruleset")).toHaveTextContent("table inet archmox");
  });
});

describe("cloud-init tab", () => {
  it("does not fetch generated config for a VM without cloud-init", async () => {
    rec = recordRequests();
    renderApp("/node/omarchyhq/qemu/100/cloudinit");
    expect(await screen.findByTestId("ci-none")).toBeInTheDocument();
    await rec.settle();
    expect(rec.find("GET", "/api/v1/nodes/omarchyhq/qemu/100/cloudinit/dump")).toHaveLength(0);
  });

  it("shows the generated user-data for a VM with cloud-init", async () => {
    renderApp("/node/omarchyhq/qemu/9000/cloudinit");
    expect(await screen.findByRole("tab", { name: "user-data" })).toBeInTheDocument();
    expect(screen.queryByTestId("ci-none")).not.toBeInTheDocument();
  });
});

describe("resource tree", () => {
  it("marks adopted guests and networks", async () => {
    renderApp("/datacenter/summary");
    expect(await screen.findByTestId("adopted-qemu/100")).toHaveTextContent("adopted");
    expect(await screen.findByTestId("adopted-network/omarchyhq/default")).toBeInTheDocument();
    expect(screen.queryByTestId("adopted-qemu/9000")).not.toBeInTheDocument();
  });
});

describe("object view", () => {
  const tabs = [{ value: "summary", label: "Summary", render: () => <div>summary-body</div> }];
  const view = (loading: boolean) => (
    <Routes>
      <Route path="/obj/:tab" element={<ObjectView title="t" base="/obj" tabs={tabs} loading={loading} />} />
    </Routes>
  );
  it("keeps a deep-linked tab while its tabs are still loading", async () => {
    renderWithProviders(view(true), "/obj/iso");
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.queryByText("summary-body")).not.toBeInTheDocument();
  });
  it("falls back to the first tab once loaded", async () => {
    renderWithProviders(view(false), "/obj/iso");
    expect(await screen.findByText("summary-body")).toBeInTheDocument();
  });
});

describe("node shell", () => {
  it("explains the PAM requirement to a Tailscale user instead of failing with 403", async () => {
    rec = recordRequests();
    renderApp("/node/omarchyhq/shell");
    expect(await screen.findByTestId("shell-needs-pam")).toBeInTheDocument();
    await rec.settle();
    expect(rec.find("POST", "/api/v1/nodes/omarchyhq/termproxy")).toHaveLength(0);
  });
});
