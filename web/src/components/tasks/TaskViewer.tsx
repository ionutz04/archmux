// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useEffect, useRef, useState } from "react";
import { Badge, Button, Group, Modal, ScrollArea, Table, Tabs, Text } from "@mantine/core";
import { IconPlayerStop } from "@tabler/icons-react";
import { $api, fetchClient } from "../../api/client";
import type { TaskLog } from "../../api/types";
import { formatDate, formatDuration, parseUPID, taskLabel } from "../../lib/format";
import { useActionCallbacks } from "../../lib/query";
import { TaskStatusBadge } from "./TaskStatusBadge";

/** Fetches the log incrementally (start = lines seen) while the task runs. */
export function useTaskLog(node: string, upid: string, running: boolean, intervalMs = 1000) {
  const [lines, setLines] = useState<string[]>([]);
  const next = useRef(0);
  useEffect(() => {
    let stop = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const poll = async () => {
      try {
        const { data } = await fetchClient.GET("/nodes/{node}/tasks/{upid}/log", {
          params: { path: { node, upid }, query: { start: next.current, limit: 1000 } },
        });
        const log = data as TaskLog | undefined;
        const got = log?.lines ?? [];
        if (!stop && got.length > 0) {
          next.current += got.length;
          setLines((prev) => [...prev, ...got.map((l) => l.t ?? "")]);
        }
        // Keep paging while a full page came back, or while running.
        if (!stop && (got.length >= 1000 || running)) timer = setTimeout(poll, got.length >= 1000 ? 0 : intervalMs);
      } catch {
        if (!stop && running) timer = setTimeout(poll, intervalMs * 3);
      }
    };
    void poll();
    return () => {
      stop = true;
      if (timer) clearTimeout(timer);
    };
  }, [node, upid, running, intervalMs]);
  return lines;
}

export default function TaskViewer({ upid, onClose }: { upid: string; onClose: () => void }) {
  const p = parseUPID(upid);
  const node = p?.node ?? "";
  const status = $api.useQuery(
    "get",
    "/nodes/{node}/tasks/{upid}/status",
    { params: { path: { node, upid } } },
    { refetchInterval: (q) => (q.state.data?.status === "running" || !q.state.data ? 1000 : false) },
  );
  const running = !status.data || status.data.status === "running";
  const lines = useTaskLog(node, upid, running);
  const viewport = useRef<HTMLDivElement>(null);
  useEffect(() => {
    viewport.current?.scrollTo({ top: viewport.current.scrollHeight });
  }, [lines.length]);
  const stop = $api.useMutation("delete", "/nodes/{node}/tasks/{upid}", useActionCallbacks({ success: "Abort requested" }));
  const t = status.data;
  return (
    <Modal
      opened
      onClose={onClose}
      size="xl"
      title={
        <Group gap="xs">
          <Text fw={600}>Task viewer: {taskLabel(p?.type, p?.id)}</Text>
          {t && <TaskStatusBadge task={t} />}
        </Group>
      }
    >
      <Tabs defaultValue="output">
        <Tabs.List>
          <Tabs.Tab value="output">Output</Tabs.Tab>
          <Tabs.Tab value="status">Status</Tabs.Tab>
          <Group ml="auto" pb={4}>
            <Button
              size="xs"
              color="red"
              variant="light"
              leftSection={<IconPlayerStop size={14} />}
              disabled={!running}
              loading={stop.isPending}
              onClick={() => stop.mutate({ params: { path: { node, upid } } })}
            >
              Stop
            </Button>
          </Group>
        </Tabs.List>
        <Tabs.Panel value="output" pt="xs">
          <ScrollArea h={380} viewportRef={viewport} type="auto" bg="var(--mantine-color-default-hover)">
            <pre data-testid="task-log" style={{ margin: 0, padding: 8, fontSize: 12, whiteSpace: "pre-wrap" }}>
              {lines.join("\n")}
              {t && t.status !== "running" && `\n${t.status === "ok" ? "TASK OK" : `TASK ${(t.exitstatus || t.status || "").toUpperCase()}`}`}
            </pre>
          </ScrollArea>
        </Tabs.Panel>
        <Tabs.Panel value="status" pt="xs">
          <Table>
            <Table.Tbody>
              {[
                ["Status", t?.status],
                ["Exit status", t?.exitstatus],
                ["Type", t?.type],
                ["ID", t?.id],
                ["User", t?.user],
                ["Node", t?.node ?? node],
                ["Start time", formatDate(t?.starttime)],
                ["End time", formatDate(t?.endtime)],
                ["Duration", formatDuration(t?.starttime, t?.endtime)],
                ["UPID", upid],
              ].map(([k, v]) => (
                <Table.Tr key={k}>
                  <Table.Td fw={500} w={140}>
                    {k}
                  </Table.Td>
                  <Table.Td style={{ wordBreak: "break-all" }}>{v ?? "-"}</Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
          {t?.progress !== undefined && <Badge mt="xs">progress {Math.round(t.progress * 100)}%</Badge>}
        </Tabs.Panel>
      </Tabs>
    </Modal>
  );
}
