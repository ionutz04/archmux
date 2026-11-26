// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { createContext, lazy, Suspense, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { notifications } from "@mantine/notifications";
import { useQueryClient } from "@tanstack/react-query";
import { fetchClient } from "../../api/client";
import { parseUPID, taskLabel } from "../../lib/format";

const TaskViewer = lazy(() => import("./TaskViewer"));

export interface TaskApi {
  /** Open the task viewer (live log) for a UPID. */
  show: (upid: string) => void;
  /**
   * A task was started by an action: notify, refresh task lists, optionally
   * open the viewer. `onEnd` runs once the task has ended and every view was
   * refreshed (the end-of-task refresh), with its final status.
   */
  started: (upid: string, opts?: { open?: boolean; onEnd?: TaskEndCallback }) => void;
}

/** status is "ok" on success; exitstatus is the error text otherwise. */
export type TaskEndCallback = (end: { upid: string; status: string; exitstatus?: string }) => void;

const noop: TaskApi = { show: () => {}, started: () => {} };
const Ctx = createContext<TaskApi>(noop);

export function useTasks(): TaskApi {
  return useContext(Ctx);
}

const FOLLOW_MS = 1000;

export function TaskProvider({ children }: { children: ReactNode }) {
  const [open, setOpen] = useState<string | null>(null);
  const qc = useQueryClient();
  // Tasks started from this UI: polled until they end, then every view refreshes
  // (works without the SSE stream) and failures are reported.
  const followed = useRef(new Set<string>());
  const onEnd = useRef(new Map<string, TaskEndCallback[]>());
  const timer = useRef<ReturnType<typeof setInterval> | undefined>(undefined);

  const poll = useCallback(async () => {
    for (const upid of [...followed.current]) {
      const node = parseUPID(upid)?.node ?? "";
      try {
        const { data } = await fetchClient.GET("/nodes/{node}/tasks/{upid}/status", { params: { path: { node, upid } } });
        if (!data || data.status === "running") continue;
        followed.current.delete(upid);
        const refreshed = qc.invalidateQueries();
        if (data.status !== "ok") {
          const p = parseUPID(upid);
          notifications.show({
            color: "red",
            title: `Task failed: ${taskLabel(p?.type, p?.id)}`,
            message: data.exitstatus ?? data.status,
            onClick: () => setOpen(upid),
            style: { cursor: "pointer" },
            autoClose: 10_000,
          });
        }
        const cbs = onEnd.current.get(upid);
        onEnd.current.delete(upid);
        if (cbs?.length) {
          await refreshed.catch(() => {});
          for (const cb of cbs) cb({ upid, status: data.status ?? "", exitstatus: data.exitstatus });
        }
      } catch {
        followed.current.delete(upid);
        onEnd.current.delete(upid);
      }
    }
    if (followed.current.size === 0 && timer.current) {
      clearInterval(timer.current);
      timer.current = undefined;
    }
  }, [qc]);

  useEffect(() => () => timer.current && clearInterval(timer.current), []);

  const show = useCallback((upid: string) => setOpen(upid), []);
  const started = useCallback(
    (upid: string, opts?: { open?: boolean; onEnd?: TaskEndCallback }) => {
      const p = parseUPID(upid);
      if (opts?.onEnd) onEnd.current.set(upid, [...(onEnd.current.get(upid) ?? []), opts.onEnd]);
      void qc.invalidateQueries({
        predicate: (q) => q.queryKey[1] === "/cluster/tasks" || q.queryKey[1] === "/nodes/{node}/tasks",
      });
      followed.current.add(upid);
      if (!timer.current) timer.current = setInterval(() => void poll(), FOLLOW_MS);
      if (opts?.open) {
        setOpen(upid);
        return;
      }
      notifications.show({
        id: upid,
        color: "blue",
        title: "Task started",
        message: `${taskLabel(p?.type, p?.id)} on ${p?.node ?? "?"} (click to view)`,
        onClick: () => setOpen(upid),
        style: { cursor: "pointer" },
        autoClose: 4000,
      });
    },
    [qc, poll],
  );
  const api = useMemo(() => ({ show, started }), [show, started]);
  return (
    <Ctx.Provider value={api}>
      {children}
      {open && (
        <Suspense fallback={null}>
          <TaskViewer upid={open} onClose={() => setOpen(null)} />
        </Suspense>
      )}
    </Ctx.Provider>
  );
}
