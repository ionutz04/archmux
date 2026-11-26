// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { Table, Text } from "@mantine/core";
import type { Task } from "../../api/types";
import { formatDate, taskLabel } from "../../lib/format";
import { TaskStatusBadge } from "./TaskStatusBadge";
import { useTasks } from "./TaskContext";

export function TaskTable({ tasks, compact, empty = "No tasks" }: { tasks: Task[] | undefined; compact?: boolean; empty?: string }) {
  const { show } = useTasks();
  const rows = [...(tasks ?? [])].sort((a, b) => (b.starttime ?? "").localeCompare(a.starttime ?? ""));
  return (
    <Table highlightOnHover striped={!compact} verticalSpacing={compact ? 2 : "xs"} fz={compact ? "xs" : "sm"} stickyHeader>
      <Table.Thead>
        <Table.Tr>
          <Table.Th>Start time</Table.Th>
          <Table.Th>End time</Table.Th>
          <Table.Th>Node</Table.Th>
          <Table.Th>User</Table.Th>
          <Table.Th>Description</Table.Th>
          <Table.Th>Status</Table.Th>
        </Table.Tr>
      </Table.Thead>
      <Table.Tbody>
        {rows.length === 0 && (
          <Table.Tr>
            <Table.Td colSpan={6}>
              <Text c="dimmed" size="sm">
                {empty}
              </Text>
            </Table.Td>
          </Table.Tr>
        )}
        {rows.map((t) => (
          <Table.Tr key={t.upid} style={{ cursor: "pointer" }} onClick={() => t.upid && show(t.upid)}>
            <Table.Td>{formatDate(t.starttime)}</Table.Td>
            <Table.Td>{t.endtime ? formatDate(t.endtime) : ""}</Table.Td>
            <Table.Td>{t.node}</Table.Td>
            <Table.Td>{t.user}</Table.Td>
            <Table.Td>{taskLabel(t.type, t.id)}</Table.Td>
            <Table.Td>
              <TaskStatusBadge task={t} />
            </Table.Td>
          </Table.Tr>
        ))}
      </Table.Tbody>
    </Table>
  );
}
