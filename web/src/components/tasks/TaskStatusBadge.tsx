// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { Badge, Loader } from "@mantine/core";
import type { Task } from "../../api/types";

export function TaskStatusBadge({ task }: { task: Task }) {
  switch (task.status) {
    case "running":
      return (
        <Badge color="blue" variant="light" leftSection={<Loader size={10} />}>
          running
        </Badge>
      );
    case "ok":
      return <Badge color="teal" variant="light">OK</Badge>;
    case "stopped":
      return <Badge color="gray" variant="light">stopped</Badge>;
    default:
      return (
        <Badge color="red" variant="light" title={task.exitstatus}>
          {task.exitstatus || task.status || "error"}
        </Badge>
      );
  }
}
