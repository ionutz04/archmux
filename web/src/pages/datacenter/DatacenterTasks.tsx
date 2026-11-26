// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { $api } from "../../api/client";
import { Panel, QueryState } from "../../components/common";
import { TaskTable } from "../../components/tasks/TaskTable";

export default function DatacenterTasks() {
  const tasks = $api.useQuery("get", "/cluster/tasks", {}, { refetchInterval: 10_000 });
  return (
    <Panel title="Cluster tasks (all nodes)">
      <QueryState q={tasks}>{() => <TaskTable tasks={tasks.data} />}</QueryState>
    </Panel>
  );
}
