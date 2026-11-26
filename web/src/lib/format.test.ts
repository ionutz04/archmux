// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { describe, expect, it } from "vitest";
import { formatBytes, formatDuration, formatMiB, formatUptime, parseUPID, randomMAC, shortName, splitVolid, taskLabel } from "./format";

describe("format", () => {
  it("formats bytes with IEC units", () => {
    expect(formatBytes(0)).toBe("0 B");
    expect(formatBytes(1023)).toBe("1023 B");
    expect(formatBytes(1024)).toBe("1.0 KiB");
    expect(formatBytes(64 * 1024 ** 3)).toBe("64.0 GiB");
    expect(formatBytes(undefined)).toBe("-");
    expect(formatMiB(8192)).toBe("8 GiB");
    expect(formatMiB(1536)).toBe("1.5 GiB");
  });

  it("formats uptime and durations", () => {
    expect(formatUptime(0)).toBe("-");
    expect(formatUptime(3661)).toBe("01:01:01");
    expect(formatUptime(3 * 86400 + 5)).toBe("3 days 00:00:05");
    expect(formatDuration("2026-01-01T00:00:00Z", "2026-01-01T00:01:05Z")).toBe("1m 5s");
  });

  it("parses UPIDs", () => {
    const p = parseUPID("UPID:omarchyhq:6745F1A2:00000001:qmstart:100:root@pam:");
    expect(p).toEqual({ node: "omarchyhq", start: 0x6745f1a2, seq: 1, type: "qmstart", id: "100", user: "root@pam" });
    expect(parseUPID("nope")).toBeNull();
    expect(taskLabel("qmstart", "100")).toBe("VM start 100");
    expect(taskLabel("custom")).toBe("custom");
  });

  it("splits volume ids", () => {
    expect(splitVolid("local:iso/arch.iso")).toEqual({ storage: "local", name: "iso/arch.iso" });
    expect(shortName("local:iso/arch.iso")).toBe("arch.iso");
    expect(shortName("path:/abs/disk.qcow2")).toBe("disk.qcow2");
  });

  it("generates MACs with the prefix", () => {
    expect(randomMAC("52:54:00")).toMatch(/^52:54:00(:[0-9A-F]{2}){3}$/);
  });
});
