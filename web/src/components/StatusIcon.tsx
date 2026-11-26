// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import {
  IconBox,
  IconCloudNetwork,
  IconDatabase,
  IconDeviceDesktop,
  IconServer,
  IconServer2,
  IconTemplate,
} from "@tabler/icons-react";
import { Badge } from "@mantine/core";
import type { Resource } from "../api/types";

const STATUS_COLOR: Record<string, string> = {
  running: "teal",
  online: "teal",
  available: "teal",
  active: "teal",
  ok: "teal",
  stopped: "gray",
  paused: "yellow",
  offline: "red",
  unknown: "orange",
  inactive: "gray",
};

export function statusColor(s?: string) {
  return (s && STATUS_COLOR[s]) || "gray";
}

export function StatusBadge({ status }: { status?: string }) {
  return (
    <Badge color={statusColor(status)} variant="light" size="sm">
      {status ?? "unknown"}
    </Badge>
  );
}

/** Tree/list icon for a resource, tinted by status. */
export function ResourceIcon({ r, size = 16 }: { r: Pick<Resource, "type" | "status" | "template">; size?: number }) {
  const color = `var(--mantine-color-${statusColor(r.status)}-6)`;
  const props = { size, color, stroke: 1.6 };
  if (r.template) return <IconTemplate {...props} />;
  switch (r.type) {
    case "node":
      return <IconServer {...props} />;
    case "qemu":
      return <IconDeviceDesktop {...props} />;
    case "lxc":
      return <IconBox {...props} />;
    case "storage":
      return <IconDatabase {...props} />;
    case "network":
      return <IconCloudNetwork {...props} />;
    default:
      return <IconServer2 {...props} />;
  }
}
