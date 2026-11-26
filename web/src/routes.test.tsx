// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Smoke test: every view of every object type renders against the mock without crashing.
import { screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { renderApp } from "./test/utils";

const VIEWS: Record<string, string[]> = {
  "/datacenter": ["summary", "cluster", "options", "storage", "backup", "apply", "tasks", "users", "groups", "roles", "acl", "tokens", "realms", "firewall"],
  "/node/omarchyhq": ["summary", "services", "network", "dns", "time", "journal", "updates", "disks", "firewall", "adopt", "tasks"],
  "/node/omarchyhq/qemu/100": ["summary", "hardware", "cloudinit", "options", "snapshots", "backup", "firewall", "tasks"],
  "/node/omarchyhq/qemu/9000": ["summary", "hardware", "snapshots", "console"],
  "/node/omarchyhq/lxc/9100": ["summary", "console", "resources", "network", "dns", "options", "snapshots", "backup", "firewall", "tasks"],
  "/node/omarchyhq/storage/local": ["summary", "images", "rootdir", "iso", "vztmpl", "backup", "snippets", "import"],
  "/node/omarchyhq/network/default": ["summary"],
};

let errors: unknown[][] = [];
let spy: ReturnType<typeof vi.spyOn>;
beforeEach(() => {
  errors = [];
  spy = vi.spyOn(console, "error").mockImplementation((...args: unknown[]) => {
    // React's act() noise is not a failure.
    if (String(args[0]).includes("not wrapped in act")) return;
    errors.push(args);
  });
});
afterEach(() => spy.mockRestore());

describe("all views render", () => {
  for (const [base, tabs] of Object.entries(VIEWS)) {
    for (const tab of tabs) {
      it(`${base}/${tab}`, async () => {
        renderApp(`${base}/${tab}`);
        expect(await screen.findByTestId(`view-${tab}`)).toBeInTheDocument();
        await new Promise((r) => setTimeout(r, 150));
        expect(screen.queryByTestId("view-crashed")).not.toBeInTheDocument();
        expect(errors.map((e) => e.map(String).join(" ").slice(0, 300))).toEqual([]);
      });
    }
  }
});
