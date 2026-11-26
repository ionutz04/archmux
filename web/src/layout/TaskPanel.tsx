// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { ScrollArea } from "@mantine/core";
import { $api } from "../api/client";
import { TaskTable } from "../components/tasks/TaskTable";

/** Bottom panel: recent tasks of all nodes (refreshed by task.* events and a slow poll). */
export function TaskPanel() {
  const tasks = $api.useQuery("get", "/cluster/tasks", {}, { refetchInterval: 10_000 });
  return (
    <ScrollArea h={168} type="auto">
      <TaskTable tasks={tasks.data} compact empty={tasks.isPending ? "Loading…" : "No recent tasks"} />
    </ScrollArea>
  );
}
