// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { QueryClient, useQueryClient } from "@tanstack/react-query";
import { notifications } from "@mantine/notifications";
import { useCallback } from "react";
import { ApiError } from "../api/client";
import { useTasks, type TaskEndCallback } from "../components/tasks/TaskContext";

export function makeQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: {
        staleTime: 5_000,
        refetchOnWindowFocus: false,
        retry: (count, err) => {
          if (err instanceof ApiError && err.status >= 400 && err.status < 500) return false;
          return count < 2;
        },
      },
      mutations: { retry: false },
    },
  });
}

/** Invalidate every query whose OpenAPI path (key[1]) starts with one of the prefixes. */
export function invalidatePaths(qc: QueryClient, prefixes: string[]) {
  if (prefixes.length === 0) return Promise.resolve();
  return qc.invalidateQueries({
    predicate: (q) => {
      const p = q.queryKey[1];
      return typeof p === "string" && prefixes.some((x) => p.startsWith(x));
    },
  });
}

export function errorMessage(err: unknown): string {
  if (err instanceof ApiError) {
    const fields = err.fields ? Object.entries(err.fields).map(([k, v]) => `${k}: ${v}`) : [];
    return [err.message, ...fields].join("\n");
  }
  if (err instanceof Error) return err.message;
  return String(err);
}

export function notifyError(err: unknown, title = "Request failed") {
  notifications.show({ color: "red", title, message: errorMessage(err), autoClose: 8000 });
}

export interface ActionOptions {
  /** OpenAPI path prefixes to refetch on success. */
  invalidate?: string[];
  /** Notification text on success (tasks get their own notification). */
  success?: string;
  /** Open the task viewer when the response is a TaskRef. */
  openTask?: boolean;
  /** Extra success callback. */
  onDone?: (data: unknown) => void;
  /** For task responses: called when the task ended and views were refreshed. */
  onTaskEnd?: TaskEndCallback;
}

/**
 * Standard onSuccess/onError for $api.useMutation: refetch, notify, and follow
 * returned tasks (202 TaskRef or ConfigUpdate.upid) in the task panel.
 */
export function useActionCallbacks(opts: ActionOptions = {}) {
  const qc = useQueryClient();
  const tasks = useTasks();
  const { invalidate, success, openTask, onDone, onTaskEnd } = opts;
  const onSuccess = useCallback(
    (data: unknown) => {
      const upid = (data as { upid?: string } | undefined)?.upid;
      if (upid) tasks.started(upid, { open: openTask, onEnd: onTaskEnd });
      else if (success) notifications.show({ color: "teal", message: success });
      void invalidatePaths(qc, [...(invalidate ?? []), "/cluster/resources"]);
      onDone?.(data);
    },
    [qc, tasks, invalidate, success, openTask, onDone, onTaskEnd],
  );
  const onError = useCallback((err: unknown) => notifyError(err), []);
  return { onSuccess, onError };
}
