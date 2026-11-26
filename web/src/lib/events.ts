// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// SSE subscription (GET /api/v1/events). Events refresh the matching queries
// instead of polling (ARCHITECTURE §14).
import { useEffect, useState } from "react";
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { API_BASE } from "../api/client";
import { invalidatePaths } from "./query";

export const EVENT_TYPES = [
  "guest.status",
  "guest.config",
  "task.start",
  "task.end",
  "node.status",
  "cluster.pending",
  "cluster.member",
  "storage.status",
  "network.pending",
] as const;

/** Which OpenAPI path prefixes each event type invalidates. */
export const EVENT_INVALIDATIONS: Record<string, string[]> = {
  "guest.status": ["/cluster/resources", "/nodes/{node}/qemu", "/nodes/{node}/lxc"],
  "guest.config": ["/cluster/resources", "/nodes/{node}/qemu", "/nodes/{node}/lxc"],
  "task.start": ["/cluster/tasks", "/nodes/{node}/tasks"],
  "task.end": ["/cluster/tasks", "/nodes/{node}/tasks", "/cluster/resources"],
  "node.status": ["/nodes", "/cluster/resources"],
  "cluster.pending": ["/cluster/pending", "/cluster/invitations", "/cluster/status"],
  "cluster.member": ["/cluster/nodes", "/cluster/status", "/nodes", "/cluster/resources"],
  "storage.status": ["/nodes/{node}/storage", "/storage", "/cluster/resources"],
  "network.pending": ["/nodes/{node}/network"],
};

export function handleEvent(qc: QueryClient, type: string) {
  const prefixes = EVENT_INVALIDATIONS[type];
  if (prefixes) void invalidatePaths(qc, prefixes);
}

export type EventStreamState = "connecting" | "open" | "closed" | "unsupported";

/** Subscribe once per app. Reconnects are handled by EventSource itself. */
export function useEventStream(enabled: boolean): EventStreamState {
  const qc = useQueryClient();
  const [state, setState] = useState<EventStreamState>(typeof EventSource === "undefined" ? "unsupported" : "connecting");
  useEffect(() => {
    if (!enabled || typeof EventSource === "undefined") return;
    const es = new EventSource(`${API_BASE}/events`, { withCredentials: true });
    // Coalesce bursts: refresh each event type at most every 300 ms.
    const pending = new Set<string>();
    let timer: ReturnType<typeof setTimeout> | undefined;
    const flush = () => {
      timer = undefined;
      pending.forEach((t) => handleEvent(qc, t));
      pending.clear();
    };
    const onEvent = (ev: MessageEvent) => {
      pending.add(ev.type === "message" ? safeType(ev.data) : ev.type);
      if (!timer) timer = setTimeout(flush, 300);
    };
    for (const t of EVENT_TYPES) es.addEventListener(t, onEvent);
    es.onmessage = onEvent;
    es.onopen = () => setState("open");
    es.onerror = () => setState(es.readyState === EventSource.CLOSED ? "closed" : "connecting");
    return () => {
      es.close();
      if (timer) clearTimeout(timer);
    };
  }, [enabled, qc]);
  return state;
}

function safeType(data: unknown): string {
  try {
    return (JSON.parse(String(data)) as { type?: string }).type ?? "";
  } catch {
    return "";
  }
}
